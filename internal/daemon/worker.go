// Package daemon runs the reconcile worker: a single goroutine that syncs the repo, plans
// and applies the target commit, persists state and reports progress through sd_notify.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	sddaemon "github.com/coreos/go-systemd/v22/daemon"

	"github.com/dintel/svcman/internal/gitsync"
	"github.com/dintel/svcman/internal/quadlet"
	"github.com/dintel/svcman/internal/reconcile"
	"github.com/dintel/svcman/internal/state"
	"github.com/dintel/svcman/internal/systemd"
)

// maxStatusLen bounds the error text put into the STATUS= line.
const maxStatusLen = 160

// Syncer fetches the repo and reads commit trees. *gitsync.Syncer implements it.
type Syncer interface {
	// Sync fetches the branch and returns its head commit sha.
	Sync(ctx context.Context) (string, error)
	// Files returns the files under dir in commit sha.
	Files(sha, dir string) (map[string][]byte, error)
}

// Notifier sends sd_notify messages such as "READY=1" or "STATUS=...".
type Notifier interface {
	Notify(msg string) error
}

// SdNotifier sends messages to systemd. It's a no-op when not running under systemd.
type SdNotifier struct{}

// Notify sends msg to $NOTIFY_SOCKET.
func (SdNotifier) Notify(msg string) error {
	_, err := sddaemon.SdNotify(false, msg)
	return err
}

// Options configures a Worker.
type Options struct {
	Syncer Syncer
	// Systemd is an already connected manager.
	Systemd   systemd.Manager
	Notifier  Notifier // SdNotifier when nil
	TargetDir string
	StateDir  string
	// RepoPath is the directory inside the repo that is mirrored into TargetDir.
	RepoPath string
	// Version is the running svcman version; a rejected commit is re-checked when it changes.
	// It's also re-checked once per Worker, i.e. on every daemon start.
	Version string
	Logger  *slog.Logger
}

type planFunc func(old, newTree quadlet.Tree, ps reconcile.PlanState) (*reconcile.Plan, *reconcile.Manifest, error)

type applyFunc func(ctx context.Context, p *reconcile.Plan, m *reconcile.Manifest,
	savePending func(reconcile.Pending) error) reconcile.Result

// Worker serializes reconciles. Triggers that arrive while a reconcile runs coalesce into one.
type Worker struct {
	opts         Options
	log          *slog.Logger
	statePath    string
	manifestPath string
	st           *state.State
	trigger      chan struct{}
	// rechecked is set by the first reject or completed apply of this worker; until then a
	// rejected head is validated again
	rechecked bool

	// plan and apply are replaced by tests
	plan  planFunc
	apply applyFunc
}

// New prepares a worker: it removes stale temp files from the target dir and loads the state.
func New(opts Options) (*Worker, error) {
	if opts.Syncer == nil || opts.Systemd == nil {
		return nil, errors.New("daemon: syncer and systemd manager are required")
	}
	if opts.TargetDir == "" || opts.StateDir == "" {
		return nil, errors.New("daemon: target and state dirs are required")
	}
	if opts.Notifier == nil {
		opts.Notifier = SdNotifier{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.RepoPath == "" {
		opts.RepoPath = "."
	}

	if err := reconcile.CleanupTemp(opts.TargetDir); err != nil {
		return nil, err
	}
	statePath := state.Path(opts.StateDir)
	st, err := state.Load(statePath)
	if err != nil {
		return nil, err
	}

	w := &Worker{
		opts:         opts,
		log:          opts.Logger,
		statePath:    statePath,
		manifestPath: reconcile.ManifestPath(opts.StateDir),
		st:           st,
		trigger:      make(chan struct{}, 1),
	}
	w.plan = w.defaultPlan
	w.apply = w.defaultApply
	return w, nil
}

// Trigger asks for a reconcile. It never blocks; triggers sent while one is already
// pending are merged with it.
func (w *Worker) Trigger() {
	select {
	case w.trigger <- struct{}{}:
	default:
	}
}

// Run sends READY=1, triggers the first reconcile and then runs reconciles until ctx is
// cancelled. A reconcile in progress sees the cancellation through its context.
func (w *Worker) Run(ctx context.Context) {
	w.notify(sddaemon.SdNotifyReady)
	w.Trigger()
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.trigger:
			w.reconcile(ctx)
		}
	}
}

