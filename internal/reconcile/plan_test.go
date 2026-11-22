package reconcile

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/dintel/svcman/internal/quadlet"
)

// wantedBy makes a test unit PolicyAuto (started when deployed, restarted when changed).
const wantedBy = "[Install]\nWantedBy=multi-user.target\n"

const (
	ctrManual = "[Container]\nImage=lemonade:1\n" // no [Install]: PolicyManual
	buildApp  = "[Build]\nImageTag=localhost/app\nFile=Containerfile\n" + wantedBy
)

const (
	ctrA  = "[Container]\nImage=a:1\n" + wantedBy
	ctrA2 = "[Container]\nImage=a:2\n" + wantedBy
	ctrB  = "[Container]\nImage=b:1\n" + wantedBy
	vol   = "[Volume]\n" + wantedBy
)

func tree(kv ...string) quadlet.Tree {
	t := quadlet.Tree{}
	for i := 0; i < len(kv); i += 2 {
		t[kv[i]] = []byte(kv[i+1])
	}
	return t
}

// manifestOf builds the manifest svcman would have after applying t.
func manifestOf(t quadlet.Tree) *Manifest {
	m := NewManifest()
	units := quadlet.Validate(t).Units
	for p, data := range t {
		e := FileEntry{SHA256: Hash(data)}
		if u, ok := units[p]; ok {
			e.Units = []string{u}
		}
		m.Files[p] = e
	}
	return m
}

// hostOf builds a HostView the way CollectHostView would from the disk contents.
func hostOf(disk quadlet.Tree, m *Manifest, newTree quadlet.Tree) HostView {
	hv := HostView{Hashes: map[string]string{}, Unowned: quadlet.Tree{}}
	for p, data := range disk {
		_, owned := m.Files[p]
		_, desired := newTree[p]
		if owned || desired {
			hv.Hashes[p] = Hash(data)
			continue
		}
		f := quadlet.Classify(p)
		if f.Kind == quadlet.KindQuadlet || f.IsDropIn() {
			hv.Unowned[p] = data
		}
	}
	return hv
}

type want struct {
	writes, deletes, adopt, stops, starts, restarts, tryRestarts []string
	pendingStops                                                 []string // stops when nil
	reload                                                       bool
	warnings                                                     []string // substrings, one per warning
}

