package reconcile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/dintel/svcman/internal/quadlet"
	"github.com/dintel/svcman/internal/systemd"
)

const ctrC = "[Container]\nImage=c:1\n" + wantedBy

// testHost simulates a host running reconciles the way the worker does: the last applied
// tree, pending restarts and failed units stand in for the state file.
type testHost struct {
	t        *testing.T
	target   string
	manifest string
	fake     *systemd.Fake
	mgr      systemd.Manager
	old      quadlet.Tree
	pending  []string
	stops    []string // pending stops
	failed   []string
	events   *[]string
}

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	dir := t.TempDir()
	h := &testHost{t: t, target: filepath.Join(dir, "target"), manifest: filepath.Join(dir, ManifestFile),
		fake: systemd.NewFake(), events: &[]string{}}
	h.mgr = &recorder{Manager: h.fake, events: h.events}
	return h
}

// recorder logs each systemd call into a shared event list.
type recorder struct {
	systemd.Manager
	events *[]string
}

func (r *recorder) Reload(ctx context.Context) error {
	*r.events = append(*r.events, "reload")
	return r.Manager.Reload(ctx)
}

func (r *recorder) Stop(ctx context.Context, units []string) (map[string]error, error) {
	*r.events = append(*r.events, "stop")
	return r.Manager.Stop(ctx, units)
}

func (r *recorder) StartOrRestart(ctx context.Context, start, restart, tryRestart []string) (map[string]error, error) {
	*r.events = append(*r.events, "start")
	return r.Manager.StartOrRestart(ctx, start, restart, tryRestart)
}

// reconcile plans and applies newTree, updating the simulated state like the worker would.
func (h *testHost) reconcile(newTree quadlet.Tree, fault func(faultPoint, int) error) (*Plan, Result) {
	h.t.Helper()
	m, err := LoadManifest(h.manifest)
	if err != nil {
		h.t.Fatal(err)
	}
	hv, err := CollectHostView(h.target, m, newTree)
	if err != nil {
		h.t.Fatal(err)
	}
	p, err := MakePlan(h.old, newTree, m, hv,
		PlanState{PendingRestarts: h.pending, PendingStops: h.stops, FailedUnits: h.failed})
	if err != nil {
		return nil, Result{Err: err}
	}
	a := &Applier{TargetDir: h.target, ManifestPath: h.manifest, Systemd: h.mgr, fault: fault}
	res := a.Apply(context.Background(), p, m, func(pn Pending) error {
		*h.events = append(*h.events, "pending")
		h.pending, h.stops = slices.Clone(pn.Restarts), slices.Clone(pn.Stops)
		return nil
	})
	if KindOf(res.Err) == KindNone {
		h.old, h.pending, h.stops, h.failed = newTree, nil, nil, nil
		for u := range res.UnitErrors {
			h.failed = append(h.failed, u)
		}
		sort.Strings(h.failed)
	}
	return p, res
}

func (h *testHost) mustApply(newTree quadlet.Tree) Result {
	h.t.Helper()
	_, res := h.reconcile(newTree, nil)
	if KindOf(res.Err) != KindNone {
		h.t.Fatalf("apply: %v (%s)", res.Err, KindOf(res.Err))
	}
	return res
}