// Poll calls trigger every interval until ctx is cancelled.
func Poll(ctx context.Context, interval time.Duration, trigger func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			trigger()
		}
	}
}

// reconcile runs one sync, plan and apply cycle and persists the outcome.
func (w *Worker) reconcile(ctx context.Context) {
	st := w.st
	st.LastAttemptTime = time.Now()
	defer w.saveState()

	w.setStatus("syncing")
	head, err := w.opts.Syncer.Sync(ctx)
	if err != nil {
		w.fail(fmt.Errorf("sync: %w", err), false)
		return
	}

	// A rejected head is re-checked by a different svcman version and once after every
	// daemon start (the rejection may come from the config, e.g. a wrong repo.path); until
	// then the last applied commit is re-applied to correct drift. A rejection of another
	// head is stale once the head has moved.
	target := head
	driftOnly := head == st.RejectedSHA && st.RejectedByVersion == w.opts.Version && w.rechecked
	if head != st.RejectedSHA {
		st.RejectedSHA, st.RejectedByVersion, st.RejectedReason = "", "", ""
	}
	if driftOnly {
		target = st.LastAppliedSHA
		if target == "" {
			w.log.Info("head is rejected and nothing was applied yet", "head", head)
			w.setStatus(w.rejectedStatus())
			return
		}
	}

	old, err := w.oldTree()
	if err != nil {
		w.fail(err, driftOnly)
		return
	}
	files, err := w.files(target)
	if err != nil {
		if reconcile.KindOf(err) == reconcile.KindCommit && !driftOnly {
			w.reject(head, err)
			return
		}
		w.fail(fmt.Errorf("read commit %s: %w", short(target), err), driftOnly)
		return
	}

	w.setStatus("applying " + short(target))
	p, m, err := w.plan(old, files, st.PlanState())
	if err != nil {
		if reconcile.KindOf(err) == reconcile.KindCommit && !driftOnly {
			w.reject(head, err)
			return
		}
		w.fail(err, driftOnly)
		return
	}

	res := w.apply(ctx, p, m, w.savePending)
	if res.Err != nil {
		w.fail(res.Err, driftOnly)
		return
	}
	w.recordSuccess(ctx, target, head, res, driftOnly)
}

// recordSuccess records a completed apply of target in the state, logs it and sets STATUS.
func (w *Worker) recordSuccess(ctx context.Context, target, head string, res reconcile.Result, driftOnly bool) {
	st := w.st
	w.rechecked = true
	st.LastAppliedSHA = target
	st.PendingRestarts, st.PendingStops = nil, nil
	st.UnitErrors = res.UnitErrors // nil when no unit failed
	st.Warnings = nil
	for _, wr := range res.Warnings {
		st.Warnings = append(st.Warnings, wr.String())
	}
	st.LastSuccessTime = time.Now()
	st.LastError = ""
	if target == head {
		st.RejectedSHA, st.RejectedByVersion, st.RejectedReason = "", "", ""
	}

	level := slog.LevelInfo
	if len(res.Written)+len(res.Deleted)+len(res.Adopted)+len(res.Stopped)+len(res.Started)+
		len(res.Restarted)+len(res.TryRestarted)+len(res.UnitErrors) == 0 {
		level = slog.LevelDebug // nothing changed: don't log every poll
	}
	w.log.Log(ctx, level, "applied", "sha", target, "written", len(res.Written), "deleted", len(res.Deleted),
		"adopted", len(res.Adopted), "stopped", res.Stopped, "started", res.Started,
		"restarted", res.Restarted, "restarted_if_running", res.TryRestarted, "unit_errors", len(res.UnitErrors), "warnings", len(res.Warnings))
	for u, e := range res.UnitErrors {
		w.log.Warn("unit failed", "unit", u, "err", e)
	}
	msg := "applied " + short(target) + counts(len(res.UnitErrors), len(res.Warnings))
	if driftOnly {
		msg += "; " + w.rejectedStatus()
	}
	w.setStatus(msg)
}

// files reads the managed tree of commit sha. An unusable commit is returned as a
// *reconcile.CommitError, so the worker has one rejection type to check.
func (w *Worker) files(sha string) (quadlet.Tree, error) {
	files, err := w.opts.Syncer.Files(sha, w.opts.RepoPath)
	if err != nil {
		if ce, ok := errors.AsType[*gitsync.CommitError](err); ok {
			return nil, &reconcile.CommitError{Issues: ce.Issues}
		}
		return nil, err
	}
	return quadlet.Tree(files), nil
}

