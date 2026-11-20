package quadlet

import (
	"path"
	"sort"
	"strings"
)

// AffectedUnits maps changed paths (added, modified or removed) to the sorted, de-duplicated
// units that must restart in the new tree:
//   - a quadlet file restarts its own unit (a removed one has no unit left to restart)
//   - a drop-in restarts every unit of its type it applies to
//   - a support file restarts the units of the nearest ancestor directory, its own included,
//     that directly contains quadlet files; with no such directory it is reported as a warning
//
// The marker file affects nothing.
func AffectedUnits(paths []string, tree Tree) ([]string, []Issue) {
	units := UnitNames(tree)

	// quadlet files of the new tree, and the directories that directly hold them
	var quadlets []File
	byDir := map[string][]string{} // dir ("" for root) -> unit names
	for p, u := range units {
		f := Classify(p)
		quadlets = append(quadlets, f)
		dir := path.Dir(p)
		if dir == "." {
			dir = ""
		}
		byDir[dir] = append(byDir[dir], u)
	}

	set := map[string]bool{}
	var warnings []Issue
	for _, p := range paths {
		f := Classify(p)
		switch {
		case f.Kind == KindQuadlet:
			if u, ok := units[p]; ok {
				set[u] = true
			}
		case f.IsDropIn():
			for _, q := range quadlets {
				if f.AppliesTo(q.Type, q.Name) {
					set[units[q.Path]] = true
				}
			}
		case f.Kind == KindSupport:
			dirUnits, ok := nearestQuadletDir(p, byDir)
			if !ok {
				warnings = append(warnings, Issue{File: p,
					Msg: "support file has no directory with quadlet files above it, no unit restarted"})
				continue
			}
			for _, u := range dirUnits {
				set[u] = true
			}
		}
	}

	res := make([]string, 0, len(set))
	for u := range set {
		res = append(res, u)
	}
	sort.Strings(res)
	sortIssues(warnings)
	return res, warnings
}

// nearestQuadletDir walks from the file's directory up to the root and returns the units of
// the first directory that directly contains quadlet files.
func nearestQuadletDir(p string, byDir map[string][]string) ([]string, bool) {
	dir := p
	for {
		i := strings.LastIndexByte(dir, '/')
		if i < 0 {
			dir = ""
		} else {
			dir = dir[:i]
		}
		if us, ok := byDir[dir]; ok {
			return us, true
		}
		if dir == "" {
			return nil, false
		}
	}
}
