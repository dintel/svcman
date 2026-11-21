// Package quadlet classifies, parses and validates the restricted quadlet subset svcman
// supports, and resolves the systemd service names quadlet generates.
package quadlet

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
)

// Tree maps slash-separated paths, relative to the managed directory, to file contents.
type Tree map[string][]byte

// AllowEmptyMarker is the file at the tree root that permits a tree without units.
const AllowEmptyMarker = ".svcman-allow-empty"

// Kind is the class of a file in the managed tree.
type Kind int

// file classes
const (
	KindSupport      Kind = iota // anything else: kube YAML, Containerfiles, configs
	KindQuadlet                  // foo.container
	KindUnitDropIn               // foo.container.d/*.conf
	KindPrefixDropIn             // foo-.container.d/*.conf
	KindTypeDropIn               // container.d/*.conf
	KindMarker                   // .svcman-allow-empty at the root
)

// unit name suffix and type section name per type
var typeInfo = map[string]struct{ suffix, section string }{
	"container": {"", "Container"},
	"kube":      {"", "Kube"},
	"volume":    {"-volume", "Volume"},
	"network":   {"-network", "Network"},
	"pod":       {"-pod", "Pod"},
	"build":     {"-build", "Build"},
	"image":     {"-image", "Image"},
	"artifact":  {"-artifact", "Artifact"},
}

// IsType reports whether t is a supported quadlet type.
func IsType(t string) bool {
	_, ok := typeInfo[t]
	return ok
}

// File is the classification of one path.
type File struct {
	Path string
	Kind Kind
	// Type is the quadlet type for quadlet files and drop-ins, e.g. "container".
	Type string
	// Name is the base name without extension for quadlet files and unit drop-ins ("foo"),
	// the prefix including its trailing dash for prefix drop-ins ("foo-"), and empty otherwise.
	Name string
	// DropInDir is the drop-in directory's own name for drop-ins, e.g. "foo.container.d".
	DropInDir string
}

// Classify determines the class of a single path.
func Classify(p string) File {
	f := File{Path: p, Kind: KindSupport}
	dir, base := path.Split(p)
	dir = strings.TrimSuffix(dir, "/")

	if dir == "" && base == AllowEmptyMarker {
		f.Kind = KindMarker
		return f
	}

	if ext := path.Ext(base); ext != "" && IsType(ext[1:]) && len(base) > len(ext) {
		f.Kind, f.Type, f.Name = KindQuadlet, ext[1:], strings.TrimSuffix(base, ext)
		return f
	}

	if !strings.HasSuffix(base, ".conf") || dir == "" {
		return f
	}
	dname := path.Base(dir)
	stem, ok := strings.CutSuffix(dname, ".d")
	if !ok {
		return f
	}
	if IsType(stem) {
		f.Kind, f.Type, f.DropInDir = KindTypeDropIn, stem, dname
		return f
	}
	ext := path.Ext(stem)
	if ext == "" || !IsType(ext[1:]) || len(stem) == len(ext) {
		return f
	}
	name := strings.TrimSuffix(stem, ext)
	f.Type, f.Name, f.DropInDir = ext[1:], name, dname
	if strings.HasSuffix(name, "-") {
		f.Kind = KindPrefixDropIn
	} else {
		f.Kind = KindUnitDropIn
	}
	return f
}

// IsDropIn reports whether the file is any kind of drop-in.
func (f File) IsDropIn() bool {
	return f.Kind == KindUnitDropIn || f.Kind == KindPrefixDropIn || f.Kind == KindTypeDropIn
}

// AppliesTo reports whether a drop-in applies to a quadlet file with the given type and base
// name. Prefix matching uses the base filename, not the resolved ServiceName=.
func (f File) AppliesTo(typ, name string) bool {
	if !f.IsDropIn() || f.Type != typ {
		return false
	}
	switch f.Kind {
	case KindUnitDropIn:
		return f.Name == name
	case KindPrefixDropIn:
		return len(name) > len(f.Name) && strings.HasPrefix(name, f.Name)
	default:
		return true
	}
}

// Issue is a validation error or warning. Line is 0 when not tied to a line.
type Issue struct {
	File string
	Line int
	Msg  string
}

