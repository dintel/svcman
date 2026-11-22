package reconcile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dintel/svcman/internal/quadlet"
)

// TempSuffix ends the name of every temp file svcman creates in target_dir.
const TempSuffix = quadlet.TempSuffix

// notRegular is the hash recorded for a path that exists on disk but isn't a regular file.
// It never equals a content hash, so such a path is always rewritten or reported.
const notRegular = "!not-a-regular-file"

// HostView is what Plan needs to know about target_dir.
type HostView struct {
	// Hashes holds the on-disk hash of every manifest path and every new path that exists.
	// A path missing on disk has no entry.
	Hashes map[string]string
	// Unowned holds the quadlet files and drop-ins on disk that are neither owned (in the
	// manifest) nor part of the new tree.
	Unowned quadlet.Tree
}

// CollectHostView reads target_dir for Plan. A missing target_dir is an empty host.
func CollectHostView(targetDir string, m *Manifest, newTree quadlet.Tree) (HostView, error) {
	hv := HostView{Hashes: map[string]string{}, Unowned: quadlet.Tree{}}

	hashPath := func(rel string) error {
		if _, done := hv.Hashes[rel]; done {
			return nil
		}
		p := filepath.Join(targetDir, filepath.FromSlash(rel))
		st, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", p, err)
		}
		if !st.Mode().IsRegular() {
			hv.Hashes[rel] = notRegular
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // path inside target_dir
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		hv.Hashes[rel] = Hash(data)
		return nil
	}
	for rel := range m.Files {
		if err := hashPath(rel); err != nil {
			return HostView{}, err
		}
	}
	for rel := range newTree {
		if err := hashPath(rel); err != nil {
			return HostView{}, err
		}
	}

	err := filepath.WalkDir(targetDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == targetDir && errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(targetDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, TempSuffix) {
			return nil
		}
		if _, owned := m.Files[rel]; owned {
			return nil
		}
		if _, desired := newTree[rel]; desired {
			return nil
		}
		f := quadlet.Classify(rel)
		if f.Kind != quadlet.KindQuadlet && !f.IsDropIn() {
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // path inside target_dir
		if err != nil {
			if d.Type()&fs.ModeSymlink != 0 {
				return nil // dangling symlink: quadlet can't read it either
			}
			return fmt.Errorf("read %s: %w", p, err)
		}
		hv.Unowned[rel] = data
		return nil
	})
	if err != nil {
		return HostView{}, fmt.Errorf("scan %s: %w", targetDir, err)
	}
	return hv, nil
}
