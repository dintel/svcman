package quadlet

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const ctr = "[Container]\nImage=nginx\n"

func TestClassify(t *testing.T) {
	tests := []struct {
		path string
		want File
	}{
		{"web/nginx.container", File{Kind: KindQuadlet, Type: "container", Name: "nginx"}},
		{"data.volume", File{Kind: KindQuadlet, Type: "volume", Name: "data"}},
		{"a.artifact", File{Kind: KindQuadlet, Type: "artifact", Name: "a"}},
		{"web/nginx.container.d/10.conf", File{Kind: KindUnitDropIn, Type: "container", Name: "nginx", DropInDir: "nginx.container.d"}},
		{"foo-.container.d/10.conf", File{Kind: KindPrefixDropIn, Type: "container", Name: "foo-", DropInDir: "foo-.container.d"}},
		{"container.d/10-common.conf", File{Kind: KindTypeDropIn, Type: "container", DropInDir: "container.d"}},
		{"sub/network.d/x.conf", File{Kind: KindTypeDropIn, Type: "network", DropInDir: "network.d"}},
		{".svcman-allow-empty", File{Kind: KindMarker}},
		{"sub/.svcman-allow-empty", File{Kind: KindSupport}},
		{"web/conf/nginx.conf", File{Kind: KindSupport}},
		{"nginx.container.d/readme.txt", File{Kind: KindSupport}},
		{"nginx.container.d/sub/x.conf", File{Kind: KindSupport}},
		{"foo.service.d/x.conf", File{Kind: KindSupport}},
		{"x.conf", File{Kind: KindSupport}},
		{"app.yaml", File{Kind: KindSupport}},
		{"Containerfile", File{Kind: KindSupport}},
		{".container", File{Kind: KindSupport}},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			tt.want.Path = tt.path
			if got := Classify(tt.path); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDefaultUnitNames(t *testing.T) {
	tree := Tree{
		"a/foo.container": []byte(ctr),
		"b/kb.kube":       []byte("[Kube]\nYaml=k.yaml\n"),
		"v.volume":        []byte("[Volume]\n"),
		"n.network":       []byte("[Network]\n"),
		"p.pod":           []byte("[Pod]\n"),
		"b.build":         []byte("[Build]\nImageTag=x\n"),
		"i.image":         []byte("[Image]\nImage=x\n"),
		"ar.artifact":     []byte("[Artifact]\nArtifact=x\n"),
		"README.md":       []byte("hi"),
	}
	want := map[string]string{
		"a/foo.container": "foo.service",
		"b/kb.kube":       "kb.service",
		"v.volume":        "v-volume.service",
		"n.network":       "n-network.service",
		"p.pod":           "p-pod.service",
		"b.build":         "b-build.service",
		"i.image":         "i-image.service",
		"ar.artifact":     "ar-artifact.service",
	}
	r := Validate(tree)
	if len(r.Errors) != 0 {
		t.Fatalf("errors: %v", r.Errors)
	}
	if !reflect.DeepEqual(r.Units, want) {
		t.Errorf("units:\n got %v\nwant %v", r.Units, want)
	}
	if got := len(r.UnitList()); got != len(want) {
		t.Errorf("UnitList = %d", got)
	}
}

func TestServiceNameFromBaseFile(t *testing.T) {
	tree := Tree{
		"web.container":   []byte("[Container]\nImage=x\nServiceName=frontend\n"),
		"data.volume":     []byte("[Volume]\nServiceName=store\n"),
		"other.container": []byte("[Container]\nImage=x\n[Service]\nServiceName=ignored\n"),
		"last.container":  []byte("[Container]\nImage=x\nServiceName=first\nServiceName=second\n"),
		"sfx.container":   []byte("[Container]\nImage=x\nServiceName=a:b_c-d.service\n"),
	}
	// verified against quadlet 5.8.6 -dryrun; see also TestUnitNamesMatchQuadlet
	want := map[string]string{
		"web.container":   "frontend.service",
		"data.volume":     "store.service",
		"other.container": "other.service",
		"last.container":  "second.service",
		"sfx.container":   "a:b_c-d.service.service",
	}
	r := Validate(tree)
	if len(r.Errors) != 0 {
		t.Fatalf("errors: %v", r.Errors)
	}
	if !reflect.DeepEqual(r.Units, want) {
		t.Errorf("got %v, want %v", r.Units, want)
	}
}

func TestServiceNameRejected(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		{"empty", "ServiceName=\n", "a.container:3: ServiceName= must not be empty"},
		{"quoted", "ServiceName=\"foo\"\n", "a.container:3: ServiceName=\"\\\"foo\\\"\" must contain only"},
		{"space", "ServiceName=a b\n", "a.container:3: ServiceName=\"a b\" must contain only"},
		{"slash", "ServiceName=x/y\n", "a.container:3: ServiceName=\"x/y\" must contain only"},
		{"escape", "ServiceName=a\\x2db\n", "a.container:3: ServiceName=\"a\\\\x2db\" must contain only"},
		{"template", "ServiceName=tmpl@inst\n", "a.container:3: templates (@) are not supported in ServiceName="},
		{"continued", "ServiceName=cont\\\n  inued\n", "a.container:3: ServiceName= must not span continuation lines"},
		{"continued empty", "ServiceName=\\\nfoo\n", "a.container:3: ServiceName= must not span continuation lines"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Validate(Tree{"a.container": []byte("[Container]\nImage=x\n" + tt.body)})
			if len(r.Errors) != 1 || !strings.HasPrefix(r.Errors[0].String(), tt.want) {
				t.Fatalf("errors = %v, want one starting with %q", r.Errors, tt.want)
			}
		})
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name string
		tree Tree
		want []string // expected Issue strings, in order
	}{
		{
			name: "parse error",
			tree: Tree{"a/web.container": []byte("[Container]\nImage=x\nbroken\n")},
			want: []string{`a/web.container:3: expected Key=Value, got "broken"`},
		},
		{
			name: "drop-in parse error",
			tree: Tree{"web.container": []byte(ctr), "web.container.d/x.conf": []byte("nope\n")},
			want: []string{`web.container.d/x.conf:1: expected Key=Value, got "nope"`},
		},
		{
			name: "missing type section",
			tree: Tree{"db.volume": []byte("[Unit]\nDescription=x\n")},
			want: []string{"db.volume: missing [Volume] section"},
		},
		{
			name: "missing artifact section",
			tree: Tree{"a.artifact": []byte("[Container]\n")},
			want: []string{"a.artifact: missing [Artifact] section"},
		},
		{
			name: "ServiceName in drop-in",
			tree: Tree{
				"web.container":           []byte(ctr),
				"web.container.d/10.conf": []byte("[Container]\nEnv=A=1\nServiceName=x\n"),
				"container.d/20.conf":     []byte("[Service]\nServiceName=y\n"),
			},
			want: []string{
				"container.d/20.conf:2: ServiceName= is not allowed in drop-ins",
				"web.container.d/10.conf:3: ServiceName= is not allowed in drop-ins",
			},
		},
		{
			name: "duplicate base filename",
			tree: Tree{"a/web.container": []byte(ctr), "b/web.container": []byte(ctr)},
			want: []string{
				`b/web.container: duplicate base filename "web.container", also at a/web.container (quadlet would drop one)`,
				"b/web.container: unit name web.service is also generated by a/web.container",
			},
		},
		{
			name: "duplicate drop-in",
			tree: Tree{
				"a/container.d/10.conf": []byte("[Container]\n"),
				"b/container.d/10.conf": []byte("[Container]\n"),
				"b/container.d/20.conf": []byte("[Container]\n"),
			},
			want: []string{"b/container.d/10.conf: duplicate drop-in container.d/10.conf, also at a/container.d/10.conf (quadlet would mask one)"},
		},
		{
			name: "template quadlet",
			tree: Tree{"web@.container": []byte(ctr)},
			want: []string{"web@.container: templates (@) are not supported"},
		},
		{
			name: "template drop-in dir",
			tree: Tree{"web@.container": []byte(ctr), "web@.container.d/x.conf": []byte("[Container]\n")},
			want: []string{
				"web@.container: templates (@) are not supported",
				`web@.container.d/x.conf: templates (@) are not supported in drop-in directory "web@.container.d"`,
			},
		},
		{
			name: "orphan per-unit drop-in",
			tree: Tree{"web.container": []byte(ctr), "api.container.d/x.conf": []byte("[Container]\n")},
			want: []string{"api.container.d/x.conf: drop-in has no matching api.container"},
		},
		{
			name: "per-unit drop-in of wrong type",
			tree: Tree{"web.container": []byte(ctr), "web.volume.d/x.conf": []byte("[Volume]\n")},
			want: []string{"web.volume.d/x.conf: drop-in has no matching web.volume"},
		},
		{
			name: "unit name collision across types",
			tree: Tree{"web.container": []byte(ctr), "web.kube": []byte("[Kube]\nYaml=y\n")},
			want: []string{"web.kube: unit name web.service is also generated by web.container"},
		},
		{
			name: "unit name collision via ServiceName",
			tree: Tree{"a.container": []byte(ctr), "b.container": []byte("[Container]\nServiceName=a\n")},
			want: []string{"b.container: unit name a.service is also generated by a.container"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Validate(tt.tree)
			var got []string
			for _, e := range r.Errors {
				got = append(got, e.String())
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("errors:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	tree := Tree{
		"a.container":          []byte("bad\n"),
		"b@.container":         []byte(ctr),
		"c.volume":             []byte("[Unit]\n"),
		"x.container.d/1.conf": []byte("[Container]\n"),
	}
	if got := len(Validate(tree).Errors); got != 4 {
		t.Errorf("got %d errors, want 4: %v", got, Validate(tree).Errors)
	}
}

func TestCrossDirectoryUnitDropIn(t *testing.T) {
	tree := Tree{
		"web/nginx.container":                []byte(ctr),
		"overrides/nginx.container.d/a.conf": []byte("[Container]\nEnv=A=1\n"),
	}
	r := Validate(tree)
	if len(r.Errors) != 0 || len(r.Warnings) != 0 {
		t.Errorf("errors %v warnings %v", r.Errors, r.Warnings)
	}
}

func TestPrefixDropIn(t *testing.T) {
	tree := Tree{
		"foo.container":           []byte(ctr),
		"foo-bar.container":       []byte(ctr),
		"foo-.container.d/a.conf": []byte("[Container]\n"),
		"bar-.container.d/a.conf": []byte("[Container]\n"),
		"foo-.volume.d/a.conf":    []byte("[Volume]\n"),
	}
	r := Validate(tree)
	if len(r.Errors) != 0 {
		t.Fatalf("errors: %v", r.Errors)
	}
	var got []string
	for _, w := range r.Warnings {
		got = append(got, w.String())
	}
	want := []string{
		"bar-.container.d/a.conf: prefix drop-in bar-.container.d matches no container file",
		"foo-.volume.d/a.conf: prefix drop-in foo-.volume.d matches no volume file",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("warnings:\n got %q\nwant %q", got, want)
	}
}

func TestPrefixMatchingUsesBaseFilename(t *testing.T) {
	// ServiceName= does not affect prefix matching
	tree := Tree{
		"web.container":           []byte("[Container]\nServiceName=foo-web\n"),
		"foo-.container.d/a.conf": []byte("[Container]\n"),
	}
	r := Validate(tree)
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0].Msg, "matches no container") {
		t.Errorf("warnings: %v", r.Warnings)
	}
}

func TestAppliesTo(t *testing.T) {
	tests := []struct {
		path, typ, name string
		want            bool
	}{
		{"foo-.container.d/a.conf", "container", "foo-bar", true},
		{"foo-.container.d/a.conf", "container", "foo-bar-baz", true},
		{"foo-.container.d/a.conf", "container", "foo", false},
		{"foo-.container.d/a.conf", "container", "foobar", false},
		{"foo-.container.d/a.conf", "volume", "foo-bar", false},
		{"foo-bar-.container.d/a.conf", "container", "foo-bar-baz", true},
		{"container.d/a.conf", "container", "anything", true},
		{"container.d/a.conf", "pod", "anything", false},
		{"x/web.container.d/a.conf", "container", "web", true},
		{"x/web.container.d/a.conf", "container", "web2", false},
		{"web.container", "container", "web", false},
	}
	for _, tt := range tests {
		if got := Classify(tt.path).AppliesTo(tt.typ, tt.name); got != tt.want {
			t.Errorf("%s applies to %s.%s = %v, want %v", tt.path, tt.name, tt.typ, got, tt.want)
		}
	}
}

func TestSupportAndMarkerNotParsed(t *testing.T) {
	tree := Tree{
		"web.container":       []byte(ctr),
		"web/conf/nginx.conf": []byte("not ini at all {"),
		"app.yaml":            []byte("::"),
		".svcman-allow-empty": nil,
	}
	r := Validate(tree)
	if len(r.Errors) != 0 {
		t.Errorf("errors: %v", r.Errors)
	}
	if r.Files[".svcman-allow-empty"].Kind != KindMarker || r.Files["app.yaml"].Kind != KindSupport {
		t.Errorf("files: %v", r.Files)
	}
}

func TestIssueString(t *testing.T) {
	if s := (Issue{File: "a", Line: 3, Msg: "m"}).String(); s != "a:3: m" {
		t.Error(s)
	}
	if s := (Issue{File: "a", Msg: "m"}).String(); s != "a: m" {
		t.Error(s)
	}
}

func TestRootlessDirRejected(t *testing.T) {
	r := Validate(Tree{
		"a.container":           []byte("[Container]\nImage=x\n"),
		"users/u.container":     []byte("[Container]\nImage=x\n"),
		"users/1000/notes.txt":  []byte("x"),
		"web/users/b.container": []byte("[Container]\nImage=x\n"), // only the top level is special
	})
	var got []string
	for _, e := range r.Errors {
		got = append(got, e.File)
	}
	if !reflect.DeepEqual(got, []string{"users/1000/notes.txt", "users/u.container"}) {
		t.Fatalf("errors = %v", r.Errors)
	}
	if _, ok := r.Units["users/u.container"]; ok {
		t.Error("unit recorded for a file under users/")
	}
}

func TestCheckName(t *testing.T) {
	for name, bad := range map[string]bool{
		"a.container": false, ".svcman-allow-empty": false, ".gitignore": false,
		"": true, ".": true, "..": true, ".git": true, ".GIT": true, "a/b": true, "a\\b": true, "a\x00b": true,
		".a.container.svcman-tmp": true, "notes.svcman-tmp": true, "a.svcman-tmp.conf": false,
	} {
		if got := CheckName(name) != ""; got != bad {
			t.Errorf("CheckName(%q) bad = %v, want %v", name, got, bad)
		}
	}
}

func TestReadDir(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, c string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("web/nginx.container", ctr)
	mustWrite("web/conf/a.conf", "x")
	mustWrite(".git/HEAD", "ref")
	mustWrite("sub/.git/keep", "kept")     // only the root .git is skipped; a nested one is an issue
	mustWrite("web/back\\slash.conf", "y") // a name the daemon rejects too
	if err := os.Symlink("web", filepath.Join(dir, "lnk")); err != nil {
		t.Fatal(err)
	}

	tree, issues, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := Tree{"web/nginx.container": []byte(ctr), "web/conf/a.conf": []byte("x")}
	if !reflect.DeepEqual(tree, want) {
		t.Errorf("tree = %v, want %v", tree, want)
	}
	if len(issues) != 3 ||
		issues[0].File != "lnk" || !strings.Contains(issues[0].Msg, "symlink") ||
		issues[1].File != "sub/.git" || !strings.Contains(issues[1].Msg, "invalid file name") ||
		issues[2].File != "web/back\\slash.conf" || !strings.Contains(issues[2].Msg, "path separator") {
		t.Errorf("issues = %v", issues)
	}

	// a worktree or submodule checkout has a root .git file, not a directory
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /elsewhere"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "a.container"), []byte(ctr), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, issues, err = ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Tree{"a.container": []byte(ctr)}); !reflect.DeepEqual(tree, want) || len(issues) != 0 {
		t.Errorf("worktree: tree = %v, issues = %v", tree, issues)
	}

	if _, _, err := ReadDir(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected error for missing dir")
	}
	if _, _, err := ReadDir(filepath.Join(dir, "web/conf/a.conf")); err == nil {
		t.Error("expected error for a file")
	}
}

func TestPolicies(t *testing.T) {
	const install = "[Install]\nWantedBy=multi-user.target\n"
	tree := Tree{
		"auto.container":            []byte(ctr + install),
		"required.container":        []byte(ctr + "[Install]\nRequiredBy=x.target\n"),
		"upheld.container":          []byte(ctr + "[Install]\nUpheldBy=x.target\n"),
		"manual.container":          []byte(ctr + "# [Install]\n# WantedBy=multi-user.target\n"),
		"alias.container":           []byte(ctr + "[Install]\nAlias=other.service\n"),
		"reset.container":           []byte(ctr + install + "WantedBy=\n"),
		"reset-then.container":      []byte(ctr + "[Install]\nWantedBy=\nWantedBy=default.target\n"),
		"dropin.container":          []byte(ctr),
		"dropin.container.d/i.conf": []byte(install),
		"undone.container":          []byte(ctr + install),
		"undone.container.d/i.conf": []byte("[Install]\nWantedBy=\n"),
		"app.build":                 []byte("[Build]\nImageTag=localhost/app\n" + install),
		"lan.network":               []byte("[Network]\n" + install),
		"data.volume":               []byte("[Volume]\n"),
	}
	rep := Validate(tree)
	if len(rep.Errors) != 0 {
		t.Fatalf("errors: %v", rep.Errors)
	}
	want := map[string]Policy{
		"auto.service":        PolicyAuto,
		"required.service":    PolicyAuto,
		"upheld.service":      PolicyAuto,
		"manual.service":      PolicyManual,
		"alias.service":       PolicyManual,
		"reset.service":       PolicyManual,
		"reset-then.service":  PolicyAuto,
		"dropin.service":      PolicyAuto,
		"undone.service":      PolicyManual,
		"app-build.service":   PolicyNever,
		"lan-network.service": PolicyAuto,
		"data-volume.service": PolicyManual,
	}
	if !maps.Equal(rep.Policies, want) {
		for u, p := range rep.Policies {
			if want[u] != p {
				t.Errorf("%s: policy %v, want %v", u, p, want[u])
			}
		}
		t.Fatalf("policies = %v", rep.Policies)
	}

	// a type-wide drop-in enables every unit of its type
	rep = Validate(Tree{"a.container": []byte(ctr), "container.d/i.conf": []byte(install)})
	if rep.Policies["a.service"] != PolicyAuto {
		t.Errorf("type-wide drop-in: policy %v, want auto", rep.Policies["a.service"])
	}
}
