package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dintel/svcman/internal/fsutil"
	"github.com/dintel/svcman/internal/quadlet"
	"github.com/dintel/svcman/internal/systemd"
)

// Kind classifies a failed reconcile.
type Kind string

// Error kinds. KindNone means the apply ran to completion (per-unit failures aside).
const (
	KindNone      Kind = "none"
	KindCommit    Kind = "commit"    // the commit is invalid; reject it
	KindHost      Kind = "host"      // the host blocks applying; retry on every run
	KindTransient Kind = "transient" // D-Bus failure or cancellation; retry
)

// KindOf returns the kind of an error returned by MakePlan or Apply.
func KindOf(err error) Kind {
	if err == nil {
		return KindNone
	}
	if _, ok := errors.AsType[*CommitError](err); ok {
		return KindCommit
	}
	if _, ok := errors.AsType[*HostError](err); ok {
		return KindHost
	}
	return KindTransient
}

// Result describes what an Apply did.
type Result struct {
	Written   []string
	Deleted   []string
	Adopted   []string
	Stopped   []string
	Started   []string
	Restarted []string
	// TryRestarted were restarted if they were running (PolicyManual units).
	TryRestarted []string
	UnitErrors   map[string]string // unit -> error, from starts and restarts; nil when none failed
	Warnings     []quadlet.Issue
	// Err is nil when the apply ran to completion; KindOf classifies it.
	Err error
}

// faultPoint names a place where a test can make Apply fail as if the process died.
type faultPoint int

const (
	faultAfterWrite faultPoint = iota // n is the 1-based number of the write just done
	faultAfterStop
	faultAfterDelete
	faultBeforeReload
	faultBeforeRestarts
)

// faultError is returned by an injected fault.
type faultError struct{ err error }

func (e *faultError) Error() string { return "injected fault: " + e.err.Error() }
func (e *faultError) Unwrap() error { return e.err }

// Applier applies plans to a target directory and systemd.
type Applier struct {
	TargetDir    string
	ManifestPath string
	Systemd      systemd.Manager

	// fault, when set by a test, is called at each fault point; a non-nil error makes
	// Apply return immediately, simulating a crash.
	fault func(p faultPoint, n int) error
}

// Pending is what Apply persists before it stops a unit or touches a file, so the next
// run can finish an interrupted apply even if it plans a different tree.
type Pending struct {
	Stops    []string // Plan.PendingStops
	Restarts []string // Plan.Restarts and Plan.TryRestarts
}

// Apply carries out plan p. m is the manifest the plan was computed from.
//
// savePending persists the pending stops and restarts before any unit or file is touched,
// so they survive a crash or a failed apply. The order is: save pending, stop, delete and
// write files (saving the manifest after each one), reload, start and restart. The reload
// happens even when the file step failed partway; starts and restarts then don't run.
//
// A unit that fails to stop is a host error and nothing else is done: deleting its file
// would leave it running without a unit, and the next run retries the stop.
//
// A plan with nothing to do and an unchanged manifest returns without touching the disk.
func (a *Applier) Apply(ctx context.Context, p *Plan, m *Manifest, savePending func(Pending) error) Result {
	res := Result{Warnings: p.Warnings}
	fail := func(err error) Result {
		res.Err = err
		return res
	}
	if p.Empty() && p.Manifest.Equal(m) {
		return res
	}

	// 1. pending stops and restarts
	if err := savePending(Pending{Stops: p.PendingStops, Restarts: slices.Concat(p.Restarts, p.TryRestarts)}); err != nil {
		return fail(hostError("save pending units: " + err.Error()))
	}

	// 2. stop
	if len(p.Stops) > 0 {
		failed, err := a.Systemd.Stop(ctx, p.Stops)
		res.Stopped = res.recordUnits(p.Stops, failed)
		if err != nil {
			return fail(fmt.Errorf("stop units: %w", err))
		}
		if len(failed) > 0 {
			msgs := make([]string, 0, len(failed))
			for _, u := range sortedKeys(failed) {
				msgs = append(msgs, "stop "+u+": "+failed[u].Error())
			}
			return fail(hostError(msgs...))
		}
		if err := a.inject(faultAfterStop, 0); err != nil {
			return fail(err)
		}
	}

	// 3. files
	fileErr := a.applyFiles(p, m, &res)
	if _, ok := errors.AsType[*faultError](fileErr); ok {
		return fail(fileErr)
	}

	// 4. reload
	if p.Reload {
		if err := a.inject(faultBeforeReload, 0); err != nil {
			return fail(err)
		}
		if err := a.Systemd.Reload(ctx); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return fail(fmt.Errorf("reload: %w", err))
			}
			return fail(hostError("daemon-reload: " + err.Error()))
		}
	}

	// 5. a partial file step leaves the commit unapplied
	if fileErr != nil {
		return fail(hostError(fileErr.Error()))
	}

	// 6. start and restart
	if len(p.Starts)+len(p.Restarts)+len(p.TryRestarts) > 0 {
		if err := a.inject(faultBeforeRestarts, 0); err != nil {
			return fail(err)
		}
		failed, err := a.Systemd.StartOrRestart(ctx, p.Starts, p.Restarts, p.TryRestarts)
		res.Started = res.recordUnits(p.Starts, failed)
		res.Restarted = res.recordUnits(p.Restarts, failed)
		res.TryRestarted = res.recordUnits(p.TryRestarts, failed)
		if err != nil {
			return fail(fmt.Errorf("start units: %w", err))
		}
	}
	return res
}

