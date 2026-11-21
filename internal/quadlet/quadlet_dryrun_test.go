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
	if _, err := os.Stat(quadletBin); err != nil {
		t.Skipf("%s not available: %v", quadletBin, err)
	}
	// the tree uses .build/.artifact files and 5.8 naming rules; older generators
	// (e.g. podman 4.9 on CI runners) would fail for reasons unrelated to svcman
	ver, err := exec.Command(quadletBin, "-version").Output() //nolint:gosec // fixed binary path, test only
	if err != nil {
		t.Skipf("%s -version: %v", quadletBin, err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(ver)), "%d.%d", &major, &minor); err != nil ||
		major < 5 || (major == 5 && minor < 8) {
		t.Skipf("quadlet %q is older than 5.8", strings.TrimSpace(string(ver)))
	}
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
