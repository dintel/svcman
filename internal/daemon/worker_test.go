package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dintel/svcman/internal/gitsync"
	"github.com/dintel/svcman/internal/quadlet"
	"github.com/dintel/svcman/internal/reconcile"
	"github.com/dintel/svcman/internal/state"
	"github.com/dintel/svcman/internal/systemd"
)

// wantedBy makes a test unit PolicyAuto (started when deployed, restarted when changed).
const wantedBy = "[Install]\nWantedBy=multi-user.target\n"

const (
	shaA = "aaaaaaa1111111111111111111111111111111111"
	shaB = "bbbbbbb2222222222222222222222222222222222"
	shaC = "ccccccc3333333333333333333333333333333333"
)

// stubSyncer serves a fixed head and per-commit file sets.
type stubSyncer struct {
	mu      sync.Mutex
	head    string
	syncErr error
	trees   map[string]map[string][]byte
	fileErr map[string]error
	syncs   int
	// block, when set, is received from at the start of each Sync
	block chan struct{}
}

func (s *stubSyncer) Sync(ctx context.Context) (string, error) {
	// count on entry so a run blocked below is counted too
	s.mu.Lock()
	s.syncs++
	s.mu.Unlock()
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.head, s.syncErr
}

func (s *stubSyncer) Files(sha, _ string) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fileErr[sha]; err != nil {
		return nil, err
	}
	t, ok := s.trees[sha]
	if !ok {
		return nil, fmt.Errorf("%w: %s", gitsync.ErrTreeUnavailable, sha)
	}
	return t, nil
}

func (s *stubSyncer) syncCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.syncs
}

// recNotifier records sd_notify messages.
type recNotifier struct {
	mu   sync.Mutex
	msgs []string
}

func (n *recNotifier) Notify(msg string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.msgs = append(n.msgs, msg)
	return nil
}

func (n *recNotifier) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.msgs)
}

func (n *recNotifier) last() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.msgs) == 0 {
		return ""
	}
	return n.msgs[len(n.msgs)-1]
}

// planCall is one call of the stub plan.
type planCall struct {
	old, new quadlet.Tree
	ps       reconcile.PlanState
}

// harness is a worker with a stub syncer and stub plan/apply.
type harness struct {
	t        *testing.T
	w        *Worker
	sync     *stubSyncer
	notes    *recNotifier
	stateDir string
	plans    []planCall
	planErr  func(newTree quadlet.Tree) error
	applyRes func(sha string, p *reconcile.Plan) reconcile.Result
	applied  []string
}

func newHarness(t *testing.T, st *state.State, version string) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{t: t, stateDir: filepath.Join(dir, "state"), notes: &recNotifier{},
		sync: &stubSyncer{trees: map[string]map[string][]byte{}, fileErr: map[string]error{}}}
	if err := os.MkdirAll(h.stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if st != nil {
		if err := st.Save(state.Path(h.stateDir)); err != nil {
			t.Fatal(err)
		}
	}
	w, err := New(Options{Syncer: h.sync, Systemd: systemd.NewFake(), Notifier: h.notes,
		TargetDir: filepath.Join(dir, "target"), StateDir: h.stateDir, Version: version})
	if err != nil {
		t.Fatal(err)
	}
	w.plan = func(old, newTree quadlet.Tree, ps reconcile.PlanState) (*reconcile.Plan, *reconcile.Manifest, error) {
		h.plans = append(h.plans, planCall{old: old, new: newTree, ps: ps})
		if h.planErr != nil {
			if err := h.planErr(newTree); err != nil {
				return nil, nil, err
			}
		}
		return &reconcile.Plan{Files: newTree, Restarts: []string{"r.service"}}, reconcile.NewManifest(), nil
	}
	w.apply = func(_ context.Context, p *reconcile.Plan, _ *reconcile.Manifest,
		savePending func(reconcile.Pending) error) reconcile.Result {
		sha := h.shaOf(p.Files)
		h.applied = append(h.applied, sha)
		if err := savePending(reconcile.Pending{Stops: p.PendingStops, Restarts: p.Restarts}); err != nil {
			return reconcile.Result{Err: err}
		}
		if h.applyRes != nil {
			return h.applyRes(sha, p)
		}
		return reconcile.Result{}
	}
	h.w = w
	return h
}