// hostError returns a *HostError with one tree-wide issue per message.
func hostError(msgs ...string) *HostError {
	issues := make([]quadlet.Issue, 0, len(msgs))
	for _, m := range msgs {
		issues = append(issues, quadlet.Issue{File: ".", Msg: m})
	}
	return &HostError{Issues: issues}
}

// applyFiles deletes and writes files, saving the manifest after each one. The error is a
// file failure or, from a test, a *faultError.
func (a *Applier) applyFiles(p *Plan, m *Manifest, res *Result) error {
	cur := m.Clone()
	for _, rel := range p.Adopt {
		cur.Files[rel] = p.Manifest.Files[rel]
	}
	if len(p.Adopt) > 0 {
		if err := cur.Save(a.ManifestPath); err != nil {
			return err
		}
		res.Adopted = append(res.Adopted, p.Adopt...)
	}

	for _, rel := range p.Deletes {
		if err := a.deleteFile(rel); err != nil {
			return err
		}
		delete(cur.Files, rel)
		if err := cur.Save(a.ManifestPath); err != nil {
			return err
		}
		res.Deleted = append(res.Deleted, rel)
		if err := a.inject(faultAfterDelete, len(res.Deleted)); err != nil {
			return err
		}
	}

	for _, rel := range p.Writes {
		if err := a.writeFile(rel, p.Files[rel]); err != nil {
			return err
		}
		cur.Files[rel] = p.Manifest.Files[rel]
		if err := cur.Save(a.ManifestPath); err != nil {
			return err
		}
		res.Written = append(res.Written, rel)
		if err := a.inject(faultAfterWrite, len(res.Written)); err != nil {
			return err
		}
	}

	// the manifest saved so far can still differ from the plan's, e.g. when it was written
	// by a version that recorded unit names differently
	if cur.Equal(p.Manifest) {
		return nil
	}
	return p.Manifest.Save(a.ManifestPath)
}

func (a *Applier) inject(fp faultPoint, n int) error {
	if a.fault == nil {
		return nil
	}
	if err := a.fault(fp, n); err != nil {
		return &faultError{err}
	}
	return nil
}

// recordUnits stores per-unit failures in r.UnitErrors and returns the units that succeeded.
func (r *Result) recordUnits(units []string, failed map[string]error) []string {
	var ok []string
	for _, u := range units {
		if err, bad := failed[u]; bad && err != nil {
			if r.UnitErrors == nil {
				r.UnitErrors = map[string]string{}
			}
			r.UnitErrors[u] = err.Error()
			continue
		}
		ok = append(ok, u)
	}
	return ok
}

// path returns the absolute path of rel inside the target dir. rel comes from a commit
// tree or the manifest, so it's checked to stay inside the target dir.
func (a *Applier) path(rel string) (string, error) {
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("path %q escapes the target dir", rel)
	}
	return filepath.Join(a.TargetDir, local), nil
}

// writeFile atomically replaces rel in the target dir with data (mode 0644).
func (a *Applier) writeFile(rel string, data []byte) error {
	dst, err := a.path(rel)
	if err != nil {
		return err
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // quadlet dirs are world-readable
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return fsutil.WriteFile(dst, data, 0o644, tempName(dst))
}

// deleteFile removes rel from the target dir, then any parent directories left empty.
// A file already missing is not an error.
func (a *Applier) deleteFile(rel string) error {
	dst, err := a.path(rel)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", dst, err)
	}
	root := filepath.Clean(a.TargetDir)
	dir := filepath.Dir(dst)
	for ; dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || len(entries) > 0 {
			break
		}
		if err := os.Remove(dir); err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil // target_dir itself is gone; nothing to sync
	}
	return fsutil.SyncDir(dir)
}

// tempName is the temp file used while writing dst: hidden, in the same directory, and
// never ending in a quadlet extension.
func tempName(dst string) string {
	return filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+TempSuffix)
}

// CleanupTemp removes temp files left in targetDir by an interrupted write. A missing
// targetDir is not an error.
func CleanupTemp(targetDir string) error {
	err := filepath.WalkDir(targetDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == targetDir && errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), ".") || !strings.HasSuffix(d.Name(), TempSuffix) {
			return nil
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("clean temp files in %s: %w", targetDir, err)
	}
	return nil
}