func (i Issue) String() string {
	if i.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", i.File, i.Line, i.Msg)
	}
	return fmt.Sprintf("%s: %s", i.File, i.Msg)
}

// DefaultUnitName returns the service name quadlet generates for a quadlet file of the
// given type and base name, without ServiceName=.
func DefaultUnitName(typ, name string) string {
	return name + typeInfo[typ].suffix + ".service"
}

// unitName resolves the service name of a parsed quadlet file. ServiceName= is honoured
// only in the base file's type section; the last value wins, as in quadlet, which appends
// ".service" to it as it is. checkServiceName rejects the values this prediction can't
// follow (quoting, escapes, continuation lines, an empty value).
func unitName(f File, u *Unit) string {
	if u != nil {
		if e, ok := u.Lookup(typeInfo[f.Type].section, "ServiceName"); ok {
			return e.Value + ".service"
		}
	}
	return DefaultUnitName(f.Type, f.Name)
}

// isPlainUnitName reports whether s is a non-empty unit name prefix made only of ASCII
// letters, digits and ":_.-". That excludes "@" (templates), quotes, escapes, whitespace
// and "/".
func isPlainUnitName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.ContainsRune(":_.-", c):
		default:
			return false
		}
	}
	return true
}

// Report is the result of validating a tree.
type Report struct {
	Files    map[string]File   // classification of every path
	Units    map[string]string // quadlet file path -> service name
	Errors   []Issue
	Warnings []Issue
}

// UnitList returns the sorted, de-duplicated set of unit names.
func (r *Report) UnitList() []string {
	return slices.Compact(slices.Sorted(maps.Values(r.Units)))
}

// DropInTargets returns the sorted paths of the report's quadlet files that drop-in f
// applies to.
func (r *Report) DropInTargets(f File) []string {
	var targets []string
	for p := range r.Units {
		if q := r.Files[p]; f.AppliesTo(q.Type, q.Name) {
			targets = append(targets, p)
		}
	}
	slices.Sort(targets)
	return targets
}

// Validate classifies and parses the tree, resolves unit names and checks the supported
// quadlet subset. Every violation is reported; nothing stops at the first error.
func Validate(tree Tree) *Report {
	v := &validator{
		r:          &Report{Files: map[string]File{}, Units: map[string]string{}},
		baseFiles:  map[string]string{},
		dropInKeys: map[string]string{},
	}
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		v.checkFile(p, tree[p])
	}
	v.checkDropInTargets()
	v.checkUnitCollisions()
	SortIssues(v.r.Errors)
	SortIssues(v.r.Warnings)
	return v.r
}

// validator holds the state Validate builds up across files.
type validator struct {
	r          *Report
	quadlets   []File
	dropIns    []File
	baseFiles  map[string]string // base filename -> first path
	dropInKeys map[string]string // dropin dir name + "/" + conf name -> first path
}

func (v *validator) errf(file string, line int, format string, args ...any) {
	v.r.Errors = append(v.r.Errors, Issue{File: file, Line: line, Msg: fmt.Sprintf(format, args...)})
}

// RootlessDir is the top-level directory of /etc/containers/systemd that podman reads
// for rootless users' quadlets (users/ and users/$UID); root's generator ignores it.
const RootlessDir = "users"

// checkFile classifies p and runs the checks that need only p itself and the files before it.
func (v *validator) checkFile(p string, data []byte) {
	f := Classify(p)
	v.r.Files[p] = f
	if strings.HasPrefix(p, RootlessDir+"/") {
		v.errf(p, 0, "the top-level %s/ directory is podman's rootless quadlet search path; svcman manages root's units only",
			RootlessDir)
		return
	}
	switch {
	case f.Kind == KindQuadlet:
		v.quadlets = append(v.quadlets, f)
	case f.IsDropIn():
		v.dropIns = append(v.dropIns, f)
	default:
		return
	}

	u, err := Parse(p, data)
	if err != nil {
		if pe, ok := errors.AsType[*ParseError](err); ok {
			v.errf(p, pe.Line, "%s", pe.Msg)
		} else {
			v.errf(p, 0, "%v", err)
		}
		u = nil
	}
	if f.Kind == KindQuadlet {
		v.checkQuadlet(f, u)
		return
	}
	v.checkDropIn(f, u)
}