// shaOf returns the commit whose tree is t; every test commit has a distinct tree.
func (h *harness) shaOf(t quadlet.Tree) string {
	h.sync.mu.Lock()
	defer h.sync.mu.Unlock()
	for sha, files := range h.sync.trees {
		if reflect.DeepEqual(quadlet.Tree(files), t) {
			return sha
		}
	}
	return ""
}

// run performs one reconcile and returns the state as persisted on disk.
func (h *harness) run() *state.State {
	h.t.Helper()
	h.w.reconcile(context.Background())
	st, err := state.Load(state.Path(h.stateDir))
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func treeOf(name string) map[string][]byte {
	return map[string][]byte{name: []byte("[Container]\nImage=x:1\n" + wantedBy)}
}

var errBad = &reconcile.CommitError{Issues: []quadlet.Issue{{File: "bad.container", Msg: "unsupported key"}}}

// badPlan rejects any tree containing bad.container.
func badPlan(newTree quadlet.Tree) error {
	if _, ok := newTree["bad.container"]; ok {
		return errBad
	}
	return nil
}

func TestRejectedHeadNotReplanned(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("bad.container")
	h.sync.head = shaB
	h.planErr = badPlan

	st := h.run()
	if st.RejectedSHA != shaB || st.RejectedByVersion != "v1" || st.LastAppliedSHA != shaA {
		t.Fatalf("after rejection: %+v", st)
	}
	if !strings.Contains(st.RejectedReason, "unsupported key") {
		t.Errorf("reason = %q", st.RejectedReason)
	}
	if len(h.applied) != 0 {
		t.Fatalf("applied %v", h.applied)
	}

	// drift-only runs: B is never planned again, A is re-applied
	for i := range 3 {
		st = h.run()
		if st.RejectedSHA != shaB || st.LastAppliedSHA != shaA || st.LastError != "" {
			t.Fatalf("run %d: %+v", i, st)
		}
	}
	for i, c := range h.plans[1:] {
		if _, bad := c.new["bad.container"]; bad {
			t.Errorf("plan %d re-planned the rejected head", i+1)
		}
	}
	if !reflect.DeepEqual(h.applied, []string{shaA, shaA, shaA}) {
		t.Errorf("applied = %v", h.applied)
	}
	want := "STATUS=applied aaaaaaa; rejected bbbbbbb: invalid commit: bad.container: unsupported key"
	if got := h.notes.last(); got != want {
		t.Errorf("status = %q, want %q", got, want)
	}

	// head moves on: the new commit is applied and the rejection cleared
	h.sync.trees[shaC] = treeOf("c.container")
	h.sync.head = shaC
	st = h.run()
	if st.LastAppliedSHA != shaC || st.RejectedSHA != "" || st.RejectedByVersion != "" || st.RejectedReason != "" {
		t.Errorf("after new head: %+v", st)
	}
}

func TestRejectedHeadWithoutAppliedCommit(t *testing.T) {
	h := newHarness(t, nil, "v1")
	h.sync.trees[shaB] = treeOf("bad.container")
	h.sync.head = shaB
	h.planErr = badPlan
	h.run()
	st := h.run()
	if len(h.plans) != 1 || len(h.applied) != 0 {
		t.Errorf("plans = %d, applied = %v", len(h.plans), h.applied)
	}
	if st.RejectedSHA != shaB {
		t.Errorf("state = %+v", st)
	}
	if got := h.notes.last(); !strings.HasPrefix(got, "STATUS=rejected bbbbbbb: ") {
		t.Errorf("status = %q", got)
	}
}

func TestVersionChangeRechecksRejectedHead(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1",
		RejectedReason: "old"}, "v2")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("b.container") // valid for v2
	h.sync.head = shaB

	st := h.run()
	if len(h.plans) != 1 || h.plans[0].new["b.container"] == nil {
		t.Fatalf("head not re-checked: %+v", h.plans)
	}
	if st.LastAppliedSHA != shaB || st.RejectedSHA != "" {
		t.Errorf("state = %+v", st)
	}

	// still invalid for the new version: rejected again, now by v2
	h2 := newHarness(t, &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1"}, "v2")
	h2.sync.trees[shaA] = treeOf("a.container")
	h2.sync.trees[shaB] = treeOf("bad.container")
	h2.sync.head = shaB
	h2.planErr = badPlan
	st = h2.run()
	if st.RejectedSHA != shaB || st.RejectedByVersion != "v2" || st.LastAppliedSHA != shaA {
		t.Errorf("state = %+v", st)
	}
}

