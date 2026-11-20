package reconcile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestFile)

	m, err := LoadManifest(path)
	if err != nil {
		t.Fatalf("missing manifest: %v", err)
	}
	if len(m.Files) != 0 {
		t.Fatalf("missing manifest should be empty, got %v", m.Files)
	}

	m.Files["web/a.container"] = FileEntry{SHA256: Hash([]byte("x")), Units: []string{"a.service"}}
	m.Files["web/conf/n.conf"] = FileEntry{SHA256: Hash([]byte("y"))}
	m.Files["b.volume"] = FileEntry{SHA256: Hash([]byte("z")), Units: []string{"b-volume.service"}}
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 3 || got.Files["web/a.container"].Units[0] != "a.service" ||
		got.Files["web/conf/n.conf"].Units != nil {
		t.Errorf("round trip mismatch: %+v", got.Files)
	}
	eq(t, "units", got.Units(), []string{"a.service", "b-volume.service"})

	raw, err := os.ReadFile(path) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), `"units"`); n != 2 {
		t.Errorf("only quadlet files carry units, got %d in %s", n, raw)
	}

	// no temp files left behind
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("dir has %d entries, want 1", len(entries))
	}

	c := got.Clone()
	c.Files["web/a.container"].Units[0] = "changed"
	if got.Files["web/a.container"].Units[0] != "a.service" {
		t.Error("Clone shares unit slices")
	}
}

func TestLoadManifestErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestFile)
	if err := os.WriteFile(path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(path); err == nil {
		t.Error("expected a parse error")
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(path)
	if err != nil || m.Files == nil {
		t.Errorf("empty object: m=%v err=%v", m, err)
	}
	if err := m.Save(filepath.Join(dir, "missing", ManifestFile)); err == nil {
		t.Error("expected an error saving into a missing directory")
	}
}

func TestCollectHostView(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, data string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("web/a.container", ctrA)        // owned
	write("web/b.container", ctrB)        // new, unowned on disk
	write("x.container", ctrA)            // unowned quadlet
	write("container.d/10.conf", "[X]\n") // unowned drop-in
	write("notes.txt", "hi")              // unowned support file: ignored
	write(".a.container"+TempSuffix, "")  // temp file: ignored
	if err := os.MkdirAll(filepath.Join(dir, "dir.container"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(dir, "dangling.container")); err != nil {
		t.Fatal(err)
	}

	m := manifestOf(tree("web/a.container", ctrA, "gone.container", ctrB, "notes.txt/sub", "x"))
	m.Files["dir.container"] = FileEntry{SHA256: Hash(nil)}
	newTree := tree("web/a.container", ctrA, "web/b.container", ctrB, "c.container", ctrA)

	hv, err := CollectHostView(dir, m, newTree)
	if err != nil {
		t.Fatal(err)
	}
	wantHashes := map[string]string{
		"web/a.container": Hash([]byte(ctrA)),
		"web/b.container": Hash([]byte(ctrB)),
		"dir.container":   notRegular,
	}
	if len(hv.Hashes) != len(wantHashes) {
		t.Errorf("hashes = %v, want %v", hv.Hashes, wantHashes)
	}
	for p, h := range wantHashes {
		if hv.Hashes[p] != h {
			t.Errorf("hash[%s] = %q, want %q", p, hv.Hashes[p], h)
		}
	}
	eq(t, "unowned", sortedPaths(hv.Unowned), []string{"container.d/10.conf", "x.container"})

	missing, err := CollectHostView(filepath.Join(dir, "nope"), m, newTree)
	if err != nil {
		t.Fatalf("missing target dir: %v", err)
	}
	if len(missing.Hashes) != 0 || len(missing.Unowned) != 0 {
		t.Errorf("missing target dir should be empty, got %+v", missing)
	}

	// the collected view feeds Plan: the new file differs from nothing, so it's adopted
	p, err := MakePlan(newTree, newTree, m, hv, PlanState{})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "adopt", p.Adopt, []string{"web/b.container"})
	eq(t, "writes", p.Writes, []string{"c.container"})
}
