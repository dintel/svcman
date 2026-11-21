package quadlet

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// AffectedUnits maps changed paths (added, modified or removed) to the sorted, de-duplicated
// units that must restart in the new tree:
//   - a quadlet file restarts its own unit (a removed one has no unit left to restart)
//   - a drop-in restarts every unit of its type it applies to
//   - a support file restarts the units whose quadlet file or drop-ins refer to it or to a
//     directory above it (see refersTo); one nothing refers to restarts nothing and is
//     reported as a warning
//
// The marker file affects nothing. rep is the validation report of the new tree. Whether a
// unit is then really restarted depends on its Policy.
func AffectedUnits(paths []string, rep *Report) ([]string, []Issue) {
	set := map[string]bool{}
	var warnings []Issue
	for _, p := range paths {
		f := Classify(p)
		switch {
		case f.Kind == KindQuadlet:
			if u, ok := rep.Units[p]; ok {
				set[u] = true
			}
		case f.IsDropIn():
			for _, q := range rep.DropInTargets(f) {
				set[rep.Units[q]] = true
			}
		case f.Kind == KindSupport:
			found := false
			for q, u := range rep.Units {
				if rep.refersTo(q, p) {
					set[u] = true
					found = true
				}
			}
			if !found {
				warnings = append(warnings, Issue{File: p,
					Msg: "no quadlet file refers to this file, no unit restarted"})
			}
		}
	}

	SortIssues(warnings)
	return slices.Sorted(maps.Keys(set)), warnings
}

// refersTo reports whether quadlet file q or a drop-in applying to it has a value that
// names support file p, or a directory above p, by a relative path. Values are split into
// words at whitespace, quotes, ',', ':' and '='; a word matches when, cleaned, it equals
// the path of p or of one of its parent directories relative to q's directory (or to the
// drop-in's directory). So File=Containerfile, EnvironmentFile=app.env, Yaml=k8s/app.yaml
// and Volume=./conf:/etc/app:ro all count, and SetWorkingDirectory=. names q's whole
// directory. Absolute paths never match: they aren't files in the repo.
func (r *Report) refersTo(q, p string) bool {
	// targets returns the relative paths, seen from dir, of p and its parent directories
	targets := func(dir string) map[string]bool {
		res := map[string]bool{}
		for x := p; ; {
			if rel, err := filepath.Rel(dir, x); err == nil {
				res[filepath.ToSlash(rel)] = true
			}
			if x == "." {
				return res
			}
			x = path.Dir(x)
		}
	}
	match := func(u *Unit, want map[string]bool) bool {
		for _, s := range u.Sections {
			for _, e := range s.Entries {
				for _, w := range strings.FieldsFunc(e.Value, isValueSep) {
					if !path.IsAbs(w) && want[path.Clean(w)] {
						return true
					}
				}
			}
		}
		return false
	}

	qDir := targets(path.Dir(q))
	if u := r.parsed[q]; u != nil && match(u, qDir) {
		return true
	}
	qf := r.Files[q]
	for d, f := range r.Files {
		if !f.IsDropIn() || !f.AppliesTo(qf.Type, qf.Name) || r.parsed[d] == nil {
			continue
		}
		// relative paths in a drop-in may be meant from the unit's or the drop-in's directory
		if match(r.parsed[d], qDir) || match(r.parsed[d], targets(path.Dir(d))) {
			return true
		}
	}
	return false
}

// isValueSep splits a value into the words refersTo compares with paths.
func isValueSep(r rune) bool {
	switch r {
	case ' ', '\t', '"', '\'', ',', ':', '=':
		return true
	}
	return false
}