// A restart re-checks a rejected head once: the rejection may have come from the config
// (e.g. a wrong repo.path) rather than the commit.
func TestRestartRechecksRejectedHead(t *testing.T) {
	rejected := &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1",
		RejectedReason: "path not found"}
	h := newHarness(t, rejected, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("b.container") // readable now that the config is fixed
	h.sync.head = shaB
	st := h.run()
	if st.LastAppliedSHA != shaB || st.RejectedSHA != "" || st.RejectedReason != "" {
		t.Fatalf("state = %+v", st)
	}

	// still invalid: rejected again once, then drift-only until the next restart
	h2 := newHarness(t, rejected, "v1")
	h2.sync.trees[shaA] = treeOf("a.container")
	h2.sync.trees[shaB] = treeOf("bad.container")
	h2.sync.head = shaB
	h2.planErr = badPlan
	h2.run()
	st = h2.run()
	if st.RejectedSHA != shaB || st.LastAppliedSHA != shaA || !strings.Contains(st.RejectedReason, "unsupported key") {
		t.Fatalf("state = %+v", st)
	}
	if len(h2.plans) != 2 || h2.plans[0].new["bad.container"] == nil || h2.plans[1].new["bad.container"] != nil {
		t.Errorf("plans = %+v, want the head once, then the applied commit", h2.plans)
	}
}

// Pending stops are persisted by a failed apply, passed to the next plan, and cleared by
// a completed one.
func TestPendingStopsPersisted(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("b.container")
	h.sync.head = shaB
	plan := h.w.plan
	h.w.plan = func(old, newTree quadlet.Tree, ps reconcile.PlanState) (*reconcile.Plan, *reconcile.Manifest, error) {
		p, m, err := plan(old, newTree, ps)
		if p != nil {
			p.PendingStops = []string{"a.service"}
		}
		return p, m, err
	}
	h.applyRes = func(string, *reconcile.Plan) reconcile.Result {
		return reconcile.Result{Err: &reconcile.HostError{Issues: []quadlet.Issue{{File: ".", Msg: "stop failed"}}}}
	}
	st := h.run()
	if !reflect.DeepEqual(st.PendingStops, []string{"a.service"}) {
		t.Fatalf("pending stops = %v", st.PendingStops)
	}

	h.applyRes = nil
	st = h.run()
	if got := h.plans[1].ps.PendingStops; !reflect.DeepEqual(got, []string{"a.service"}) {
		t.Errorf("pending stops passed to plan = %v", got)
	}
	if st.LastAppliedSHA != shaB || len(st.PendingStops) != 0 {
		t.Errorf("state = %+v", st)
	}
}

// A host or transient failure on a new head clears the rejection of an older head.
func TestStaleRejectionCleared(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1",
		RejectedReason: "bad"}, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaC] = treeOf("c.container")
	h.sync.head = shaC
	h.planErr = func(quadlet.Tree) error {
		return &reconcile.HostError{Issues: []quadlet.Issue{{File: "c.container", Msg: "exists on the host"}}}
	}
	st := h.run()
	if st.RejectedSHA != "" || st.RejectedByVersion != "" || st.RejectedReason != "" ||
		!strings.Contains(st.LastError, "host conflict") {
		t.Errorf("state = %+v", st)
	}
}

