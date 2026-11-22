package quadlet

import (
	"bufio"
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec" // test only: production code never execs; this test runs podman's generator when installed
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// quadletBin is podman's quadlet generator. The test below skips when it's missing.
const quadletBin = "/usr/libexec/podman/quadlet"

// TestUnitNamesMatchQuadlet checks the unit names Validate predicts against the ones
// podman's own generator produces for the same tree, via `quadlet -dryrun` on a temp dir
// (QUADLET_UNIT_DIRS), which needs neither root nor systemd. It's skipped when quadlet
// isn't installed.
func TestUnitNamesMatchQuadlet(t *testing.T) {
	requireQuadlet(t)
	tree := Tree{
		"plain.container":     []byte("[Container]\nImage=docker.io/library/alpine:3\n"),
		"plain.volume":        []byte("[Volume]\n"),
		"plain.network":       []byte("[Network]\n"),
		"plain.pod":           []byte("[Pod]\n"),
		"plainkube.kube":      []byte("[Kube]\nYaml=a.yaml\n"),
		"plain.image":         []byte("[Image]\nImage=docker.io/library/alpine:3\n"),
		"plain.build":         []byte("[Build]\nImageTag=localhost/x:1\nFile=Containerfile\nSetWorkingDirectory=unit\n"),
		"plain.artifact":      []byte("[Artifact]\nArtifact=quay.io/x/y:1\n"),
		"web/nginx.container": []byte("[Container]\nImage=docker.io/library/nginx:1\n"),
		"web/renamed.container": []byte("[Container]\nImage=docker.io/library/nginx:1\n" +
			"ServiceName=front\n"),
		"last.container": []byte("[Container]\nImage=docker.io/library/alpine:3\n" +
			"ServiceName=first\nServiceName=second\n"),
		"sfx.container": []byte("[Container]\nImage=docker.io/library/alpine:3\n" +
			"ServiceName=a:b_c-d.service\n"),
		"spaced.container": []byte("[Container]\nImage=docker.io/library/alpine:3\n" +
			"ServiceName =  padded  \n"),
		"vol.volume":   []byte("[Volume]\nServiceName=store\n"),
		"net.network":  []byte("[Network]\nServiceName=lan\n"),
		"grp.pod":      []byte("[Pod]\nServiceName=group\n"),
		"k8s.kube":     []byte("[Kube]\nYaml=a.yaml\nServiceName=k8s-app\n"),
		"img.image":    []byte("[Image]\nImage=docker.io/library/alpine:3\nServiceName=img\n"),
		"bld.build":    []byte("[Build]\nImageTag=localhost/y:1\nFile=Containerfile\nSetWorkingDirectory=unit\nServiceName=bld\n"),
		"art.artifact": []byte("[Artifact]\nArtifact=quay.io/x/z:1\nServiceName=art\n"),
		"other.container": []byte("[Container]\nImage=docker.io/library/alpine:3\n" +
			"[Service]\nServiceName=ignored\n"),
		// drop-ins don't rename (svcman rejects ServiceName= in them anyway)
		"web/nginx.container.d/10.conf": []byte("[Container]\nEnvironment=A=1\n"),
		"container.d/10.conf":           []byte("[Service]\nRestart=always\n"),
	}
	rep := Validate(tree)
	if len(rep.Errors) != 0 {
		t.Fatalf("tree doesn't validate: %v", rep.Errors)
	}

	dir := writeTree(t, tree)
	cmd := exec.Command(quadletBin, "-dryrun") //nolint:gosec // fixed binary path, test only
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("quadlet -dryrun: %v\n%s", err, stderr.String())
	}

	got := map[string]string{} // path relative to dir -> unit
	var unit string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if name, ok := strings.CutPrefix(line, "---"); ok && strings.HasSuffix(name, "---") {
			unit = strings.TrimSuffix(name, "---")
			continue
		}
		if src, ok := strings.CutPrefix(line, "SourcePath="); ok && unit != "" {
			rel, err := filepath.Rel(dir, src)
			if err != nil {
				t.Fatal(err)
			}
			got[filepath.ToSlash(rel)] = unit
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, rep.Units) {
		for _, p := range slices.Sorted(maps.Keys(rep.Units)) {
			if got[p] != rep.Units[p] {
				t.Errorf("%s: quadlet generates %q, svcman predicts %q", p, got[p], rep.Units[p])
			}
		}
		for p := range got {
			if _, ok := rep.Units[p]; !ok {
				t.Errorf("%s: quadlet generates %q, svcman predicts nothing", p, got[p])
			}
		}
	}
}

