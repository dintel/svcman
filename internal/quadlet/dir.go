package quadlet

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ReadDir loads every regular file under dir into a Tree keyed by slash-separated relative
// paths, the same shape the daemon builds from a git commit. Symlinks and other non-regular
// files, and names CheckName refuses, are reported as issues (the daemon rejects them too)
// and left out of the tree. A ".git" at the root (a directory, or the "gitdir: ..." file of a
// worktree or submodule) is skipped, so the repo root can be validated directly.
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
		if rel == ".git" { // a dir, or a "gitdir: ..." file in worktrees and submodules
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if msg := CheckName(d.Name()); msg != "" {
			issues = append(issues, Issue{File: rel, Msg: msg})
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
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

// TempSuffix ends the name of every temp file svcman creates in target_dir. Repo files
// can't use it: they'd be removed as stale temp files on every daemon start.
const TempSuffix = ".svcman-tmp"

// CheckName returns why a file or directory name can't be mirrored to target_dir, or ""
// if it can. git itself never creates such names in a commit, but a crafted tree object can
// hold them and they would let a path escape the target dir; a working tree can hold a
// nested ".git".
func CheckName(name string) string {
	switch {
	case name == "", name == ".", name == "..", strings.EqualFold(name, ".git"):
		return fmt.Sprintf("invalid file name %q", name)
	case strings.ContainsAny(name, "/\\\x00"):
		return fmt.Sprintf("file name %q contains a path separator or NUL", name)
	case strings.HasSuffix(name, TempSuffix):
		return fmt.Sprintf("file name %q ends in %s, reserved for svcman's temp files", name, TempSuffix)
	}
	return ""
}