func TestFailedUnitsRetried(t *testing.T) {
	h := newHarness(t, nil, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.head = shaA
	fail := true
	h.applyRes = func(sha string, _ *reconcile.Plan) reconcile.Result {
		r := reconcile.Result{}
		if fail {
			r.UnitErrors = map[string]string{"a.service": "start failed"}
		}
		return r
	}

	st := h.run()
	if st.LastAppliedSHA != shaA || !reflect.DeepEqual(st.UnitErrors, map[string]string{"a.service": "start failed"}) {
		t.Fatalf("state = %+v", st)
	}
	if len(st.PendingRestarts) != 0 {
		t.Errorf("pending restarts not cleared: %v", st.PendingRestarts)
	}

	fail = false
	st = h.run()
	if got := h.plans[1].ps.FailedUnits; !reflect.DeepEqual(got, []string{"a.service"}) {
		t.Errorf("failed units passed to plan = %v", got)
	}
	if len(st.UnitErrors) != 0 {
		t.Errorf("unit errors not cleared: %v", st.UnitErrors)
	}
	// the old tree is known from the second run on
	if h.plans[0].old != nil || h.plans[1].old == nil {
		t.Errorf("old trees: %v, %v", h.plans[0].old, h.plans[1].old)
	}
}

func TestHostErrorRetriedEveryRun(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("b.container")
	h.sync.head = shaB
	hostErr := &reconcile.HostError{Issues: []quadlet.Issue{{File: "b.container", Msg: "exists on the host"}}}
	h.planErr = func(quadlet.Tree) error { return hostErr }

	for i := range 3 {
		st := h.run()
		if st.LastAppliedSHA != shaA || st.RejectedSHA != "" || !strings.Contains(st.LastError, "host conflict") {
			t.Fatalf("run %d: %+v", i, st)
		}
	}
	if len(h.plans) != 3 {
		t.Errorf("planned %d times", len(h.plans))
	}
	if got := h.notes.last(); got != "STATUS=error: host conflict: b.container: exists on the host" {
		t.Errorf("status = %q", got)
	}

	// a host error from apply keeps the pending restarts saved before touching files
	h.planErr = nil
	h.applyRes = func(sha string, _ *reconcile.Plan) reconcile.Result {
		return reconcile.Result{Err: hostErr}
	}
	st := h.run()
	if st.LastAppliedSHA != shaA || !reflect.DeepEqual(st.PendingRestarts, []string{"r.service"}) {
		t.Errorf("state = %+v", st)
	}

	// cleared: applies, and pending restarts go away
	h.applyRes = nil
	st = h.run()
	if st.LastAppliedSHA != shaB || st.LastError != "" || len(st.PendingRestarts) != 0 || st.LastSuccessTime.IsZero() {
		t.Errorf("state = %+v", st)
	}
}

func TestSyncError(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
	h.sync.syncErr = errors.New("connection refused")
	st := h.run()
	if st.LastAppliedSHA != shaA || st.LastError != "sync: connection refused" || st.LastAttemptTime.IsZero() {
		t.Errorf("state = %+v", st)
	}
	if len(h.plans) != 0 {
		t.Error("planned after sync error")
	}
	want := []string{"STATUS=syncing", "STATUS=error: sync: connection refused"}
	if got := h.notes.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("notes = %q", got)
	}
}

func TestTargetTreeErrors(t *testing.T) {
	t.Run("commit error rejects", func(t *testing.T) {
		h := newHarness(t, nil, "v1")
		h.sync.head = shaB
		h.sync.fileErr[shaB] = &gitsync.CommitError{Issues: []quadlet.Issue{{File: "system", Msg: "path not found in commit"}}}
		st := h.run()
		if st.RejectedSHA != shaB || len(h.plans) != 0 {
			t.Errorf("state = %+v", st)
		}
	})
	t.Run("unavailable tree is transient", func(t *testing.T) {
		h := newHarness(t, nil, "v1")
		h.sync.head = shaB
		st := h.run()
		if st.RejectedSHA != "" || !strings.Contains(st.LastError, "tree unavailable") {
			t.Errorf("state = %+v", st)
		}
	})
	t.Run("unavailable old tree is unknown", func(t *testing.T) {
		h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
		h.sync.trees[shaB] = treeOf("b.container")
		h.sync.head = shaB
		st := h.run()
		if len(h.plans) != 1 || h.plans[0].old != nil || st.LastAppliedSHA != shaB {
			t.Errorf("plans = %+v, state = %+v", h.plans, st)
		}
	})
	t.Run("drift-only with an applied commit that is now invalid is an error", func(t *testing.T) {
		h := newHarness(t, &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1",
			RejectedReason: "bad"}, "v1")
		h.w.rechecked = true // as after the first run since start
		h.sync.head = shaB
		h.sync.fileErr[shaA] = &gitsync.CommitError{Issues: []quadlet.Issue{{File: "system", Msg: "path not found in commit"}}}
		st := h.run()
		if st.RejectedSHA != shaB || st.RejectedReason != "bad" || st.LastAppliedSHA != shaA ||
			!strings.Contains(st.LastError, "path not found") {
			t.Errorf("state = %+v", st)
		}
		if len(h.plans) != 0 {
			t.Errorf("planned %d times", len(h.plans))
		}
	})
	t.Run("old tree read failure fails the run", func(t *testing.T) {
		h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
		h.sync.trees[shaB] = treeOf("b.container")
		h.sync.head = shaB
		h.sync.fileErr[shaA] = errors.New("read objects: input/output error")
		st := h.run()
		if len(h.plans) != 0 || st.LastAppliedSHA != shaA || !strings.Contains(st.LastError, "input/output error") {
			t.Errorf("plans = %d, state = %+v", len(h.plans), st)
		}
	})
	t.Run("drift-only with invalid applied tree is an error", func(t *testing.T) {
		h := newHarness(t, &state.State{LastAppliedSHA: shaA, RejectedSHA: shaB, RejectedByVersion: "v1",
			RejectedReason: "bad"}, "v1")
		h.w.rechecked = true // as after the first run since start
		h.sync.trees[shaA] = treeOf("bad.container")
		h.sync.head = shaB
		h.planErr = badPlan
		st := h.run()
		if st.RejectedSHA != shaB || st.RejectedReason != "bad" || st.LastError == "" {
			t.Errorf("state = %+v", st)
		}
		if got := h.notes.last(); !strings.HasSuffix(got, "; rejected bbbbbbb: bad") {
			t.Errorf("status = %q", got)
		}
	})
}

