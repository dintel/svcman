package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		perm os.FileMode
		tmp  string
	}{
		{"random temp name", 0o600, ""},
		{"fixed temp name", 0o644, filepath.Join(dir, ".fixed.tmp")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(dir, tt.name)
			if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := WriteFile(p, []byte("new"), tt.perm, tt.tmp); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(p) //nolint:gosec // test path
			if err != nil || string(data) != "new" {
				t.Fatalf("content = %q, %v", data, err)
			}
			st, err := os.Stat(p)
			if err != nil || st.Mode().Perm() != tt.perm {
				t.Fatalf("mode = %v, %v; want %v", st.Mode(), err, tt.perm)
			}
		})
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestWriteFileErrors(t *testing.T) {
	dir := t.TempDir()
	if err := WriteFile(filepath.Join(dir, "missing", "f"), nil, 0o600, ""); err == nil {
		t.Error("missing directory: want error")
	}
	// the target is a non-empty directory: rename fails and the temp file is removed
	target := filepath.Join(dir, "d")
	if err := os.MkdirAll(filepath.Join(target, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, ".d.tmp")
	if err := WriteFile(target, []byte("x"), 0o644, tmp); err == nil {
		t.Error("rename over a directory: want error")
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("temp file left behind: %v", err)
	}
	if err := SyncDir(filepath.Join(dir, "missing")); err == nil {
		t.Error("SyncDir on a missing dir: want error")
	}
}
