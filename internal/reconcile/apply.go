package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dima/svcman/internal/quadlet"
	"github.com/dima/svcman/internal/systemd"
)

// ErrKind classifies a failed reconcile.
type ErrKind string

// Error kinds. ErrNone means the apply ran to completion (per-unit failures aside).
const (
	ErrNone      ErrKind = "none"
	ErrCommit    ErrKind = "commit"    // the commit is invalid; reject it
	ErrHost      ErrKind = "host"      // the host blocks applying; retry on every run
	ErrTransient ErrKind = "transient" // D-Bus failure or cancellation; retry
)

// KindOf returns the kind of an error returned by MakePlan or Apply.
func KindOf(err error) ErrKind {
	var ce *CommitError
	var he *HostError
	switch {
	case err == nil:
		return ErrNone
	case errors.As(err, &ce):
		return ErrCommit
	case errors.As(err, &he):
		return ErrHost
	default:
		return ErrTransient
	}
}

// Result describes what an Apply did.
type Result struct {
	SHA        string
	Written    []string
	Deleted    []string
	Adopted    []string
	Stopped    []string
	Started    []string
	Restarted  []string
	UnitErrors map[string]string // unit -> error, from stops, starts and restarts
	Warnings   []quadlet.Issue
	Err        error
	ErrKind    ErrKind
}

// faultPoint names a place where a test can make Apply fail as if the process died.
type faultPoint int

const (
	faultAfterWrite faultPoint = iota // n is the 1-based number of the write just done
	faultAfterDelete
	faultBeforeReload
	faultBeforeRestarts
)

// Applier applies plans to a target directory and systemd.
type Applier struct {
	TargetDir    string
	ManifestPath string
	Systemd      systemd.Manager

	// fault, when set by a test, is called at each fault point; a non-nil error makes
	// Apply return immediately, simulating a crash.
	fault func(p faultPoint, n int) error
}

// Apply carries out plan p for commit sha. m is the manifest the plan was computed from.
//
// savePending persists the restart set before any file is touched, so restarts survive a
// crash. The order is: stop, save pending restarts, delete and write files (saving the
// manifest after each one), reload, start and restart. The reload happens even when the
// file step failed partway; starts and restarts then don't run.
func (a *Applier) Apply(ctx context.Context, sha string, p *Plan, m *Manifest,
	savePending func(restarts []string) error) Result {
	res := Result{SHA: sha, UnitErrors: map[string]string{}, Warnings: p.Warnings, ErrKind: ErrNone}
	fail := func(kind ErrKind, err error) Result {
		res.Err, res.ErrKind = err, kind
		return res
	}

	// 1. stop
	if len(p.Stops) > 0 {
		failed, err := a.Systemd.Stop(ctx, p.Stops)
		res.Stopped = res.recordUnits(p.Stops, failed)
		if err != nil {
			return fail(ErrTransient, fmt.Errorf("stop units: %w", err))
		}
	}

	// 2. pending restarts
	if err := savePending(p.Restarts); err != nil {
		return fail(ErrHost, &HostError{Issues: []quadlet.Issue{{File: ".", Msg: "save pending restarts: " + err.Error()}}})
	}

	// 3. files
	fileErr := a.applyFiles(p, m, &res)
	if res.Err != nil { // injected fault
		return res
	}

	// 4. reload
	if p.Reload {
		if err := a.inject(faultBeforeReload, 0); err != nil {
			return fail(ErrTransient, err)
		}
		if err := a.Systemd.Reload(ctx); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return fail(ErrTransient, fmt.Errorf("reload: %w", err))
			}
			return fail(ErrHost, &HostError{Issues: []quadlet.Issue{{File: ".", Msg: "daemon-reload: " + err.Error()}}})
		}
	}

	// 5. a partial file step leaves the commit unapplied
	if fileErr != nil {
		return fail(ErrHost, &HostError{Issues: []quadlet.Issue{{File: ".", Msg: fileErr.Error()}}})
	}

	// 6. start and restart
	if len(p.Starts)+len(p.Restarts) > 0 {
		if err := a.inject(faultBeforeRestarts, 0); err != nil {
			return fail(ErrTransient, err)
		}
		failed, err := a.Systemd.StartOrRestart(ctx, p.Starts, p.Restarts)
		res.Started = res.recordUnits(p.Starts, failed)
		res.Restarted = res.recordUnits(p.Restarts, failed)
		if err != nil {
			return fail(ErrTransient, fmt.Errorf("start units: %w", err))
		}
	}
	return res
}

// applyFiles deletes and writes files, saving the manifest after each one. A returned
// error is a file failure; an injected fault is stored in res instead.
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
			res.Err, res.ErrKind = err, ErrTransient
			return nil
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
			res.Err, res.ErrKind = err, ErrTransient
			return nil
		}
	}

	// unit names of unchanged files can change too (e.g. a drop-in's ServiceName=)
	return p.Manifest.Save(a.ManifestPath)
}

func (a *Applier) inject(fp faultPoint, n int) error {
	if a.fault == nil {
		return nil
	}
	return a.fault(fp, n)
}

// recordUnits stores per-unit failures in r.UnitErrors and returns the units that succeeded.
func (r *Result) recordUnits(units []string, failed map[string]error) []string {
	var ok []string
	for _, u := range units {
		if err, bad := failed[u]; bad && err != nil {
			r.UnitErrors[u] = err.Error()
			continue
		}
		ok = append(ok, u)
	}
	return ok
}

// writeFile atomically replaces rel in the target dir with data (mode 0644).
func (a *Applier) writeFile(rel string, data []byte) error {
	dst := filepath.Join(a.TargetDir, filepath.FromSlash(rel))
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // quadlet dirs are world-readable
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp := tempName(dst)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec // path inside target_dir
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o644); err != nil { //nolint:gosec // quadlet files are world-readable
		_ = f.Close()
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("rename to %s: %w", dst, err)
	}
	ok = true
	return syncDir(dir)
}

// deleteFile removes rel from the target dir, then any parent directories left empty.
// A file already missing is not an error.
func (a *Applier) deleteFile(rel string) error {
	dst := filepath.Join(a.TargetDir, filepath.FromSlash(rel))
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
	return syncDir(dir)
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