// oldTree returns the last applied tree, or nil when it's unknown: nothing was applied
// yet, or its commit is gone or no longer valid (e.g. repo.path changed). Other read
// errors fail the run rather than treat every managed unit as changed.
func (w *Worker) oldTree() (quadlet.Tree, error) {
	sha := w.st.LastAppliedSHA
	if sha == "" {
		return nil, nil
	}
	files, err := w.files(sha)
	switch {
	case err == nil:
		return files, nil
	case errors.Is(err, gitsync.ErrTreeUnavailable), reconcile.KindOf(err) == reconcile.KindCommit:
		w.log.Warn("last applied tree unavailable, treating it as unknown", "sha", sha, "err", err)
		return nil, nil
	default:
		return nil, fmt.Errorf("read last applied commit %s: %w", short(sha), err)
	}
}

// reject records head as rejected by this version. It's not retried until head or the
// version changes, or the daemon restarts.
func (w *Worker) reject(head string, err error) {
	w.log.Error("commit rejected", "sha", head, "err", err)
	w.rechecked = true
	w.st.RejectedSHA = head
	w.st.RejectedByVersion = w.opts.Version
	w.st.RejectedReason = err.Error()
	w.st.LastError = "rejected " + short(head) + ": " + err.Error()
	w.setStatus(w.rejectedStatus())
}

// fail records a host or transient error; nothing advances and the next run retries.
func (w *Worker) fail(err error, driftOnly bool) {
	w.log.Error("reconcile failed", "kind", reconcile.KindOf(err), "err", err)
	w.st.LastError = err.Error()
	msg := "error: " + shorten(err.Error())
	if driftOnly {
		msg += "; " + w.rejectedStatus()
	}
	w.setStatus(msg)
}

func (w *Worker) rejectedStatus() string {
	return "rejected " + short(w.st.RejectedSHA) + ": " + shorten(w.st.RejectedReason)
}

// savePending persists the pending stops and restarts before Apply touches any unit or file.
func (w *Worker) savePending(pn reconcile.Pending) error {
	w.st.PendingStops = append([]string(nil), pn.Stops...)
	w.st.PendingRestarts = append([]string(nil), pn.Restarts...)
	return w.st.Save(w.statePath)
}

func (w *Worker) saveState() {
	if err := w.st.Save(w.statePath); err != nil {
		w.log.Error("save state", "err", err)
	}
}

func (w *Worker) setStatus(msg string) {
	w.notify("STATUS=" + msg)
}

func (w *Worker) notify(msg string) {
	if err := w.opts.Notifier.Notify(msg); err != nil {
		w.log.Debug("sd_notify failed", "err", err)
	}
}

func (w *Worker) defaultPlan(old, newTree quadlet.Tree, ps reconcile.PlanState) (*reconcile.Plan, *reconcile.Manifest, error) {
	m, err := reconcile.LoadManifest(w.manifestPath)
	if err != nil {
		return nil, nil, err
	}
	hv, err := reconcile.CollectHostView(w.opts.TargetDir, m, newTree)
	if err != nil {
		return nil, nil, err
	}
	p, err := reconcile.MakePlan(old, newTree, m, hv, ps)
	if err != nil {
		return nil, nil, err
	}
	return p, m, nil
}

func (w *Worker) defaultApply(ctx context.Context, p *reconcile.Plan, m *reconcile.Manifest,
	savePending func(reconcile.Pending) error) reconcile.Result {
	a := &reconcile.Applier{TargetDir: w.opts.TargetDir, ManifestPath: w.manifestPath, Systemd: w.opts.Systemd}
	return a.Apply(ctx, p, m, savePending)
}

// short abbreviates a commit sha for display.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// shorten keeps the first line of msg, cut to maxStatusLen runes.
func shorten(msg string) string {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if r := []rune(msg); len(r) > maxStatusLen {
		msg = string(r[:maxStatusLen-3]) + "..."
	}
	return msg
}

// counts formats " (2 unit errors, 1 warning)", or "" when both are zero.
func counts(unitErrs, warnings int) string {
	var parts []string
	if unitErrs > 0 {
		parts = append(parts, plural(unitErrs, "unit error"))
	}
	if warnings > 0 {
		parts = append(parts, plural(warnings, "warning"))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