// TestPoliciesMatchQuadlet checks that the units Validate gives PolicyAuto are exactly the
// ones podman's generator enables (links into a *.wants/*.requires/*.upholds directory),
// running the generator into a temp output dir, which needs neither root nor systemd.
func TestPoliciesMatchQuadlet(t *testing.T) {
	requireQuadlet(t)
	const (
		img     = "[Container]\nImage=docker.io/library/alpine:3\n"
		install = "[Install]\nWantedBy=multi-user.target\n"
	)
	tree := Tree{
		"auto.container":            []byte(img + install),
		"required.container":        []byte(img + "[Install]\nRequiredBy=default.target\n"),
		"upheld.container":          []byte(img + "[Install]\nUpheldBy=default.target\n"),
		"manual.container":          []byte(img + "# [Install]\n# WantedBy=multi-user.target\n"),
		"alias.container":           []byte(img + "[Install]\nAlias=other.service\n"),
		"reset.container":           []byte(img + install + "WantedBy=\n"),
		"reset-then.container":      []byte(img + "[Install]\nWantedBy=\nWantedBy=default.target\n"),
		"dropin.container":          []byte(img),
		"dropin.container.d/i.conf": []byte(install),
		"undone.container":          []byte(img + install),
		"undone.container.d/i.conf": []byte("[Install]\nWantedBy=\n"),
		"lan.network":               []byte("[Network]\n" + install),
		"data.volume":               []byte("[Volume]\n"),
	}
	rep := Validate(tree)
	if len(rep.Errors) != 0 {
		t.Fatalf("tree doesn't validate: %v", rep.Errors)
	}
	dir := writeTree(t, tree)
	out := t.TempDir()
	cmd := exec.Command(quadletBin, out) //nolint:gosec // fixed binary path, test only
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+dir)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("quadlet: %v\n%s", err, msg)
	}
	enabled := map[string]bool{}
	links, err := filepath.Glob(filepath.Join(out, "*.*/*.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range links {
		enabled[filepath.Base(l)] = true
	}
	for u, p := range rep.Policies {
		if (p == PolicyAuto) != enabled[u] {
			t.Errorf("%s: svcman policy %v, quadlet enabled = %v", u, p, enabled[u])
		}
	}
}

// requireQuadlet skips the test unless podman's quadlet 5.8 or newer is installed. The
// trees use .build/.artifact files and 5.8 naming rules; older generators (e.g. podman 4.9
// on CI runners) would fail for reasons unrelated to svcman.
func requireQuadlet(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(quadletBin); err != nil {
		t.Skipf("%s not available: %v", quadletBin, err)
	}
	ver, err := exec.Command(quadletBin, "-version").Output() //nolint:gosec // fixed binary path, test only
	if err != nil {
		t.Skipf("%s -version: %v", quadletBin, err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(ver)), "%d.%d", &major, &minor); err != nil ||
		major < 5 || (major == 5 && minor < 8) {
		t.Skipf("quadlet %q is older than 5.8", strings.TrimSpace(string(ver)))
	}
}

// writeTree writes tree into a new temp dir and returns it.
func writeTree(t *testing.T, tree Tree) string {
	t.Helper()
	dir := t.TempDir()
	for rel, data := range tree {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
