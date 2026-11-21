package quadlet

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ReadDir loads every regular file under dir into a Tree keyed by slash-separated relative
// paths, the same shape the daemon builds from a git commit. Symlinks and other non-regular
// files are reported as issues (the daemon rejects them too) and left out of the tree. A
// ".git" directory at the root is skipped, so the repo root can be validated directly.
// The returned error is for I/O failures, including a missing or non-directory dir.
func ReadDir(dir string) (Tree, []Issue, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !st.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a directory", dir)
	}

	tree := Tree{}
	var issues []Issue
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			issues = append(issues, Issue{File: rel, Msg: "symlinks are not supported"})
			return nil
		case !d.Type().IsRegular():
			issues = append(issues, Issue{File: rel, Msg: "not a regular file"})
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		tree[rel] = data
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	SortIssues(issues)
	return tree, issues, nil
}
