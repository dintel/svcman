package quadlet

import (
	"errors"
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Section
	}{
		{name: "empty", in: "", want: nil},
		{
			name: "basic",
			in:   "[Unit]\nDescription=web\n\n[Container]\nImage=nginx:1\n",
			want: []Section{
				{Name: "Unit", Line: 1, Entries: []Entry{{Key: "Description", Value: "web", Line: 2}}},
				{Name: "Container", Line: 4, Entries: []Entry{{Key: "Image", Value: "nginx:1", Line: 5}}},
			},
		},
		{
			name: "comments and whitespace",
			in:   "# top\n; also\n[Container]\n  # indented comment\n Image = nginx \nExec=a=b\r\n",
			want: []Section{{Name: "Container", Line: 3, Entries: []Entry{
				{Key: "Image", Value: "nginx", Line: 5},
				{Key: "Exec", Value: "a=b", Line: 6},
			}}},
		},
		{
			name: "repeated keys",
			in:   "[Container]\nVolume=a:/a\nVolume=b:/b\n",
			want: []Section{{Name: "Container", Line: 1, Entries: []Entry{
				{Key: "Volume", Value: "a:/a", Line: 2},
				{Key: "Volume", Value: "b:/b", Line: 3},
			}}},
		},
		{
			name: "continuation",
			in:   "[Container]\nExec=sh -c \\\n  'echo hi' \\\n  more\nImage=x\n",
			want: []Section{{Name: "Container", Line: 1, Entries: []Entry{
				{Key: "Exec", Value: "sh -c  'echo hi'  more", Line: 2, Continued: true},
				{Key: "Image", Value: "x", Line: 5},
			}}},
		},
		{
			name: "continuation skips comments",
			in:   "[Container]\nExec=a \\\n# comment\nb\n",
			want: []Section{{Name: "Container", Line: 1, Entries: []Entry{
				{Key: "Exec", Value: "a  b", Line: 2, Continued: true},
			}}},
		},
		{
			name: "continuation at eof",
			in:   "[Container]\nExec=a \\",
			want: []Section{{Name: "Container", Line: 1, Entries: []Entry{{Key: "Exec", Value: "a", Line: 2, Continued: true}}}},
		},
		{
			name: "empty value",
			in:   "[Container]\nEnvironment=\n",
			want: []Section{{Name: "Container", Line: 1, Entries: []Entry{{Key: "Environment", Value: "", Line: 2}}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := Parse("f.container", []byte(tt.in))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !reflect.DeepEqual(u.Sections, tt.want) {
				t.Errorf("sections:\n got %+v\nwant %+v", u.Sections, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"outside section", "Image=x\n", "f.container:1: assignment outside of any section"},
		{"no equals", "[Container]\n\nImage\n", `f.container:3: expected Key=Value, got "Image"`},
		{"empty key", "[Container]\n=x\n", "f.container:2: empty key"},
		{"unclosed header", "[Container\n", `f.container:1: invalid section header "[Container"`},
		{"empty header", "[]\n", `f.container:1: invalid section header "[]"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse("f.container", []byte(tt.in))
			if err == nil {
				t.Fatal("expected error")
			}
			if _, ok := errors.AsType[*ParseError](err); !ok {
				t.Fatalf("not a ParseError: %T", err)
			}
			if err.Error() != tt.want {
				t.Errorf("got %q, want %q", err.Error(), tt.want)
			}
		})
	}
}

func TestLookup(t *testing.T) {
	u, err := Parse("f", []byte("[Container]\nImage=a\n[Service]\nImage=s\n[Container]\nImage=b\n"))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := u.Lookup("Container", "Image")
	if !ok || e.Value != "b" || e.Line != 6 {
		t.Errorf("Lookup = %+v %v", e, ok)
	}
	if _, ok := u.Lookup("Container", "Missing"); ok {
		t.Error("unexpected key")
	}
	if got := len(u.FindKey("Image")); got != 3 {
		t.Errorf("FindKey = %d entries", got)
	}
}
