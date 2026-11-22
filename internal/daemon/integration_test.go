package daemon

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/dintel/svcman/internal/config"
	"github.com/dintel/svcman/internal/gitsync"
	"github.com/dintel/svcman/internal/reconcile"
	"github.com/dintel/svcman/internal/state"
	"github.com/dintel/svcman/internal/systemd"
)

const (
	itURL      = "svcmanit://host/infra.git"
	itRepoPath = "system"
)

// itRepo is an in-memory source repository with a linear history on main.
type itRepo struct {
	t    *testing.T
	st   *memory.Storage
	head plumbing.Hash
}

func (r *itRepo) store(o plumbing.EncodedObject) plumbing.Hash {
	r.t.Helper()
	h, err := r.st.SetEncodedObject(o)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

// tree builds nested trees from slash-separated paths.
func (r *itRepo) tree(files map[string]string) plumbing.Hash {
	r.t.Helper()
	sub := map[string]map[string]string{}
	var entries []object.TreeEntry
	for p, data := range files {
		if before, after, ok := strings.Cut(p, "/"); ok {
			if sub[before] == nil {
				sub[before] = map[string]string{}
			}
			sub[before][after] = data
			continue
		}
		o := r.st.NewEncodedObject()
		o.SetType(plumbing.BlobObject)
		w, err := o.Writer()
		if err != nil {
			r.t.Fatal(err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			r.t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			r.t.Fatal(err)
		}
		entries = append(entries, object.TreeEntry{Name: p, Mode: filemode.Regular, Hash: r.store(o)})
	}
	for name, files := range sub {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: r.tree(files)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	o := r.st.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(o); err != nil {
		r.t.Fatal(err)
	}
	return r.store(o)
}

// commit records files as the next commit on main and returns its sha.
func (r *itRepo) commit(msg string, files map[string]string) string {
	r.t.Helper()
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: r.tree(files)}
	if !r.head.IsZero() {
		c.ParentHashes = []plumbing.Hash{r.head}
	}
	o := r.st.NewEncodedObject()
	if err := c.Encode(o); err != nil {
		r.t.Fatal(err)
	}
	r.head = r.store(o)
	ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), r.head)
	if err := r.st.SetReference(ref); err != nil {
		r.t.Fatal(err)
	}
	return r.head.String()
}

// itEnv runs the real worker (gitsync, plan, apply) against a temp target dir and the Fake.
type itEnv struct {
	t         *testing.T
	repo      *itRepo
	syncer    *gitsync.Syncer
	fake      *systemd.Fake
	notes     *recNotifier
	targetDir string
	stateDir  string
	w         *Worker
}