func TestStateSaveErrors(t *testing.T) {
	h := newHarness(t, &state.State{LastAppliedSHA: shaA}, "v1")
	var logs bytes.Buffer
	h.w.log = slog.New(slog.NewTextHandler(&logs, nil))
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.trees[shaB] = treeOf("b.container")
	h.sync.head = shaB

	// state.json replaced by a non-empty directory: every save fails
	p := state.Path(h.stateDir)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	h.w.reconcile(context.Background())

	if h.w.st.LastAppliedSHA != shaA || !strings.Contains(h.w.st.LastError, "rename") {
		t.Errorf("state = %+v", h.w.st)
	}
	if !strings.Contains(logs.String(), "save state") {
		t.Errorf("save failure not logged:\n%s", logs.String())
	}
	if got := h.notes.last(); !strings.HasPrefix(got, "STATUS=error: ") {
		t.Errorf("status = %q", got)
	}
}

func TestStatusMessages(t *testing.T) {
	h := newHarness(t, nil, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.head = shaA
	h.applyRes = func(sha string, _ *reconcile.Plan) reconcile.Result {
		return reconcile.Result{
			UnitErrors: map[string]string{"a.service": "x", "b.service": "y"},
			Warnings:   []quadlet.Issue{{File: "x.conf", Msg: "w"}}}
	}
	h.run()
	want := []string{"STATUS=syncing", "STATUS=applying aaaaaaa", "STATUS=applied aaaaaaa (2 unit errors, 1 warning)"}
	if got := h.notes.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("notes = %q", got)
	}

	tests := []struct {
		unitErrs, warnings int
		want               string
	}{
		{0, 0, ""},
		{1, 0, " (1 unit error)"},
		{0, 2, " (2 warnings)"},
		{3, 1, " (3 unit errors, 1 warning)"},
	}
	for _, tc := range tests {
		if got := counts(tc.unitErrs, tc.warnings); got != tc.want {
			t.Errorf("counts(%d, %d) = %q, want %q", tc.unitErrs, tc.warnings, got, tc.want)
		}
	}

	long := strings.Repeat("x", 300) + "\nsecond line"
	if got := shorten(long); len([]rune(got)) != maxStatusLen || !strings.HasSuffix(got, "...") {
		t.Errorf("shorten = %q", got)
	}
	if got := shorten("one\ntwo"); got != "one" {
		t.Errorf("shorten = %q", got)
	}
	if got := short("abc"); got != "abc" {
		t.Errorf("short = %q", got)
	}
}

func TestTriggerCoalesces(t *testing.T) {
	h := newHarness(t, nil, "v1")
	for range 5 {
		h.w.Trigger()
	}
	if n := len(h.w.trigger); n != 1 {
		t.Errorf("pending triggers = %d", n)
	}
}

