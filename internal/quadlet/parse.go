package quadlet

import (
	"bytes"
	"fmt"
	"strings"
)

// ParseError is a syntax error in a unit file.
type ParseError struct {
	File string
	Line int
	Msg  string
}

func (e *ParseError) Error() string { return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Msg) }

// Entry is a single Key=Value assignment.
type Entry struct {
	Key   string
	Value string
	Line  int // line the assignment starts on
	// Continued is set when the assignment spans lines joined by a trailing backslash.
	Continued bool
}

// Section is a [Name] section with its entries in file order. Repeated keys are kept.
type Section struct {
	Name    string
	Line    int
	Entries []Entry
}

// Unit is a parsed systemd-style unit file.
type Unit struct {
	Sections []Section
}

// HasSection reports whether a section with the given name exists.
func (u *Unit) HasSection(name string) bool {
	for _, s := range u.Sections {
		if s.Name == name {
			return true
		}
	}
	return false
}

// Lookup returns the last value of key in the named section(s), as systemd does for
// single-valued keys.
func (u *Unit) Lookup(section, key string) (Entry, bool) {
	var res Entry
	found := false
	for _, s := range u.Sections {
		if s.Name != section {
			continue
		}
		for _, e := range s.Entries {
			if e.Key == key {
				res, found = e, true
			}
		}
	}
	return res, found
}

// Entries returns every entry with the given key in the named section(s), in file order.
func (u *Unit) Entries(section, key string) []Entry {
	var res []Entry
	for _, s := range u.Sections {
		if s.Name != section {
			continue
		}
		for _, e := range s.Entries {
			if e.Key == key {
				res = append(res, e)
			}
		}
	}
	return res
}

// FindKey returns every entry with the given key in any section.
func (u *Unit) FindKey(key string) []Entry {
	var res []Entry
	for _, s := range u.Sections {
		for _, e := range s.Entries {
			if e.Key == key {
				res = append(res, e)
			}
		}
	}
	return res
}

// Parse parses systemd unit syntax: [Section] headers, Key=Value lines, comments starting
// with '#' or ';', and line continuation with a trailing backslash. Comment lines inside a
// continuation are skipped, as systemd does. file is used only in error messages.
func Parse(file string, data []byte) (*Unit, error) {
	u := &Unit{}
	lines := bytes.Split(data, []byte("\n"))
	var cur *Section
	for i := 0; i < len(lines); i++ {
		lineNo := i + 1
		line := strings.TrimSpace(strings.TrimSuffix(string(lines[i]), "\r"))
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}

		if line[0] == '[' {
			if !strings.HasSuffix(line, "]") {
				return nil, &ParseError{File: file, Line: lineNo, Msg: "invalid section header " + quote(line)}
			}
			name := line[1 : len(line)-1]
			if name == "" || strings.ContainsAny(name, "[]") {
				return nil, &ParseError{File: file, Line: lineNo, Msg: "invalid section header " + quote(line)}
			}
			u.Sections = append(u.Sections, Section{Name: name, Line: lineNo})
			cur = &u.Sections[len(u.Sections)-1]
			continue
		}

		// join continuation lines
		continued := strings.HasSuffix(line, "\\")
		for strings.HasSuffix(line, "\\") {
			line = strings.TrimSuffix(line, "\\")
			next, ok := nextContinuation(lines, &i)
			if !ok {
				break
			}
			line += " " + next
		}

		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok {
			return nil, &ParseError{File: file, Line: lineNo, Msg: "expected Key=Value, got " + quote(line)}
		}
		if key == "" {
			return nil, &ParseError{File: file, Line: lineNo, Msg: "empty key"}
		}
		if cur == nil {
			return nil, &ParseError{File: file, Line: lineNo, Msg: "assignment outside of any section"}
		}
		cur.Entries = append(cur.Entries, Entry{Key: key, Value: strings.TrimSpace(value), Line: lineNo,
			Continued: continued})
	}
	return u, nil
}

// nextContinuation advances *i to the next non-comment line and returns it trimmed.
// It returns false at the end of input.
func nextContinuation(lines [][]byte, i *int) (string, bool) {
	for *i+1 < len(lines) {
		*i++
		l := strings.TrimSpace(strings.TrimSuffix(string(lines[*i]), "\r"))
		if l != "" && (l[0] == '#' || l[0] == ';') {
			continue
		}
		return l, true
	}
	return "", false
}

func quote(s string) string {
	const maxLen = 40
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return fmt.Sprintf("%q", s)
}
