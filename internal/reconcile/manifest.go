// Package reconcile computes and applies the changes that bring target_dir and the
// systemd units in line with a commit tree.
package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// ManifestFile is the manifest's name inside state_dir.
const ManifestFile = "manifest.json"

// FileEntry records one owned file: the hash of the content svcman wrote and, for quadlet
// base files only, the units it generates.
type FileEntry struct {
	SHA256 string   `json:"sha256"`
	Units  []string `json:"units,omitempty"`
}

// Manifest lists the files svcman owns in target_dir, keyed by slash-separated relative path.
type Manifest struct {
	Files map[string]FileEntry `json:"files"`
}

// NewManifest returns an empty manifest.
func NewManifest() *Manifest {
	return &Manifest{Files: map[string]FileEntry{}}
}

// Units returns the sorted, de-duplicated units of every owned file.
func (m *Manifest) Units() []string {
	set := map[string]bool{}
	for _, e := range m.Files {
		for _, u := range e.Units {
			set[u] = true
		}
	}
	return sortedKeys(set)
}

// Clone returns a deep copy.
func (m *Manifest) Clone() *Manifest {
	c := NewManifest()
	for p, e := range m.Files {
		c.Files[p] = FileEntry{SHA256: e.SHA256, Units: append([]string(nil), e.Units...)}
	}
	return c
}

// LoadManifest reads the manifest at path. A missing file gives an empty manifest.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path comes from the config
	if errors.Is(err, fs.ErrNotExist) {
		return NewManifest(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	m := NewManifest()
	if err := json.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	if m.Files == nil {
		m.Files = map[string]FileEntry{}
	}
	return m, nil
}

// Save writes the manifest to path atomically.
func (m *Manifest) Save(path string) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	return WriteJSONFile(path, append(data, '\n'))
}

// WriteJSONFile atomically replaces path with data (mode 0600): temp file in the same
// directory, fsync, rename, then fsync of the directory.
func WriteJSONFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so a rename in it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // our own state/target directory
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}

// Hash returns the hex sha256 of data, the form stored in the manifest.
func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sortedKeys(set map[string]bool) []string {
	res := make([]string, 0, len(set))
	for k := range set {
		res = append(res, k)
	}
	sort.Strings(res)
	return res
}
