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
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/dintel/svcman/internal/fsutil"
)

// ManifestFile is the manifest's name inside state_dir.
const ManifestFile = "manifest.json"

// ManifestPath returns the manifest path inside stateDir.
func ManifestPath(stateDir string) string {
	return filepath.Join(stateDir, ManifestFile)
}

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
	return slices.Sorted(maps.Keys(set))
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

// Save writes the manifest to path atomically (mode 0600).
func (m *Manifest) Save(path string) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	return fsutil.WriteFile(path, append(data, '\n'), 0o600, "")
}

// Equal reports whether m and o list the same files with the same hashes and units.
func (m *Manifest) Equal(o *Manifest) bool {
	return maps.EqualFunc(m.Files, o.Files, func(a, b FileEntry) bool {
		return a.SHA256 == b.SHA256 && slices.Equal(a.Units, b.Units)
	})
}

// Hash returns the hex sha256 of data, the form stored in the manifest.
func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
