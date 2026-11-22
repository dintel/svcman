package state

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sample() *State {
	return &State{
		LastAppliedSHA:    "abc1234",
		RejectedSHA:       "def5678",
		RejectedByVersion: "v1.2.0",
		RejectedReason:    "bad quadlet",
		PendingRestarts:   []string{"a.service", "b.service"},
		PendingStops:      []string{"d.service"},
		UnitErrors:        map[string]string{"z.service": "start failed", "c.service": "timeout"},
		Warnings:          []string{"app/x.conf: unowned drop-in applies to a.service"},
		LastAttemptTime:   time.Date(2026, 11, 20, 10, 5, 0, 0, time.UTC),
		LastSuccessTime:   time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		LastError:         "rejected def5678: bad quadlet",
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	p := Path(t.TempDir())
	want := sample()
	if err := want.Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip:\n got %+v\nwant %+v", got, want)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}

	// overwrite with an empty state; no temp files left behind
	if err := (&State{}).Save(p); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "{}" {
		t.Errorf("empty state encodes as %q, want {}", data)
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("state dir has %d entries, want only %s", len(entries), File)
	}
}

func TestLoadMissingFile(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), File))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s, &State{}) {
		t.Errorf("missing file gave %+v, want empty state", s)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, File)
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), "parse state") {
		t.Errorf("corrupt file: err = %v", err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "read state") {
		t.Errorf("directory: err = %v", err)
	}
}

func TestSaveError(t *testing.T) {
	if err := sample().Save(filepath.Join(t.TempDir(), "missing", File)); err == nil {
		t.Error("save into a missing directory succeeded")
	}
}

func TestPlanState(t *testing.T) {
	ps := sample().PlanState()
	if !reflect.DeepEqual(ps.PendingRestarts, []string{"a.service", "b.service"}) {
		t.Errorf("pending = %v", ps.PendingRestarts)
	}
	if !reflect.DeepEqual(ps.PendingStops, []string{"d.service"}) {
		t.Errorf("pending stops = %v", ps.PendingStops)
	}
	if !reflect.DeepEqual(ps.FailedUnits, []string{"c.service", "z.service"}) {
		t.Errorf("failed = %v", ps.FailedUnits)
	}
}

func TestFormat(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 6, 30, 0, time.UTC)
	tests := []struct {
		name string
		st   *State
		want string
	}{
		{name: "fresh host", st: &State{}, want: "no reconcile has run yet\n"},
		{name: "full", st: sample(), want: `last applied:     abc1234
last attempt:     2026-11-20T10:05:00Z (1m30s ago)
last success:     2026-11-20T10:00:00Z (6m30s ago)
last error:       rejected def5678: bad quadlet
rejected:         def5678 (by svcman v1.2.0): bad quadlet
pending restarts: a.service b.service
pending stops:    d.service
unit errors (2):
  c.service: timeout
  z.service: start failed
warnings (1):
  app/x.conf: unowned drop-in applies to a.service
`},
		{name: "attempted, never succeeded", st: &State{
			LastAttemptTime: time.Date(2026, 11, 20, 10, 6, 0, 0, time.UTC),
			LastError:       "fetch: connection refused",
		}, want: `last applied:     none
last attempt:     2026-11-20T10:06:00Z (30s ago)
last success:     never
last error:       fetch: connection refused
`},
		{name: "healthy", st: &State{
			LastAppliedSHA:  "abc1234",
			LastAttemptTime: now.Add(time.Minute), // clock skew clamps to 0s
			LastSuccessTime: now.Add(time.Minute),
		}, want: `last applied:     abc1234
last attempt:     2026-11-20T10:07:30Z (0s ago)
last success:     2026-11-20T10:07:30Z (0s ago)
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			if err := Format(&b, tt.st, now); err != nil {
				t.Fatal(err)
			}
			if b.String() != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", b.String(), tt.want)
			}
		})
	}
}