func newITEnv(t *testing.T) *itEnv {
	t.Helper()
	dir := t.TempDir()
	e := &itEnv{
		t:         t,
		repo:      &itRepo{t: t, st: memory.NewStorage()},
		fake:      systemd.NewFake(),
		notes:     &recNotifier{},
		targetDir: filepath.Join(dir, "target"),
		stateDir:  filepath.Join(dir, "state"),
	}
	if err := os.MkdirAll(e.stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	s, err := gitsync.New(gitsync.Options{
		Repo:      config.Repo{URL: itURL, Branch: "main"},
		StateDir:  e.stateDir,
		Transport: server.NewClient(server.MapLoader{itURL: e.repo.st}),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.syncer = s
	e.restart()
	return e
}

// restart replaces the worker, as a daemon restart would; state is reloaded from disk.
func (e *itEnv) restart() {
	e.t.Helper()
	w, err := New(Options{Syncer: e.syncer, Systemd: e.fake, Notifier: e.notes,
		TargetDir: e.targetDir, StateDir: e.stateDir, RepoPath: itRepoPath, Version: "v1"})
	if err != nil {
		e.t.Fatal(err)
	}
	e.w = w
}

// run performs one reconcile and returns the systemd calls it made, formatted as
// "op [units] [restarts]", and the persisted state.
func (e *itEnv) run() ([]string, *state.State) {
	e.t.Helper()
	e.fake.Reset()
	e.w.reconcile(context.Background())
	var calls []string
	for _, c := range e.fake.Calls() {
		calls = append(calls, fmt.Sprintf("%s %v %v", c.Op, c.Units, c.Restart))
	}
	st, err := state.Load(state.Path(e.stateDir))
	if err != nil {
		e.t.Fatal(err)
	}
	return calls, st
}

// runExpect runs once and checks the systemd calls and the resulting applied sha.
func (e *itEnv) runExpect(step string, wantCalls []string, wantApplied string) *state.State {
	e.t.Helper()
	calls, st := e.run()
	if !reflect.DeepEqual(calls, wantCalls) {
		e.t.Errorf("%s: calls = %q, want %q", step, calls, wantCalls)
	}
	if st.LastAppliedSHA != wantApplied {
		e.t.Errorf("%s: last applied = %s, want %s (last error %q)", step, short(st.LastAppliedSHA),
			short(wantApplied), st.LastError)
	}
	return st
}

// targetFiles returns the contents of every regular file in the target dir.
func (e *itEnv) targetFiles() map[string]string {
	e.t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(e.targetDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // test path
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(e.targetDir, p)
		if err != nil {
			return err
		}
		res[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// assertTarget checks that the target dir holds exactly the managed part of files.
func (e *itEnv) assertTarget(step string, files map[string]string) {
	e.t.Helper()
	want := map[string]string{}
	for p, data := range files {
		if rel, ok := strings.CutPrefix(p, itRepoPath+"/"); ok {
			want[rel] = data
		}
	}
	if got := e.targetFiles(); !reflect.DeepEqual(got, want) {
		e.t.Errorf("%s: target = %v, want %v", step, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}

func (e *itEnv) writeTarget(rel, data string) {
	e.t.Helper()
	p := filepath.Join(e.targetDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func ctr(image string, extra ...string) string {
	return "[Container]\nImage=" + image + "\n" + strings.Join(extra, "") + wantedBy
}

// with returns a copy of base with kv pairs set; an empty value removes the path.
func with(base map[string]string, kv ...string) map[string]string {
	m := maps.Clone(base)
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == "" {
			delete(m, kv[i])
			continue
		}
		m[kv[i]] = kv[i+1]
	}
	return m
}

// TestIntegrationScriptedHistory drives the worker through a scripted commit history served
// by an in-process git server, against a temp target dir and the fake systemd.
func TestIntegrationScriptedHistory(t *testing.T) {
	e := newITEnv(t)

	// commit A: first apply starts every unit; README outside repo.path isn't mirrored
	filesA := map[string]string{
		"README.md":                    "infra\n",
		"system/web/web.container":     ctr("web:1"),
		"system/db/db.container":       ctr("db:1"),
		"system/db/db.volume":          "[Volume]\n" + wantedBy,
		"system/cache/cache.container": ctr("cache:1"),
	}
	shaA := e.repo.commit("A", filesA)
	e.runExpect("A", []string{
		"reload [] []",
		"start-or-restart [cache.service db-volume.service db.service web.service] []",
	}, shaA)
	e.assertTarget("A", filesA)

	// commit B: modify web, remove cache, add api, rename db via ServiceName=
	filesB := with(filesA,
		"system/web/web.container", ctr("web:2"),
		"system/cache/cache.container", "",
		"system/api/api.container", ctr("api:1"),
		"system/db/db.container", ctr("db:1", "ServiceName=database\n"),
	)
	shaB := e.repo.commit("B", filesB)
	e.runExpect("B", []string{
		"stop [cache.service db.service] []",
		"reload [] []",
		"start-or-restart [api.service database.service] [web.service]",
	}, shaB)
	e.assertTarget("B", filesB)
	if _, err := os.Stat(filepath.Join(e.targetDir, "cache")); !os.IsNotExist(err) {
		t.Errorf("B: empty cache dir left behind: %v", err)
	}

	// a README-only commit outside repo.path is a no-op: no reload, no restarts
	filesB2 := with(filesB, "README.md", "infra v2\n")
	shaB2 := e.repo.commit("B2", filesB2)
	e.runExpect("B2", nil, shaB2)

	// commit C is invalid (templates are outside the subset): rejected, nothing touched
	filesC := with(filesB2, "system/tpl/worker@.container", ctr("worker:1"))
	shaC := e.repo.commit("C", filesC)
	st := e.runExpect("C rejected", nil, shaB2)
	if st.RejectedSHA != shaC || st.RejectedByVersion != "v1" || !strings.Contains(st.RejectedReason, "templates") {
		t.Errorf("C: state = %+v", st)
	}
	e.assertTarget("C rejected", filesB2)

	// drift is still corrected against B2 while C stays rejected and isn't re-planned
	e.writeTarget("web/web.container", ctr("web:hacked"))
	st = e.runExpect("C drift", []string{"reload [] []", "start-or-restart [] [web.service]"}, shaB2)
	if st.RejectedSHA != shaC || len(st.PendingRestarts) != 0 {
		t.Errorf("C drift: state = %+v", st)
	}
	e.assertTarget("C drift", filesB2)
	st = e.runExpect("C again", nil, shaB2)
	if st.RejectedSHA != shaC {
		t.Errorf("C again: rejected = %s", short(st.RejectedSHA))
	}
	if last := e.notes.last(); !strings.Contains(last, "rejected "+short(shaC)) {
		t.Errorf("C again: status = %q", last)
	}

	// commit D fixes C and bumps api: applies and clears the rejection
	filesD := with(filesB2, "system/api/api.container", ctr("api:2"))
	shaD := e.repo.commit("D", filesD)
	st = e.runExpect("D", []string{"reload [] []", "start-or-restart [] [api.service]"}, shaD)
	if st.RejectedSHA != "" || st.LastError != "" {
		t.Errorf("D: state = %+v", st)
	}
	e.assertTarget("D", filesD)

	// commit E adds mon, but an unowned file with different content sits at its path:
	// a host error retried every run until the file is removed
	filesE := with(filesD, "system/mon/mon.container", ctr("mon:1"))
	shaE := e.repo.commit("E", filesE)
	e.writeTarget("mon/mon.container", ctr("mon:local"))
	for i := range 3 {
		st = e.runExpect(fmt.Sprintf("E collision %d", i), nil, shaD)
		if !strings.Contains(st.LastError, "host conflict: mon/mon.container: exists on the host") ||
			st.RejectedSHA != "" {
			t.Errorf("E collision %d: state = %+v", i, st)
		}
		if got := e.targetFiles()["mon/mon.container"]; got != ctr("mon:local") {
			t.Errorf("E collision %d: unowned file changed to %q", i, got)
		}
	}
	if err := os.Remove(filepath.Join(e.targetDir, "mon", "mon.container")); err != nil {
		t.Fatal(err)
	}
	e.runExpect("E", []string{"reload [] []", "start-or-restart [mon.service] []"}, shaE)
	e.assertTarget("E", filesE)

	// losing state.json: without a baseline every managed unit is restarted, none started
	if err := os.Remove(state.Path(e.stateDir)); err != nil {
		t.Fatal(err)
	}
	e.restart()
	calls, st := e.run()
	if st.LastAppliedSHA != shaE {
		t.Errorf("lost state: last applied = %s (%s)", short(st.LastAppliedSHA), st.LastError)
	}
	wantRestart := "start-or-restart [] [api.service database.service db-volume.service mon.service web.service]"
	if len(calls) == 0 || calls[len(calls)-1] != wantRestart {
		t.Errorf("lost state: calls = %q, want last %q", calls, wantRestart)
	}
	e.runExpect("after lost state", nil, shaE)

	// commit F removes every quadlet: the mass-deletion guard rejects it
	filesF := map[string]string{"README.md": "infra v2\n", "system/NOTES.txt": "empty for now\n"}
	shaF := e.repo.commit("F", filesF)
	st = e.runExpect("F", nil, shaE)
	if st.RejectedSHA != shaF {
		t.Errorf("F: rejected = %s, reason %q", short(st.RejectedSHA), st.RejectedReason)
	}
	e.assertTarget("F", filesE)

	// commit G adds the marker: everything is stopped and removed
	filesG := with(filesF, "system/"+".svcman-allow-empty", "\n")
	shaG := e.repo.commit("G", filesG)
	st = e.runExpect("G", []string{
		"stop [api.service database.service db-volume.service mon.service web.service] []",
		"reload [] []",
	}, shaG)
	if st.RejectedSHA != "" {
		t.Errorf("G: state = %+v", st)
	}
	e.assertTarget("G", filesG)
	m, err := reconcile.LoadManifest(reconcile.ManifestPath(e.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if units := m.Units(); len(units) != 0 {
		t.Errorf("G: manifest units = %v", units)
	}
}