func TestMakePlan(t *testing.T) {
	base := tree("web/a.container", ctrA, "db/b.container", ctrB, "db/data.volume", vol)
	refBase := merge(base, tree("web/a.container", ctrA+"[Container]\nVolume=./conf:/etc/nginx:ro\n"))

	tests := []struct {
		name     string
		old      quadlet.Tree
		new      quadlet.Tree
		manifest *Manifest
		disk     quadlet.Tree
		state    PlanState
		want     want
	}{
		{
			name: "first run", old: nil, new: base, manifest: NewManifest(), disk: nil,
			want: want{writes: []string{"db/b.container", "db/data.volume", "web/a.container"},
				starts: []string{"a.service", "b.service", "data-volume.service"}, reload: true},
		},
		{
			name: "add", old: tree("a.container", ctrA), new: tree("a.container", ctrA, "b.container", ctrB),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{"b.container"}, starts: []string{"b.service"}, reload: true},
		},
		{
			name: "modify", old: tree("a.container", ctrA), new: tree("a.container", ctrA2),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{"a.container"}, restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "remove", old: tree("a.container", ctrA, "b.container", ctrB), new: tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			want:     want{deletes: []string{"b.container"}, stops: []string{"b.service"}, reload: true},
		},
		{
			name: "rename via ServiceName", old: tree("a.container", ctrA),
			new:      tree("a.container", "[Container]\nImage=a:1\nServiceName=web\n"+wantedBy),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{"a.container"}, stops: []string{"a.service"},
				starts: []string{"web.service"}, reload: true},
		},
		{
			name: "drift", old: tree("a.container", ctrA), new: tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA2),
			want: want{writes: []string{"a.container"}, restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "owned file missing on disk", old: tree("a.container", ctrA, "a.container.d/x.conf", "[Service]\n"),
			new:      tree("a.container", ctrA, "a.container.d/x.conf", "[Service]\n"),
			manifest: manifestOf(tree("a.container", ctrA, "a.container.d/x.conf", "[Service]\n")),
			disk:     tree("a.container", ctrA),
			want:     want{writes: []string{"a.container.d/x.conf"}, restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "owned but missing file removed", old: tree("a.container", ctrA, "b.container", ctrB),
			new:      tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)), disk: tree("a.container", ctrA),
			want: want{deletes: []string{"b.container"}, stops: []string{"b.service"}, reload: true},
		},
		{
			name: "adoption of identical file", old: nil, new: tree("a.container", ctrA, "b.container", ctrB),
			manifest: NewManifest(), disk: tree("a.container", ctrA),
			want: want{writes: []string{"b.container"}, adopt: []string{"a.container"},
				starts: []string{"a.service", "b.service"}, reload: true},
		},
		{
			name: "unowned drop-in warning", old: tree("a.container", ctrA), new: tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA)),
			disk:     tree("a.container", ctrA, "container.d/10.conf", "[Container]\nEnvironment=X=1\n"),
			want:     want{warnings: []string{"unmanaged drop-in applies to a.service"}},
		},
		{
			name: "unowned drop-in for another unit is ignored", old: tree("a.container", ctrA),
			new: tree("a.container", ctrA), manifest: manifestOf(tree("a.container", ctrA)),
			disk: tree("a.container", ctrA, "other.container.d/10.conf", "[Container]\nServiceName=x\n"),
			want: want{},
		},
		{
			name: "marker allows removing everything", old: tree("a.container", ctrA),
			new:      tree(".svcman-allow-empty", ""),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{".svcman-allow-empty"}, deletes: []string{"a.container"},
				stops: []string{"a.service"}, reload: true},
		},
		{
			name: "type-wide drop-in change", old: base,
			new:      merge(base, tree("container.d/10.conf", "[Container]\nEnvironment=X=1\n")),
			manifest: manifestOf(base), disk: base,
			want: want{writes: []string{"container.d/10.conf"}, restarts: []string{"a.service", "b.service"},
				reload: true},
		},
		{
			name: "prefix drop-in change",
			old:  tree("web.container", ctrA, "web-a.container", ctrA, "web-b.container", ctrB),
			new: tree("web.container", ctrA, "web-a.container", ctrA, "web-b.container", ctrB,
				"web-.container.d/x.conf", "[Service]\n"),
			manifest: manifestOf(tree("web.container", ctrA, "web-a.container", ctrA, "web-b.container", ctrB)),
			disk:     tree("web.container", ctrA, "web-a.container", ctrA, "web-b.container", ctrB),
			want: want{writes: []string{"web-.container.d/x.conf"},
				restarts: []string{"web-a.service", "web-b.service"}, reload: true},
		},
		{
			name: "support file change restarts the unit referring to it", old: merge(refBase, tree("web/conf/nginx.conf", "v1")),
			new:      merge(refBase, tree("web/conf/nginx.conf", "v2")),
			manifest: manifestOf(merge(refBase, tree("web/conf/nginx.conf", "v1"))),
			disk:     merge(refBase, tree("web/conf/nginx.conf", "v1")),
			want:     want{writes: []string{"web/conf/nginx.conf"}, restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "unreferenced support file change restarts nothing", old: merge(base, tree("web/notes.txt", "v1")),
			new:      merge(base, tree("web/notes.txt", "v2")),
			manifest: manifestOf(merge(base, tree("web/notes.txt", "v1"))),
			disk:     merge(base, tree("web/notes.txt", "v1")),
			want: want{writes: []string{"web/notes.txt"}, reload: true,
				warnings: []string{"no quadlet file refers to this file"}},
		},
		{
			name: "manual unit is deployed but not started", old: base,
			new: merge(base, tree("lemonade.container", ctrManual)), manifest: manifestOf(base), disk: base,
			want: want{writes: []string{"lemonade.container"}, reload: true},
		},
		{
			name:     "changed manual unit is restarted only if running",
			old:      merge(base, tree("lemonade.container", ctrManual)),
			new:      merge(base, tree("lemonade.container", ctrManual+"Environment=X=1\n")),
			manifest: manifestOf(merge(base, tree("lemonade.container", ctrManual))),
			disk:     merge(base, tree("lemonade.container", ctrManual)),
			want:     want{writes: []string{"lemonade.container"}, tryRestarts: []string{"lemonade.service"}, reload: true},
		},
		{
			name: "build is never started", old: base,
			new: merge(base, tree("app.build", buildApp, "Containerfile", "FROM x")), manifest: manifestOf(base), disk: base,
			want: want{writes: []string{"Containerfile", "app.build"}, reload: true},
		},
		{
			name:     "changed build and its Containerfile restart nothing",
			old:      merge(base, tree("app.build", buildApp, "Containerfile", "FROM x")),
			new:      merge(base, tree("app.build", "[Build]\nPull=newer\n"+buildApp, "Containerfile", "FROM y")),
			manifest: manifestOf(merge(base, tree("app.build", buildApp, "Containerfile", "FROM x"))),
			disk:     merge(base, tree("app.build", buildApp, "Containerfile", "FROM x")),
			want:     want{writes: []string{"Containerfile", "app.build"}, reload: true},
		},
		{
			name: "removed manual unit is stopped", old: merge(base, tree("lemonade.container", ctrManual)),
			new: base, manifest: manifestOf(merge(base, tree("lemonade.container", ctrManual))),
			disk: merge(base, tree("lemonade.container", ctrManual)),
			want: want{deletes: []string{"lemonade.container"}, stops: []string{"lemonade.service"}, reload: true},
		},
		{
			name: "failed manual unit is retried as a try-restart", old: merge(base, tree("lemonade.container", ctrManual)),
			new: merge(base, tree("lemonade.container", ctrManual)), manifest: manifestOf(merge(base, tree("lemonade.container", ctrManual))),
			disk:  merge(base, tree("lemonade.container", ctrManual)),
			state: PlanState{FailedUnits: []string{"lemonade.service"}},
			want:  want{tryRestarts: []string{"lemonade.service"}, reload: true},
		},
		{
			name: "removing [Install] keeps the unit as is, restarting it if running",
			old:  tree("a.container", ctrA), new: tree("a.container", ctrManual),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{"a.container"}, tryRestarts: []string{"a.service"}, reload: true},
		},
		{
			name: "adding [Install] starts the unit",
			old:  tree("a.container", ctrManual), new: tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrManual)), disk: tree("a.container", ctrManual),
			want: want{writes: []string{"a.container"}, restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "unknown old tree with non-empty manifest", old: nil,
			new:      tree("a.container", ctrA, "b.container", ctrB),
			manifest: manifestOf(tree("a.container", ctrA)), disk: tree("a.container", ctrA),
			want: want{writes: []string{"b.container"}, starts: []string{"b.service"},
				restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "unknown old tree drops units no longer wanted", old: nil,
			new:      tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			want: want{deletes: []string{"b.container"}, stops: []string{"b.service"},
				restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "failed units are retried", old: tree("a.container", ctrA, "b.container", ctrB),
			new:      tree("a.container", ctrA2, "b.container", ctrB),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			state:    PlanState{FailedUnits: []string{"a.service", "b.service", "gone.service"}},
			// a failed unit may still run its old config, so it's restarted, not started
			want: want{writes: []string{"a.container"}, restarts: []string{"a.service", "b.service"}, reload: true},
		},
		{
			name: "failed unit retry reloads", old: tree("a.container", ctrA),
			new: tree("a.container", ctrA), manifest: manifestOf(tree("a.container", ctrA)),
			disk:  tree("a.container", ctrA),
			state: PlanState{FailedUnits: []string{"a.service"}},
			// the unit may have failed because it wasn't generated yet
			want: want{restarts: []string{"a.service"}, reload: true},
		},
		{
			name: "adopt-only plan reloads", old: nil, new: tree("a.container", ctrA),
			manifest: NewManifest(), disk: tree("a.container", ctrA),
			want: want{adopt: []string{"a.container"}, starts: []string{"a.service"}, reload: true},
		},
		{
			name: "pending stops still wanted are restarted", old: tree("a.container", ctrA, "b.container", ctrB),
			new:      tree("a.container", ctrA, "b.container", ctrB),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			state:    PlanState{PendingStops: []string{"b.service", "gone.service"}},
			want:     want{restarts: []string{"b.service"}, pendingStops: []string{"b.service", "gone.service"}},
		},
		{
			name: "unit new since old but already deployed is restarted", old: tree("a.container", ctrA),
			new: tree("a.container", ctrA, "b.container", "[Container]\nImage=b:2\n"+wantedBy),
			// an interrupted apply of an intermediate commit wrote and possibly started b
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			want:     want{writes: []string{"b.container"}, restarts: []string{"b.service"}, reload: true},
		},
		{
			name: "pending restarts are carried", old: tree("a.container", ctrA, "b.container", ctrB),
			new:      tree("a.container", ctrA, "b.container", ctrB),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			state:    PlanState{PendingRestarts: []string{"b.service", "gone.service"}},
			want:     want{restarts: []string{"b.service"}, reload: true},
		},
		{
			name: "pending restart of a stopped unit is dropped", old: tree("a.container", ctrA, "b.container", ctrB),
			new:      tree("a.container", ctrA),
			manifest: manifestOf(tree("a.container", ctrA, "b.container", ctrB)),
			disk:     tree("a.container", ctrA, "b.container", ctrB),
			state:    PlanState{PendingRestarts: []string{"b.service"}},
			want:     want{deletes: []string{"b.container"}, stops: []string{"b.service"}, reload: true},
		},
		{
			name: "no reload for out-of-path changes", old: base, new: base,
			manifest: manifestOf(base), disk: base,
			want: want{},
		},
		{
			name: "support file at root without quadlets warns", old: tree("a/a.container", ctrA),
			new:      tree("a/a.container", ctrA, "README.md", "hi"),
			manifest: manifestOf(tree("a/a.container", ctrA)), disk: tree("a/a.container", ctrA),
			want: want{writes: []string{"README.md"}, reload: true,
				warnings: []string{"no quadlet file refers to this file"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			host := hostOf(tc.disk, tc.manifest, tc.new)
			p, err := MakePlan(tc.old, tc.new, tc.manifest, host, tc.state)
			if err != nil {
				t.Fatalf("MakePlan: %v", err)
			}
			eq(t, "writes", p.Writes, tc.want.writes)
			eq(t, "deletes", p.Deletes, tc.want.deletes)
			eq(t, "adopt", p.Adopt, tc.want.adopt)
			eq(t, "stops", p.Stops, tc.want.stops)
			eq(t, "starts", p.Starts, tc.want.starts)
			eq(t, "restarts", p.Restarts, tc.want.restarts)
			eq(t, "try-restarts", p.TryRestarts, tc.want.tryRestarts)
			wantPS := tc.want.pendingStops
			if wantPS == nil {
				wantPS = tc.want.stops
			}
			eq(t, "pending stops", p.PendingStops, wantPS)
			if p.Reload != tc.want.reload {
				t.Errorf("reload = %v, want %v", p.Reload, tc.want.reload)
			}
			if len(p.Warnings) != len(tc.want.warnings) {
				t.Fatalf("warnings = %v, want %v", p.Warnings, tc.want.warnings)
			}
			for i, w := range tc.want.warnings {
				if !strings.Contains(p.Warnings[i].Msg, w) {
					t.Errorf("warning %d = %q, want it to contain %q", i, p.Warnings[i].Msg, w)
				}
			}
			// the resulting manifest always describes the new tree exactly
			wantM := manifestOf(tc.new)
			if len(p.Manifest.Files) != len(wantM.Files) {
				t.Fatalf("manifest has %d files, want %d", len(p.Manifest.Files), len(wantM.Files))
			}
			for path, e := range wantM.Files {
				got := p.Manifest.Files[path]
				if got.SHA256 != e.SHA256 || strings.Join(got.Units, ",") != strings.Join(e.Units, ",") {
					t.Errorf("manifest[%s] = %+v, want %+v", path, got, e)
				}
			}
			if p.Empty() != (tc.want.isEmpty()) {
				t.Errorf("Empty() = %v", p.Empty())
			}
		})
	}
}

func (w want) isEmpty() bool {
	return len(w.writes)+len(w.deletes)+len(w.adopt)+len(w.stops)+len(w.starts)+len(w.restarts)+len(w.tryRestarts) == 0 && !w.reload
}

func TestMakePlanCommitErrors(t *testing.T) {
	m := manifestOf(tree("a.container", ctrA))
	tests := []struct {
		name string
		new  quadlet.Tree
		msg  string
	}{
		{"validation failure", tree("a.container", "[Service]\n"), "a.container: missing [Container] section"},
		{"template", tree("a@.container", ctrA), "templates"},
		{"mass deletion", tree(), "tree has no units"},
		{"mass deletion with README remaining", tree("README.md", "x"), "tree has no units"},
		{"mass deletion with only support files", tree("app/config.yaml", "x"), ".svcman-allow-empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MakePlan(tree("a.container", ctrA), tc.new, m, hostOf(tree("a.container", ctrA), m, tc.new),
				PlanState{})
			if _, ok := errors.AsType[*CommitError](err); !ok {
				t.Fatalf("err = %v, want *CommitError", err)
			}
			if !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("err = %q, want it to contain %q", err, tc.msg)
			}
		})
	}

	t.Run("empty tree on an empty host is fine", func(t *testing.T) {
		p, err := MakePlan(nil, tree("README.md", "x"), NewManifest(), HostView{}, PlanState{})
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "writes", p.Writes, []string{"README.md"})
	})
}

