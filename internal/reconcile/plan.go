package reconcile

import (
	"bytes"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/dintel/svcman/internal/quadlet"
)

// CommitError means the commit can't be applied as it is. The worker rejects it.
type CommitError struct {
	Issues []quadlet.Issue
}

func (e *CommitError) Error() string { return "invalid commit: " + joinIssues(e.Issues) }

// HostError means the host is in a state that blocks applying. It's retried on every run.
type HostError struct {
	Issues []quadlet.Issue
}

func (e *HostError) Error() string { return "host conflict: " + joinIssues(e.Issues) }

func joinIssues(is []quadlet.Issue) string {
	msgs := make([]string, 0, len(is))
	for _, i := range is {
		msgs = append(msgs, i.String())
	}
	return strings.Join(msgs, "; ")
}

// PlanState is the part of the persisted state that Plan takes into account.
type PlanState struct {
	// PendingRestarts were planned by an apply that didn't complete.
	PendingRestarts []string
	// PendingStops were stopped, or about to be stopped, by an apply that didn't complete.
	PendingStops []string
	// FailedUnits failed to start or restart on the last completed apply.
	FailedUnits []string
}

// Plan is the set of actions that brings target_dir and the units in line with a tree.
// All path and unit lists are sorted.
type Plan struct {
	// Files is the new tree; Writes take their content from it.
	Files quadlet.Tree
	// Manifest is the manifest once the plan is fully applied.
	Manifest *Manifest

	Writes   []string
	Deletes  []string
	Adopt    []string
	Stops    []string
	Starts   []string
	Restarts []string
	// TryRestarts are restarted only if running: changed units with PolicyManual.
	TryRestarts []string
	Reload      bool
	Warnings    []quadlet.Issue

	// PendingStops is Stops plus the pending stops of earlier incomplete applies. Apply
	// persists it before stopping anything, so a unit stopped by an apply that then fails
	// is started again even if the next run plans a different tree.
	PendingStops []string
}

// Empty reports whether applying the plan would do nothing.
func (p *Plan) Empty() bool {
	return len(p.Writes)+len(p.Deletes)+len(p.Adopt)+len(p.Stops)+len(p.Starts)+len(p.Restarts)+len(p.TryRestarts) == 0 &&
		!p.Reload
}

// MakePlan computes the plan that moves the host from old to newTree.
//
// old is the last applied tree, or nil when it's unknown (no last applied sha, or its tree
// is unavailable). A known but empty tree must be passed as a non-nil empty Tree.
//
// The error is a *CommitError when the new tree itself is unacceptable and a *HostError
// when files on the host block applying.
func MakePlan(old, newTree quadlet.Tree, m *Manifest, host HostView, st PlanState) (*Plan, error) {
	rep := quadlet.Validate(newTree)
	if len(rep.Errors) > 0 {
		return nil, &CommitError{Issues: rep.Errors}
	}
	manifestUnits := m.Units()
	if len(rep.Units) == 0 && len(manifestUnits) > 0 {
		if _, ok := newTree[quadlet.AllowEmptyMarker]; !ok {
			return nil, &CommitError{Issues: []quadlet.Issue{{File: ".",
				Msg: fmt.Sprintf("tree has no units but %d are managed; commit %s to remove them all",
					len(manifestUnits), quadlet.AllowEmptyMarker)}}}
		}
	}

	p := &Plan{Files: newTree, Manifest: NewManifest()}
	p.Warnings = append(p.Warnings, rep.Warnings...)

	var hostIssues []quadlet.Issue
	hostIssues, p.Warnings = checkUnowned(rep, host.Unowned, p.Warnings)
	hostIssues = append(hostIssues, p.planFiles(rep, m, host)...)
	if len(hostIssues) > 0 {
		quadlet.SortIssues(hostIssues)
		return nil, &HostError{Issues: hostIssues}
	}

	diff := diffPaths(old, newTree)
	p.planUnits(old, rep, manifestUnits, diff, st)
	// Pending restarts mean an apply was interrupted, possibly after writing files but
	// before its reload, so reload again before restarting. Adopted files may never have
	// been loaded (copied in by hand without a daemon-reload), and a failed unit may have
	// failed because its unit wasn't generated yet, so both reload too.
	newUnits := toSet(rep.UnitList())
	retried := slices.ContainsFunc(st.FailedUnits, func(u string) bool { return newUnits[u] })
	p.Reload = len(diff) > 0 || len(p.Writes) > 0 || len(p.Deletes) > 0 || len(p.Adopt) > 0 ||
		len(st.PendingRestarts) > 0 || retried
	quadlet.SortIssues(p.Warnings)
	return p, nil
}