func TestRunCoalescesTriggersDuringReconcile(t *testing.T) {
	h := newHarness(t, nil, "v1")
	h.sync.trees[shaA] = treeOf("a.container")
	h.sync.head = shaA
	h.sync.block = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.w.Run(ctx)
		close(done)
	}()

	// the first reconcile is triggered by Run itself and blocks in Sync
	waitFor(t, func() bool { return slices.Contains(h.notes.all(), "STATUS=syncing") })
	if got := h.notes.all()[0]; got != "READY=1" {
		t.Errorf("first message = %q, want READY=1", got)
	}
	for range 10 {
		h.w.Trigger()
	}
	h.sync.block <- struct{}{} // first run
	h.sync.block <- struct{}{} // the coalesced second run
	waitFor(t, func() bool { return h.sync.syncCount() == 2 && strings.HasPrefix(h.notes.last(), "STATUS=applied") })
	// all ten triggers were merged into the second run: none is left for a third
	if n := len(h.w.trigger); n != 0 {
		t.Errorf("pending triggers after the coalesced run = %d", n)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after cancel")
	}
	if n := h.sync.syncCount(); n != 2 {
		t.Errorf("syncs = %d, want 2", n)
	}
}

func TestPoll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	done := make(chan struct{})
	go func() {
		Poll(ctx, 5*time.Millisecond, func() { n.Add(1) })
		close(done)
	}()
	waitFor(t, func() bool { return n.Load() >= 3 })
	cancel()
	<-done
}

func TestNew(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	stateDir := filepath.Join(dir, "state")
	for _, d := range []string{target, stateDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(target, ".a.container"+reconcile.TempSuffix)
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&state.State{LastAppliedSHA: shaA}).Save(state.Path(stateDir)); err != nil {
		t.Fatal(err)
	}
	opts := Options{Syncer: &stubSyncer{}, Systemd: systemd.NewFake(), TargetDir: target, StateDir: stateDir}
	w, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale temp file not removed")
	}
	if w.st.LastAppliedSHA != shaA {
		t.Errorf("state not loaded: %+v", w.st)
	}

	if err := os.WriteFile(state.Path(stateDir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(opts); err == nil {
		t.Error("corrupt state accepted")
	}
	if _, err := New(Options{TargetDir: target, StateDir: stateDir}); err == nil {
		t.Error("missing deps accepted")
	}
	if _, err := New(Options{Syncer: &stubSyncer{}, Systemd: systemd.NewFake()}); err == nil {
		t.Error("missing dirs accepted")
	}
}

// TestDefaultPlanApply runs the real plan and apply against a temp target dir and the Fake.
func TestDefaultPlanApply(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	fake := systemd.NewFake()
	syncer := &stubSyncer{head: shaA, trees: map[string]map[string][]byte{
		shaA: {"web.container": []byte("[Container]\nImage=web:1\n" + wantedBy)},
		shaB: {"web.container": []byte("[Container]\nImage=web:2\n" + wantedBy)},
	}}
	w, err := New(Options{Syncer: syncer, Systemd: fake, Notifier: &recNotifier{}, TargetDir: target, StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	w.reconcile(context.Background())
	data, err := os.ReadFile(filepath.Join(target, "web.container")) //nolint:gosec // test path
	if err != nil || string(data) != "[Container]\nImage=web:1\n"+wantedBy {
		t.Fatalf("target file = %q, %v", data, err)
	}
	syncer.head = shaB
	w.reconcile(context.Background())

	var got []string
	for _, c := range fake.Calls() {
		got = append(got, fmt.Sprintf("%s %v %v", c.Op, c.Units, c.Restart))
	}
	want := []string{"reload [] []", "start-or-restart [web.service] []", "reload [] []", "start-or-restart [] [web.service]"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q", got)
	}
	st, err := state.Load(state.Path(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if st.LastAppliedSHA != shaB || len(st.PendingRestarts) != 0 {
		t.Errorf("state = %+v", st)
	}

	// a corrupt manifest fails the run without advancing
	if err := os.WriteFile(reconcile.ManifestPath(stateDir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	syncer.head = shaA
	w.reconcile(context.Background())
	if w.st.LastAppliedSHA != shaB || w.st.LastError == "" {
		t.Errorf("state = %+v", w.st)
	}
}

func TestSdNotifierOutsideSystemd(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := (SdNotifier{}).Notify("STATUS=test"); err != nil {
		t.Errorf("notify: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}
