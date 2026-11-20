// Package quadlet classifies, parses and validates the restricted quadlet subset svcman
// supports, and resolves the systemd service names quadlet generates.
package quadlet

import (
	"fmt"
	"path"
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

func (k Kind) String() string {
	switch k {
	case KindQuadlet:
		return "quadlet"
	case KindUnitDropIn:
		return "unit drop-in"
	case KindPrefixDropIn:
		return "prefix drop-in"
	case KindTypeDropIn:
		return "type drop-in"
	case KindMarker:
		return "marker"
	default:
		return "support"
	}
}

// Types lists the supported quadlet file types (extensions without the dot).
var Types = []string{"container", "volume", "network", "pod", "kube", "build", "image", "artifact"}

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
// only in the base file's type section.
func unitName(f File, u *Unit) string {
	if u != nil {
		if e, ok := u.Lookup(typeInfo[f.Type].section, "ServiceName"); ok && e.Value != "" {
			return e.Value + ".service"
		}
	}
	return DefaultUnitName(f.Type, f.Name)
}

// UnitNames returns the generated service name of every quadlet file in the tree, keyed by
// path. Files that fail to parse get their default name.
func UnitNames(tree Tree) map[string]string {
	return Validate(tree).Units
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
	seen := map[string]bool{}
	var res []string
	for _, u := range r.Units {
		if !seen[u] {
			seen[u] = true
			res = append(res, u)
		}
	}
	sort.Strings(res)
	return res
}

// Validate classifies and parses the tree, resolves unit names and checks the supported
// quadlet subset. Every violation is reported; nothing stops at the first error.
func Validate(tree Tree) *Report {
	r := &Report{Files: map[string]File{}, Units: map[string]string{}}
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	errf := func(file string, line int, format string, args ...any) {
		r.Errors = append(r.Errors, Issue{File: file, Line: line, Msg: fmt.Sprintf(format, args...)})
	}

	var quadlets, dropIns []File
	baseFiles := map[string]string{}  // base filename -> first path
	dropInKeys := map[string]string{} // dropin dir name + "/" + conf name -> first path
	for _, p := range paths {
		f := Classify(p)
		r.Files[p] = f
		switch {
		case f.Kind == KindQuadlet:
			quadlets = append(quadlets, f)
		case f.IsDropIn():
			dropIns = append(dropIns, f)
		default:
			continue
		}

		var u *Unit
		parsed, err := Parse(p, tree[p])
		if err != nil {
			if pe, ok := err.(*ParseError); ok {
				errf(p, pe.Line, "%s", pe.Msg)
			} else {
				errf(p, 0, "%v", err)
			}
		} else {
			u = parsed
		}

		if f.Kind == KindQuadlet {
			base := path.Base(p)
			if strings.Contains(base, "@") {
				errf(p, 0, "templates (@) are not supported")
			}
			if first, ok := baseFiles[base]; ok {
				errf(p, 0, "duplicate base filename %q, also at %s (quadlet would drop one)", base, first)
			} else {
				baseFiles[base] = p
			}
			if u != nil && !u.HasSection(typeInfo[f.Type].section) {
				errf(p, 0, "missing [%s] section", typeInfo[f.Type].section)
			}
			r.Units[p] = unitName(f, u)
			continue
		}

		// drop-in
		if strings.Contains(f.DropInDir, "@") {
			errf(p, 0, "templates (@) are not supported in drop-in directory %q", f.DropInDir)
		}
		key := f.DropInDir + "/" + path.Base(p)
		if first, ok := dropInKeys[key]; ok {
			errf(p, 0, "duplicate drop-in %s, also at %s (quadlet would mask one)", key, first)
		} else {
			dropInKeys[key] = p
		}
		if u != nil {
			for _, e := range u.FindKey("ServiceName") {
				errf(p, e.Line, "ServiceName= is not allowed in drop-ins")
			}
		}
	}

	// per-unit drop-ins need a matching base file; prefix drop-ins should match something
	for _, d := range dropIns {
		switch d.Kind {
		case KindUnitDropIn:
			if _, ok := baseFiles[d.Name+"."+d.Type]; !ok {
				errf(d.Path, 0, "drop-in has no matching %s.%s", d.Name, d.Type)
			}
		case KindPrefixDropIn:
			matched := false
			for _, q := range quadlets {
				if d.AppliesTo(q.Type, q.Name) {
					matched = true
					break
				}
			}
			if !matched {
				r.Warnings = append(r.Warnings, Issue{File: d.Path,
					Msg: fmt.Sprintf("prefix drop-in %s matches no %s file", d.DropInDir, d.Type)})
			}
		}
	}

	// unit name collisions
	byUnit := map[string]string{}
	for _, q := range quadlets {
		name := r.Units[q.Path]
		if first, ok := byUnit[name]; ok {
			errf(q.Path, 0, "unit name %s is also generated by %s", name, first)
		} else {
			byUnit[name] = q.Path
		}
	}

	sortIssues(r.Errors)
	sortIssues(r.Warnings)
	return r
}

func sortIssues(is []Issue) {
	sort.SliceStable(is, func(a, b int) bool {
		if is[a].File != is[b].File {
			return is[a].File < is[b].File
		}
		return is[a].Line < is[b].Line
	})
}