// planFiles fills in the plan's manifest, writes, adoptions and deletes, and returns the
// host files that block applying.
func (p *Plan) planFiles(rep *quadlet.Report, m *Manifest, host HostView) []quadlet.Issue {
	var hostIssues []quadlet.Issue
	for _, rel := range sortedKeys(p.Files) {
		want := Hash(p.Files[rel])
		entry := FileEntry{SHA256: want}
		if u, ok := rep.Units[rel]; ok {
			entry.Units = []string{u}
		}
		p.Manifest.Files[rel] = entry

		disk, onDisk := host.Hashes[rel]
		_, owned := m.Files[rel]
		switch {
		case onDisk && disk == want:
			if !owned {
				p.Adopt = append(p.Adopt, rel)
			}
		case onDisk && !owned:
			hostIssues = append(hostIssues, quadlet.Issue{File: rel,
				Msg: "exists on the host with different content and isn't managed by svcman"})
		default:
			p.Writes = append(p.Writes, rel)
		}
	}
	for _, rel := range sortedKeys(m.Files) {
		if _, ok := p.Files[rel]; !ok {
			p.Deletes = append(p.Deletes, rel)
		}
	}
	return hostIssues
}

// planUnits fills in the plan's stops, starts and restarts. It runs after planFiles. diff
// holds the paths changed between old and the new tree.
func (p *Plan) planUnits(old quadlet.Tree, rep *quadlet.Report, manifestUnits, diff []string, st PlanState) {
	newUnits := rep.UnitList()
	newSet := toSet(newUnits)
	manifestSet := toSet(manifestUnits)
	stops := map[string]bool{}
	for _, u := range manifestUnits {
		if !newSet[u] {
			stops[u] = true
		}
	}

	starts := map[string]bool{}
	restarts := map[string]bool{}
	switch {
	case old != nil:
		oldSet := toSet(quadlet.Validate(old).UnitList())
		for _, u := range newUnits {
			if !oldSet[u] {
				starts[u] = true
			}
		}
		changed := toSet(diff)
		for _, rel := range append(append([]string{}, p.Writes...), p.Deletes...) {
			changed[rel] = true
		}
		affected, warns := quadlet.AffectedUnits(sortedKeys(changed), rep)
		p.Warnings = append(p.Warnings, warns...)
		for _, u := range affected {
			restarts[u] = true
		}
	case len(manifestUnits) == 0:
		for _, u := range newUnits {
			starts[u] = true
		}
	default:
		// no baseline: everything managed may have changed
		for _, u := range newUnits {
			if manifestSet[u] {
				restarts[u] = true
			} else {
				starts[u] = true
			}
		}
	}
	// a failed unit may still run its old config after a failed restart, and a pending
	// stop may have taken effect: restart both (a restart of an inactive unit starts it)
	for _, u := range slices.Concat(st.FailedUnits, st.PendingRestarts, st.PendingStops) {
		if newSet[u] {
			restarts[u] = true
		}
	}
	// A unit both to start and to restart is restarted when a previous apply may have
	// started it (it's in the manifest), since starting an active unit is a no-op and its
	// new config would never apply. A unit svcman never deployed is only started.
	for u := range restarts {
		switch {
		case stops[u]:
			delete(restarts, u)
		case starts[u] && manifestSet[u]:
			delete(starts, u)
		case starts[u]:
			delete(restarts, u)
		}
	}

	// The unit's policy decides what is really done: PolicyManual units are never started and
	// only restarted if running; PolicyNever (.build) units are neither.
	tryRestarts := map[string]bool{}
	for u := range starts {
		if rep.Policies[u] != quadlet.PolicyAuto {
			delete(starts, u)
		}
	}
	for u := range restarts {
		switch rep.Policies[u] {
		case quadlet.PolicyManual:
			tryRestarts[u] = true
			delete(restarts, u)
		case quadlet.PolicyNever:
			delete(restarts, u)
		}
	}

	p.Stops = sortedKeys(stops)
	p.Starts = sortedKeys(starts)
	p.Restarts = sortedKeys(restarts)
	p.TryRestarts = sortedKeys(tryRestarts)
	for _, u := range st.PendingStops {
		stops[u] = true
	}
	p.PendingStops = sortedKeys(stops)
}