// assertConverged checks that target_dir and the manifest match tree exactly.
func (h *testHost) assertConverged(want quadlet.Tree) {
	h.t.Helper()
	got := quadlet.Tree{}
	err := filepath.WalkDir(h.target, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(h.target, p)
		data, err := os.ReadFile(p) //nolint:gosec // test file
		got[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if len(got) != len(want) {
		h.t.Fatalf("disk has %v, want %v", sortedKeys(got), sortedKeys(want))
	}
	for p, data := range want {
		if string(got[p]) != string(data) {
			h.t.Fatalf("%s = %q, want %q", p, got[p], data)
		}
	}
	m, err := LoadManifest(h.manifest)
	if err != nil {
		h.t.Fatal(err)
	}
	wm := manifestOf(want)
	if len(m.Files) != len(wm.Files) {
		h.t.Fatalf("manifest has %v, want %v", sortedKeys(m.Files), sortedKeys(wm.Files))
	}
	for p, e := range wm.Files {
		if g := m.Files[p]; g.SHA256 != e.SHA256 || !slices.Equal(g.Units, e.Units) {
			h.t.Fatalf("manifest %s = %+v, want %+v", p, g, e)
		}
	}
}

func (h *testHost) writeDisk(rel, data string) {
	h.t.Helper()
	p := filepath.Join(h.target, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func TestApplyCallOrder(t *testing.T) {
	h := newTestHost(t)
	h.mustApply(tree("web/a.container", ctrA, "db/b.container", ctrB))
	*h.events = nil
	h.fake.Reset()

	next := tree("web/a.container", ctrA2)
	var diskAtPending, diskAtReload string
	a := &Applier{TargetDir: h.target, ManifestPath: h.manifest, Systemd: h.mgr}
	a.fault = func(fp faultPoint, _ int) error {
		if fp == faultBeforeReload {
			diskAtReload = readFile(t, filepath.Join(h.target, "web/a.container"))
		}
		return nil
	}
	m, _ := LoadManifest(h.manifest)
	hv, err := CollectHostView(h.target, m, next)
	if err != nil {
		t.Fatal(err)
	}
	p, err := MakePlan(h.old, next, m, hv, PlanState{})
	if err != nil {
		t.Fatal(err)
	}
	res := a.Apply(context.Background(), p, m, func(pn Pending) error {
		*h.events = append(*h.events, "pending")
		diskAtPending = readFile(t, filepath.Join(h.target, "web/a.container"))
		if !slices.Equal(pn.Restarts, []string{"a.service"}) || !slices.Equal(pn.Stops, []string{"b.service"}) {
			t.Errorf("pending = %+v", pn)
		}
		return nil
	})
	if KindOf(res.Err) != KindNone || res.Err != nil {
		t.Fatalf("apply: %v", res.Err)
	}
	if want := []string{"pending", "stop", "reload", "start"}; !slices.Equal(*h.events, want) {
		t.Fatalf("events = %v, want %v", *h.events, want)
	}
	if diskAtPending != ctrA || diskAtReload != ctrA2 {
		t.Fatalf("disk at pending %q, at reload %q", diskAtPending, diskAtReload)
	}
	calls := h.fake.Calls()
	if !slices.Equal(calls[0].Units, []string{"b.service"}) || !slices.Equal(calls[2].Restart, []string{"a.service"}) {
		t.Fatalf("calls = %+v", calls)
	}
	if !slices.Equal(res.Written, []string{"web/a.container"}) ||
		!slices.Equal(res.Deleted, []string{"db/b.container"}) || !slices.Equal(res.Stopped, []string{"b.service"}) ||
		!slices.Equal(res.Restarted, []string{"a.service"}) {
		t.Fatalf("result = %+v", res)
	}
	h.assertConverged(next)
	if _, err := os.Stat(filepath.Join(h.target, "db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("empty db dir not removed: %v", err)
	}
	if _, err := os.Stat(h.target); err != nil {
		t.Fatalf("target dir removed: %v", err)
	}
}

func TestApplyFirstRunAndModes(t *testing.T) {
	h := newTestHost(t)
	res := h.mustApply(tree("web/a.container", ctrA, "README.md", "x"))
	if !slices.Equal(res.Started, []string{"a.service"}) {
		t.Fatalf("started = %v", res.Started)
	}
	for p, want := range map[string]fs.FileMode{"web/a.container": 0o644, "web": fs.ModeDir | 0o755} {
		st, err := os.Stat(filepath.Join(h.target, p))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != want {
			t.Errorf("%s mode = %v, want %v", p, st.Mode(), want)
		}
	}
}

func TestApplyAdopt(t *testing.T) {
	h := newTestHost(t)
	h.writeDisk("a.container", ctrA)
	res := h.mustApply(tree("a.container", ctrA))
	if !slices.Equal(res.Adopted, []string{"a.container"}) || len(res.Written) != 0 {
		t.Fatalf("result = %+v", res)
	}
	h.assertConverged(tree("a.container", ctrA))
}

func TestApplyPartialWrite(t *testing.T) {
	h := newTestHost(t)
	base := tree("db/b.container", ctrB, "web/a.container", ctrA)
	h.mustApply(base)

	// an owned file replaced by a non-empty directory can't be overwritten
	blocker := filepath.Join(h.target, "web", "a.container")
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	h.writeDisk("web/a.container/x", "x")
	h.fake.Reset()

	next := tree("db/b.container", "[Container]\nImage=b:2\n"+wantedBy, "web/a.container", ctrA2)
	_, res := h.reconcile(next, nil)
	if KindOf(res.Err) != KindHost {
		t.Fatalf("errKind = %s (%v), want host", KindOf(res.Err), res.Err)
	}
	ops := opsOf(h.fake.Calls())
	if !slices.Equal(ops, []string{systemd.OpReload}) {
		t.Fatalf("calls = %v, want reload only", ops)
	}
	if !slices.Equal(res.Written, []string{"db/b.container"}) {
		t.Fatalf("written = %v", res.Written)
	}
	m, _ := LoadManifest(h.manifest)
	if m.Files["db/b.container"].SHA256 != Hash(next["db/b.container"]) {
		t.Fatal("manifest not saved after the successful write")
	}
	if !slices.Equal(h.pending, []string{"a.service", "b.service"}) {
		t.Fatalf("pending = %v", h.pending)
	}

	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	h.fake.Reset()
	_, res = h.reconcile(next, nil)
	if KindOf(res.Err) != KindNone {
		t.Fatalf("rerun: %v", res.Err)
	}
	if !slices.Equal(res.Restarted, []string{"a.service", "b.service"}) {
		t.Fatalf("restarted = %v", res.Restarted)
	}
	h.assertConverged(next)
}

func TestApplyFaultsConverge(t *testing.T) {
	base := tree("a.container", ctrA, "b.container", ctrB, "c.container", ctrC)
	type scenario struct {
		name    string
		prepare func(h *testHost) // runs after base is applied
		next    quadlet.Tree      // the tree whose apply is interrupted
		// rerun is the tree of the run after the fault, when the head moved in between;
		// next when nil
		rerun    quadlet.Tree
		restarts []string // must be restarted by the time the host converges
		starts   []string
	}
	scenarios := []scenario{
		{
			name:     "commit change",
			next:     tree("a.container", ctrA2, "b.container", ctrB, "d.container", "[Container]\nImage=d:1\n"+wantedBy),
			restarts: []string{"a.service"}, starts: []string{"d.service"},
		},
		{
			name:     "multi delete",
			next:     tree("a.container", ctrA2),
			restarts: []string{"a.service"},
		},
		{
			name:     "drift only",
			prepare:  func(h *testHost) { h.writeDisk("b.container", "[Container]\nImage=evil\n"+wantedBy) },
			next:     base,
			restarts: []string{"b.service"},
		},
		{
			name:  "head reverted after delete",
			next:  tree("a.container", ctrA2),
			rerun: base,
		},
		{
			name:  "head reverted after rename",
			next:  tree("a.container", ctrA, "b.container", ctrB, "c.container", ctrC+"ServiceName=cnew\n"),
			rerun: base,
		},
		{
			name:     "head moves on after delete",
			next:     tree("a.container", ctrA2),
			rerun:    tree("a.container", ctrA2, "b.container", ctrB),
			restarts: []string{"a.service"},
		},
	}
	faults := []struct {
		name string
		fp   faultPoint
		n    int
	}{
		{"after stop", faultAfterStop, 0},
		{"after write 1", faultAfterWrite, 1},
		{"after write 2", faultAfterWrite, 2},
		{"after delete 1", faultAfterDelete, 1},
		{"after delete 2", faultAfterDelete, 2},
		{"before reload", faultBeforeReload, 0},
		{"before restarts", faultBeforeRestarts, 0},
	}
	for _, sc := range scenarios {
		for _, f := range faults {
			t.Run(sc.name+"/"+f.name, func(t *testing.T) {
				h := newTestHost(t)
				h.mustApply(base)
				if sc.prepare != nil {
					sc.prepare(h)
				}
				fired := false
				_, res := h.reconcile(sc.next, func(fp faultPoint, n int) error {
					if fp == f.fp && n == f.n {
						fired = true
						return errors.New("crash")
					}
					return nil
				})
				if !fired {
					if KindOf(res.Err) != KindNone {
						t.Fatalf("apply without fault: %v", res.Err)
					}
					t.Skip("fault point not reached in this scenario")
				}
				if KindOf(res.Err) == KindNone {
					t.Fatal("errKind none after a fault")
				}

				final := sc.next
				if sc.rerun != nil {
					final = sc.rerun
				}
				h.fake.Reset()
				_, res = h.reconcile(final, nil)
				if KindOf(res.Err) != KindNone {
					t.Fatalf("rerun: %v", res.Err)
				}
				h.assertConverged(final)
				calls := h.fake.Calls()
				for _, u := range append(slices.Clone(sc.restarts), sc.starts...) {
					if !h.fake.Current(u) {
						t.Errorf("%s doesn't run the current config: calls %+v", u, calls)
					}
				}
				for _, u := range sc.restarts {
					if last := calls[len(calls)-1]; !slices.Contains(last.Restart, u) {
						t.Errorf("%s not restarted on rerun: %+v", u, last)
					}
				}
				// every unit of the final tree runs, and nothing else
				if got, want := h.fake.ActiveUnits(), quadlet.Validate(final).UnitList(); !slices.Equal(got, want) {
					t.Errorf("active units = %v, want %v (calls %+v)", got, want, calls)
				}
				if ops := opsOf(calls); len(sc.restarts)+len(sc.starts) > 0 && !slices.Contains(ops, systemd.OpReload) {
					t.Errorf("no reload before restarting on rerun: %v", ops)
				}
				if h.pending != nil || h.stops != nil {
					t.Errorf("pending restarts %v, stops %v after convergence", h.pending, h.stops)
				}
			})
		}
	}
}

func TestApplySystemdErrors(t *testing.T) {
	base := tree("a.container", ctrA, "b.container", ctrB)
	next := tree("a.container", ctrA2)
	tests := []struct {
		name     string
		setup    func(f *systemd.Fake)
		kind     Kind
		wantOps  []string
		filesNew bool
	}{
		{name: "reload failure", setup: func(f *systemd.Fake) { f.ReloadErr = errors.New("boom") },
			kind: KindHost, wantOps: []string{systemd.OpStop, systemd.OpReload}, filesNew: true},
		{name: "reload cancelled", setup: func(f *systemd.Fake) { f.CancelOn = systemd.OpReload },
			kind: KindTransient, wantOps: []string{systemd.OpStop, systemd.OpReload}, filesNew: true},
		{name: "stop cancelled", setup: func(f *systemd.Fake) { f.CancelOn = systemd.OpStop },
			kind: KindTransient, wantOps: []string{systemd.OpStop}, filesNew: false},
		{name: "restart cancelled", setup: func(f *systemd.Fake) { f.CancelOn = systemd.OpStartOrRestart },
			kind: KindTransient, wantOps: []string{systemd.OpStop, systemd.OpReload, systemd.OpStartOrRestart},
			filesNew: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHost(t)
			h.mustApply(base)
			h.fake.Reset()
			tt.setup(h.fake)
			_, res := h.reconcile(next, nil)
			if KindOf(res.Err) != tt.kind || res.Err == nil {
				t.Fatalf("errKind = %s (%v), want %s", KindOf(res.Err), res.Err, tt.kind)
			}
			if ops := opsOf(h.fake.Calls()); !slices.Equal(ops, tt.wantOps) {
				t.Fatalf("ops = %v, want %v", ops, tt.wantOps)
			}
			if got := readFile(t, filepath.Join(h.target, "a.container")); (got == ctrA2) != tt.filesNew {
				t.Fatalf("a.container = %q", got)
			}

			// once systemd recovers, the host converges and a is restarted
			h.fake.ReloadErr, h.fake.CancelOn = nil, ""
			h.fake.Reset()
			_, res = h.reconcile(next, nil)
			if KindOf(res.Err) != KindNone {
				t.Fatalf("rerun: %v", res.Err)
			}
			if !slices.Contains(res.Restarted, "a.service") {
				t.Fatalf("restarted = %v", res.Restarted)
			}
			h.assertConverged(next)
		})
	}
}

func TestApplyPerUnitFailure(t *testing.T) {
	h := newTestHost(t)
	h.fake.UnitErrors["a.service"] = errors.New("start failed")
	res := h.mustApply(tree("a.container", ctrA, "b.container", ctrB))
	if res.Err != nil || res.UnitErrors["a.service"] != "start failed" || len(res.UnitErrors) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Equal(res.Started, []string{"b.service"}) {
		t.Fatalf("started = %v", res.Started)
	}

	// the failed unit is retried on the next run
	delete(h.fake.UnitErrors, "a.service")
	h.fake.Reset()
	res = h.mustApply(tree("a.container", ctrA, "b.container", ctrB))
	if !slices.Equal(res.Restarted, []string{"a.service"}) || len(res.Started) != 0 || len(res.UnitErrors) != 0 {
		t.Fatalf("retry result = %+v", res)
	}
	if !h.fake.Current("a.service") || !h.fake.Active("b.service") {
		t.Fatalf("active = %v", h.fake.ActiveUnits())
	}
}

// A unit whose restart failed may still run its old config: the retry must restart it,
// since a start of an active unit is a no-op.
func TestApplyFailedRestartRetriedAsRestart(t *testing.T) {
	h := newTestHost(t)
	h.mustApply(tree("a.container", ctrA))
	h.fake.UnitErrors["a.service"] = errors.New("restart failed")
	res := h.mustApply(tree("a.container", ctrA2))
	if res.UnitErrors["a.service"] == "" || !h.fake.Active("a.service") || h.fake.Current("a.service") {
		t.Fatalf("result = %+v, a active=%v current=%v", res, h.fake.Active("a.service"), h.fake.Current("a.service"))
	}

	delete(h.fake.UnitErrors, "a.service")
	h.fake.Reset()
	res = h.mustApply(tree("a.container", ctrA2))
	if !slices.Equal(res.Restarted, []string{"a.service"}) || !h.fake.Current("a.service") {
		t.Fatalf("retry result = %+v, calls = %+v", res, h.fake.Calls())
	}
}

func TestApplyStopFailureBlocks(t *testing.T) {
	h := newTestHost(t)
	base := tree("a.container", ctrA, "b.container", ctrB)
	h.mustApply(base)
	h.fake.UnitErrors["b.service"] = errors.New("stop failed")
	h.fake.Reset()

	// a unit that won't stop keeps its file: deleting it would orphan the running service
	next := tree("a.container", ctrA2)
	_, res := h.reconcile(next, nil)
	if KindOf(res.Err) != KindHost || !strings.Contains(res.Err.Error(), "stop b.service: stop failed") {
		t.Fatalf("errKind = %s (%v), want a host error naming b.service", KindOf(res.Err), res.Err)
	}
	if ops := opsOf(h.fake.Calls()); !slices.Equal(ops, []string{systemd.OpStop}) {
		t.Fatalf("ops = %v, want stop only", ops)
	}
	h.assertConverged(base)

	// the next run re-issues the stop and converges
	delete(h.fake.UnitErrors, "b.service")
	h.fake.Reset()
	_, res = h.reconcile(next, nil)
	if KindOf(res.Err) != KindNone {
		t.Fatalf("rerun: %v", res.Err)
	}
	calls := h.fake.Calls()
	if calls[0].Op != systemd.OpStop || !slices.Equal(calls[0].Units, []string{"b.service"}) {
		t.Fatalf("stop not re-issued: %+v", calls)
	}
	if !slices.Equal(res.Restarted, []string{"a.service"}) {
		t.Fatalf("restarted = %v", res.Restarted)
	}
	h.assertConverged(next)
}

func TestApplyNothingToDo(t *testing.T) {
	h := newTestHost(t)
	base := tree("a.container", ctrA)
	h.mustApply(base)
	before, err := os.Stat(h.manifest)
	if err != nil {
		t.Fatal(err)
	}
	*h.events = nil
	h.fake.Reset()

	_, res := h.reconcile(base, nil)
	if KindOf(res.Err) != KindNone {
		t.Fatalf("apply: %v", res.Err)
	}
	if len(*h.events) != 0 {
		t.Fatalf("events = %v, want none (no pending save, no systemd call)", *h.events)
	}
	after, err := os.Stat(h.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("manifest rewritten for an empty plan")
	}

	// a stale manifest entry is still corrected without any other action
	m, _ := LoadManifest(h.manifest)
	m.Files["a.container"] = FileEntry{SHA256: Hash([]byte(ctrA)), Units: []string{"old.service"}}
	p := &Plan{Files: base, Manifest: manifestOf(base)}
	a := &Applier{TargetDir: h.target, ManifestPath: h.manifest, Systemd: h.mgr}
	if res := a.Apply(context.Background(), p, m, func(Pending) error { return nil }); KindOf(res.Err) != KindNone {
		t.Fatalf("apply: %v", res.Err)
	}
	h.assertConverged(base)
}

func TestApplyRejectsEscapingPaths(t *testing.T) {
	h := newTestHost(t)
	a := &Applier{TargetDir: h.target, ManifestPath: h.manifest, Systemd: h.mgr}
	for _, rel := range []string{"../evil.container", "a/../../evil.container", "/etc/evil.container"} {
		if err := a.writeFile(rel, []byte(ctrA)); err == nil || !strings.Contains(err.Error(), "escapes") {
			t.Errorf("writeFile(%q) = %v, want an escape error", rel, err)
		}
		if err := a.deleteFile(rel); err == nil || !strings.Contains(err.Error(), "escapes") {
			t.Errorf("deleteFile(%q) = %v, want an escape error", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.target), "evil.container")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file written outside the target dir: %v", err)
	}
}

func TestApplySavePendingFailure(t *testing.T) {
	h := newTestHost(t)
	p := &Plan{Files: tree("a.container", ctrA), Manifest: manifestOf(tree("a.container", ctrA)),
		Writes: []string{"a.container"}, Starts: []string{"a.service"}, Reload: true}
	a := &Applier{TargetDir: h.target, ManifestPath: h.manifest, Systemd: h.mgr}
	res := a.Apply(context.Background(), p, NewManifest(), func(Pending) error { return errors.New("disk full") })
	if KindOf(res.Err) != KindHost {
		t.Fatalf("errKind = %s", KindOf(res.Err))
	}
	if _, err := os.Stat(filepath.Join(h.target, "a.container")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("file written after pending save failed")
	}
}

func TestCleanupTemp(t *testing.T) {
	dir := t.TempDir()
	files := map[string]bool{ // path -> survives
		".a.container" + TempSuffix:  false,
		"web/.b.volume" + TempSuffix: false,
		"a.container":                true,
		"web/b.volume":               true,
		"notes" + TempSuffix:         true, // not hidden: not ours
		"web/.keep":                  true,
	}
	for p := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := CleanupTemp(dir); err != nil {
		t.Fatal(err)
	}
	for p, survives := range files {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p)))
		if (err == nil) != survives {
			t.Errorf("%s: exists=%v, want %v", p, err == nil, survives)
		}
	}
	if err := CleanupTemp(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
}

func TestTempNameIsNotQuadlet(t *testing.T) {
	name := tempName("/etc/containers/systemd/web/a.container")
	if name != "/etc/containers/systemd/web/.a.container"+TempSuffix {
		t.Fatalf("tempName = %s", name)
	}
	if f := quadlet.Classify(filepath.Base(name)); f.Kind == quadlet.KindQuadlet || f.IsDropIn() {
		t.Fatalf("temp name %s classifies as quadlet", name)
	}
}

func TestKindOf(t *testing.T) {
	for err, want := range map[error]Kind{
		nil:              KindNone,
		&CommitError{}:   KindCommit,
		&HostError{}:     KindHost,
		context.Canceled: KindTransient,
	} {
		if got := KindOf(err); got != want {
			t.Errorf("KindOf(%v) = %s, want %s", err, got, want)
		}
	}
}

func opsOf(calls []systemd.Call) []string {
	ops := make([]string, 0, len(calls))
	for _, c := range calls {
		ops = append(ops, c.Op)
	}
	return ops
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p) //nolint:gosec // test file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// A unit stopped by an apply that then fails must be brought back when the head changes
// before the retry, e.g. when the operator reverts the commit that removed it.
func TestApplyStoppedUnitRestoredAfterHeadChange(t *testing.T) {
	h := newTestHost(t)
	base := tree("a.container", ctrA, "b.container", ctrB, "c.container", ctrC)
	h.mustApply(base)
	h.fake.UnitErrors["c.service"] = errors.New("stop failed")
	h.fake.Reset()

	// removes b and c: b stops, c doesn't, so the apply fails with b already down
	_, res := h.reconcile(tree("a.container", ctrA), nil)
	if KindOf(res.Err) != KindHost {
		t.Fatalf("errKind = %s (%v), want host", KindOf(res.Err), res.Err)
	}
	if h.fake.Active("b.service") || !h.fake.Active("c.service") {
		t.Fatalf("active = %v, want b stopped and c running", h.fake.ActiveUnits())
	}

	// the removal is reverted before the retry
	delete(h.fake.UnitErrors, "c.service")
	h.fake.Reset()
	_, res = h.reconcile(base, nil)
	if KindOf(res.Err) != KindNone {
		t.Fatalf("rerun: %v", res.Err)
	}
	h.assertConverged(base)
	if got := h.fake.ActiveUnits(); !slices.Equal(got, []string{"a.service", "b.service", "c.service"}) {
		t.Fatalf("active = %v after the revert, want every unit of the tree running", got)
	}
}

func TestApplyPolicies(t *testing.T) {
	h := newTestHost(t)
	first := tree("a.container", ctrA, "lemonade.container", ctrManual,
		"app.build", buildApp, "Containerfile", "FROM x")
	res := h.mustApply(first)
	if !slices.Equal(res.Started, []string{"a.service"}) {
		t.Fatalf("started = %v, want only the enabled unit", res.Started)
	}
	if !slices.Equal(h.fake.ActiveUnits(), []string{"a.service"}) {
		t.Fatalf("active = %v", h.fake.ActiveUnits())
	}

	// a changed manual unit that isn't running stays stopped; a changed build isn't run
	second := tree("a.container", ctrA, "lemonade.container", ctrManual+"Environment=X=1\n",
		"app.build", "[Build]\nPull=newer\n"+buildApp, "Containerfile", "FROM y")
	res = h.mustApply(second)
	if !slices.Equal(res.TryRestarted, []string{"lemonade.service"}) || len(res.Restarted) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if h.fake.Active("lemonade.service") || h.fake.Active("app-build.service") {
		t.Fatalf("active = %v", h.fake.ActiveUnits())
	}

	// started by hand, a manual unit is restarted on change and so runs the new config
	if _, err := h.fake.StartOrRestart(context.Background(), []string{"lemonade.service"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	third := tree("a.container", ctrA, "lemonade.container", ctrManual+"Environment=X=2\n",
		"app.build", "[Build]\nPull=newer\n"+buildApp, "Containerfile", "FROM y")
	h.mustApply(third)
	if !h.fake.Current("lemonade.service") {
		t.Fatal("running manual unit not restarted on its new config")
	}
	if !h.fake.Active("a.service") || h.fake.Active("app-build.service") {
		t.Fatalf("active = %v", h.fake.ActiveUnits())
	}
	h.assertConverged(third)
}