func TestMakePlanHostErrors(t *testing.T) {
	m := manifestOf(tree("web/a.container", ctrA))
	newTree := tree("web/a.container", ctrA, "web/b.container", ctrB)
	tests := []struct {
		name string
		disk quadlet.Tree
		msg  string
	}{
		{"new path with different content", tree("web/b.container", ctrA),
			"web/b.container: exists on the host with different content"},
		{"unowned file with same base filename", tree("old/a.container", ctrA),
			"old/a.container: unmanaged file has the same base filename as web/a.container"},
		{"unowned file with same unit name", tree("x.container", "[Container]\nServiceName=b\n"),
			"x.container: unmanaged file generates b.service, also generated by web/b.container"},
		{"unowned unit drop-in sets ServiceName", tree("a.container.d/50.conf", "[Container]\nServiceName=z\n"),
			"a.container.d/50.conf: unmanaged drop-in sets ServiceName= for a.service"},
		{"unowned type-wide drop-in sets ServiceName", tree("container.d/50.conf", "[Container]\nServiceName=z\n"),
			"unmanaged drop-in sets ServiceName= for a.service, b.service"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disk := merge(tree("web/a.container", ctrA), tc.disk)
			_, err := MakePlan(tree("web/a.container", ctrA), newTree, m, hostOf(disk, m, newTree), PlanState{})
			if _, ok := errors.AsType[*HostError](err); !ok {
				t.Fatalf("err = %v, want *HostError", err)
			}
			if !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("err = %q, want it to contain %q", err, tc.msg)
			}
		})
	}

	t.Run("all host issues are reported", func(t *testing.T) {
		disk := merge(tree("web/a.container", ctrA), tree("web/b.container", ctrA, "old/a.container", ctrA))
		_, err := MakePlan(nil, newTree, m, hostOf(disk, m, newTree), PlanState{})
		if he, ok := errors.AsType[*HostError](err); !ok || len(he.Issues) != 2 {
			t.Fatalf("err = %v, want a HostError with 2 issues", err)
		}
	})
}

func merge(ts ...quadlet.Tree) quadlet.Tree {
	res := quadlet.Tree{}
	for _, t := range ts {
		maps.Copy(res, t)
	}
	return res
}

func eq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestMakePlanUnownedDropInMasks(t *testing.T) {
	newTree := tree("web/a.container", ctrA, "web/a.container.d/10.conf", "[Container]\nEnvironment=A=1\n")
	m := manifestOf(newTree)
	// same drop-in dir and conf name elsewhere in target_dir: quadlet uses only one of them
	disk := merge(newTree, tree("other/a.container.d/10.conf", "[Container]\nEnvironment=A=2\n"))
	_, err := MakePlan(newTree, newTree, m, hostOf(disk, m, newTree), PlanState{})
	if _, ok := errors.AsType[*HostError](err); !ok || !strings.Contains(err.Error(),
		"other/a.container.d/10.conf: unmanaged drop-in has the same name as web/a.container.d/10.conf") {
		t.Fatalf("err = %v, want a host error about the masking drop-in", err)
	}
}
