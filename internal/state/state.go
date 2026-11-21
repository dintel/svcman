// Package state persists the daemon's reconcile state in <state_dir>/state.json and
// formats it for `svcman status`.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dintel/svcman/internal/fsutil"
	"github.com/dintel/svcman/internal/reconcile"
)

// File is the state file's name inside state_dir.
const File = "state.json"

// State is the persisted outcome of the last reconcile runs.
type State struct {
	// LastAppliedSHA is the last commit whose apply completed.
	LastAppliedSHA string `json:"last_applied_sha,omitempty"`
	// RejectedSHA is a head commit that failed validation; it's skipped (drift correction
	// only) until the head moves, svcman's version changes or the daemon restarts.
	RejectedSHA string `json:"rejected_sha,omitempty"`
	// RejectedByVersion is the svcman version that rejected RejectedSHA.
	RejectedByVersion string `json:"rejected_by_version,omitempty"`
	// RejectedReason is why RejectedSHA was rejected.
	RejectedReason string `json:"rejected_reason,omitempty"`
	// PendingRestarts were planned by an apply that hasn't completed yet.
	PendingRestarts []string `json:"pending_restarts,omitempty"`
	// PendingStops were stopped, or about to be stopped, by an apply that hasn't completed
	// yet; those still in the target tree are restarted by the next apply.
	PendingStops []string `json:"pending_stops,omitempty"`
	// UnitErrors maps a unit to the error of its last start or restart.
	UnitErrors map[string]string `json:"unit_errors,omitempty"`
	// Warnings from the last plan, as display strings.
	Warnings        []string  `json:"warnings,omitempty"`
	LastAttemptTime time.Time `json:"last_attempt_time,omitzero"`
	LastSuccessTime time.Time `json:"last_success_time,omitzero"`
	LastError       string    `json:"last_error,omitempty"`
}

// Path returns the state file path inside stateDir.
func Path(stateDir string) string {
	return filepath.Join(stateDir, File)
}

// Load reads the state at path. A missing file (fresh host) gives an empty state.
func Load(path string) (*State, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path comes from the config
	if errors.Is(err, fs.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	s := &State{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	return s, nil
}

// Save writes the state to path atomically.
func (s *State) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	return fsutil.WriteFile(path, append(data, '\n'), 0o600, "")
}

// PlanState returns the part of the state that reconcile.MakePlan takes into account.
func (s *State) PlanState() reconcile.PlanState {
	return reconcile.PlanState{
		PendingRestarts: append([]string(nil), s.PendingRestarts...),
		PendingStops:    append([]string(nil), s.PendingStops...),
		FailedUnits:     slices.Sorted(maps.Keys(s.UnitErrors)),
	}
}

// Format writes s in a human-readable form; now is used for relative times.
func Format(w io.Writer, s *State, now time.Time) error {
	var b strings.Builder
	if s.LastAttemptTime.IsZero() && s.LastAppliedSHA == "" {
		b.WriteString("no reconcile has run yet\n")
		_, err := io.WriteString(w, b.String())
		return err
	}

	field := func(name, value string) { fmt.Fprintf(&b, "%-17s %s\n", name+":", value) }
	field("last applied", orNone(s.LastAppliedSHA))
	field("last attempt", fmtTime(s.LastAttemptTime, now))
	field("last success", fmtTime(s.LastSuccessTime, now))
	if s.LastError != "" {
		field("last error", s.LastError)
	}
	if s.RejectedSHA != "" {
		v := fmt.Sprintf("%s (by svcman %s)", s.RejectedSHA, orNone(s.RejectedByVersion))
		if s.RejectedReason != "" {
			v += ": " + s.RejectedReason
		}
		field("rejected", v)
	}
	if len(s.PendingRestarts) > 0 {
		field("pending restarts", strings.Join(s.PendingRestarts, " "))
	}
	if len(s.PendingStops) > 0 {
		field("pending stops", strings.Join(s.PendingStops, " "))
	}
	if len(s.UnitErrors) > 0 {
		fmt.Fprintf(&b, "unit errors (%d):\n", len(s.UnitErrors))
		for _, u := range slices.Sorted(maps.Keys(s.UnitErrors)) {
			fmt.Fprintf(&b, "  %s: %s\n", u, s.UnitErrors[u])
		}
	}
	if len(s.Warnings) > 0 {
		fmt.Fprintf(&b, "warnings (%d):\n", len(s.Warnings))
		for _, wr := range s.Warnings {
			fmt.Fprintf(&b, "  %s\n", wr)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func orNone(v string) string {
	if v == "" {
		return "none"
	}
	return v
}

func fmtTime(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	ago := now.Sub(t).Truncate(time.Second)
	if ago < 0 {
		ago = 0
	}
	return fmt.Sprintf("%s (%s ago)", t.Format(time.RFC3339), ago)
}