// checkQuadlet checks a quadlet file and records its unit name. u is nil if it didn't parse.
func (v *validator) checkQuadlet(f File, u *Unit) {
	base := path.Base(f.Path)
	if strings.Contains(base, "@") {
		v.errf(f.Path, 0, "templates (@) are not supported")
	}
	if first, ok := v.baseFiles[base]; ok {
		v.errf(f.Path, 0, "duplicate base filename %q, also at %s (quadlet would drop one)", base, first)
	} else {
		v.baseFiles[base] = f.Path
	}
	if u != nil && !u.HasSection(typeInfo[f.Type].section) {
		v.errf(f.Path, 0, "missing [%s] section", typeInfo[f.Type].section)
	}
	if u != nil {
		v.checkServiceName(f, u)
	}
	v.r.Units[f.Path] = unitName(f, u)
}

// checkServiceName rejects ServiceName= values whose unit name svcman can't predict
// exactly the way quadlet computes it.
func (v *validator) checkServiceName(f File, u *Unit) {
	for _, e := range u.Entries(typeInfo[f.Type].section, "ServiceName") {
		switch {
		case e.Continued:
			v.errf(f.Path, e.Line, "ServiceName= must not span continuation lines")
		case e.Value == "":
			v.errf(f.Path, e.Line, "ServiceName= must not be empty")
		case strings.Contains(e.Value, "@"):
			v.errf(f.Path, e.Line, "templates (@) are not supported in ServiceName=")
		case !isPlainUnitName(e.Value):
			v.errf(f.Path, e.Line, "ServiceName=%s must contain only letters, digits and \":_.-\" (no quotes, escapes or spaces)",
				quote(e.Value))
		}
	}
}

// checkDropIn checks a drop-in on its own. u is nil if it didn't parse.
func (v *validator) checkDropIn(f File, u *Unit) {
	if strings.Contains(f.DropInDir, "@") {
		v.errf(f.Path, 0, "templates (@) are not supported in drop-in directory %q", f.DropInDir)
	}
	key := f.DropInDir + "/" + path.Base(f.Path)
	if first, ok := v.dropInKeys[key]; ok {
		v.errf(f.Path, 0, "duplicate drop-in %s, also at %s (quadlet would mask one)", key, first)
	} else {
		v.dropInKeys[key] = f.Path
	}
	if u != nil {
		for _, e := range u.FindKey("ServiceName") {
			v.errf(f.Path, e.Line, "ServiceName= is not allowed in drop-ins")
		}
	}
}

// checkDropInTargets requires a matching base file for per-unit drop-ins and warns about
// prefix drop-ins that match nothing.
func (v *validator) checkDropInTargets() {
	for _, d := range v.dropIns {
		switch d.Kind {
		case KindUnitDropIn:
			if _, ok := v.baseFiles[d.Name+"."+d.Type]; !ok {
				v.errf(d.Path, 0, "drop-in has no matching %s.%s", d.Name, d.Type)
			}
		case KindPrefixDropIn:
			if len(v.r.DropInTargets(d)) == 0 {
				v.r.Warnings = append(v.r.Warnings, Issue{File: d.Path,
					Msg: fmt.Sprintf("prefix drop-in %s matches no %s file", d.DropInDir, d.Type)})
			}
		}
	}
}

// checkUnitCollisions reports quadlet files that generate the same unit name.
func (v *validator) checkUnitCollisions() {
	byUnit := map[string]string{}
	for _, q := range v.quadlets {
		name := v.r.Units[q.Path]
		if first, ok := byUnit[name]; ok {
			v.errf(q.Path, 0, "unit name %s is also generated by %s", name, first)
		} else {
			byUnit[name] = q.Path
		}
	}
}

// SortIssues sorts issues by file, then line, keeping the order of equal ones.
func SortIssues(is []Issue) {
	sort.SliceStable(is, func(a, b int) bool {
		if is[a].File != is[b].File {
			return is[a].File < is[b].File
		}
		return is[a].Line < is[b].Line
	})
}