// checkUnowned compares unowned host files with the desired tree. Collisions that change
// which unit a desired file produces, or which drop-in quadlet uses, are host errors; an
// unowned drop-in that merely applies to a managed unit is a warning.
func checkUnowned(rep *quadlet.Report, unowned quadlet.Tree, warnings []quadlet.Issue) ([]quadlet.Issue, []quadlet.Issue) {
	if len(unowned) == 0 {
		return nil, warnings
	}
	var errs []quadlet.Issue
	desiredBase := map[string]string{} // base filename -> path
	desiredUnit := map[string]string{} // unit -> path
	for rel, u := range rep.Units {
		desiredBase[path.Base(rel)] = rel
		desiredUnit[u] = rel
	}
	desiredDropIn := map[string]string{} // drop-in dir name + "/" + conf name -> path
	for rel, f := range rep.Files {
		if f.IsDropIn() {
			desiredDropIn[dropInKey(f)] = rel
		}
	}

	unownedRep := quadlet.Validate(unowned)
	for _, rel := range sortedKeys(unowned) {
		f := quadlet.Classify(rel)
		if f.Kind == quadlet.KindQuadlet {
			if d, ok := desiredBase[path.Base(rel)]; ok {
				errs = append(errs, quadlet.Issue{File: rel,
					Msg: fmt.Sprintf("unmanaged file has the same base filename as %s", d)})
				continue
			}
			if u := unownedRep.Units[rel]; desiredUnit[u] != "" {
				errs = append(errs, quadlet.Issue{File: rel,
					Msg: fmt.Sprintf("unmanaged file generates %s, also generated by %s", u, desiredUnit[u])})
			}
			continue
		}
		if !f.IsDropIn() {
			continue
		}
		if d, ok := desiredDropIn[dropInKey(f)]; ok {
			errs = append(errs, quadlet.Issue{File: rel,
				Msg: fmt.Sprintf("unmanaged drop-in has the same name as %s (quadlet would mask one)", d)})
			continue
		}
		var applies []string
		for _, q := range rep.DropInTargets(f) {
			applies = append(applies, rep.Units[q])
		}
		if len(applies) == 0 {
			continue
		}
		slices.Sort(applies)
		setsName := false
		if u, err := quadlet.Parse(rel, unowned[rel]); err == nil {
			setsName = len(u.FindKey("ServiceName")) > 0
		}
		if setsName {
			errs = append(errs, quadlet.Issue{File: rel,
				Msg: "unmanaged drop-in sets ServiceName= for " + strings.Join(applies, ", ")})
			continue
		}
		warnings = append(warnings, quadlet.Issue{File: rel,
			Msg: "unmanaged drop-in applies to " + strings.Join(applies, ", ")})
	}
	return errs, warnings
}

// dropInKey identifies a drop-in the way quadlet does: same-named drop-ins in directories
// of the same name mask each other, wherever they are in the tree.
func dropInKey(f quadlet.File) string {
	return f.DropInDir + "/" + path.Base(f.Path)
}

// diffPaths returns the sorted paths added, modified or removed between old and newTree.
// With old unknown it returns nil.
func diffPaths(old, newTree quadlet.Tree) []string {
	if old == nil {
		return nil
	}
	set := map[string]bool{}
	for rel, data := range newTree {
		if od, ok := old[rel]; !ok || !bytes.Equal(od, data) {
			set[rel] = true
		}
	}
	for rel := range old {
		if _, ok := newTree[rel]; !ok {
			set[rel] = true
		}
	}
	return sortedKeys(set)
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func toSet(xs []string) map[string]bool {
	s := make(map[string]bool, len(xs))
	for _, x := range xs {
		s[x] = true
	}
	return s
}
