package systemd

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
)

// ErrFakeClosed is returned by a Fake's calls after Close.
var ErrFakeClosed = errors.New("systemd fake: connection closed")

// Operation names recorded by Fake.
const (
	OpReload         = "reload"
	OpStop           = "stop"
	OpStartOrRestart = "start-or-restart"
)

// Call is one recorded Fake call.
type Call struct {
	Op         string
	Units      []string // Stop: the stopped units; StartOrRestart: the started units
	Restart    []string // StartOrRestart only
	TryRestart []string // StartOrRestart only
}

// Fake is an in-memory Manager that records calls in order and keeps a minimal model of
// unit state: a unit is active after a successful start or restart and inactive after a
// successful stop. Starting an active unit is a no-op, as in systemd, so a unit runs the
// config of the last Reload only if it was (re)started after it (see Current).
//
// UnitErrors maps a unit name to the error any Stop/StartOrRestart touching that
// unit reports for it. ReloadErr is returned by Reload. CancelOn names an
// operation (OpReload, OpStop, OpStartOrRestart) that is recorded and then fails
// with context.Canceled as a call-level error, simulating a shutdown mid-wait.
// A Fake also returns ctx.Err() when called with an already cancelled context, and
// ErrFakeClosed for any call after Close (a closed D-Bus connection fails too).
type Fake struct {
	mu         sync.Mutex
	UnitErrors map[string]error
	ReloadErr  error
	CancelOn   string
	calls      []Call
	closed     bool
	reloads    int            // number of successful reloads
	active     map[string]int // active unit -> value of reloads when it was last (re)started
}

// NewFake returns an empty Fake.
func NewFake() *Fake { return &Fake{UnitErrors: map[string]error{}, active: map[string]int{}} }

// Reload records a reload.
func (f *Fake) Reload(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx); err != nil {
		return err
	}
	f.calls = append(f.calls, Call{Op: OpReload})
	if f.CancelOn == OpReload {
		return context.Canceled
	}
	if f.ReloadErr != nil {
		return f.ReloadErr
	}
	f.reloads++
	return nil
}

// Stop records a stop of units.
func (f *Fake) Stop(ctx context.Context, units []string) (map[string]error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx); err != nil {
		return map[string]error{}, err
	}
	f.calls = append(f.calls, Call{Op: OpStop, Units: slices.Clone(units)})
	if f.CancelOn == OpStop {
		return map[string]error{}, context.Canceled
	}
	failed := f.unitErrors(units)
	for _, u := range units {
		if _, bad := failed[u]; !bad {
			delete(f.active, u)
		}
	}
	return failed, nil
}

// StartOrRestart records a start of start, a restart of restart and a try-restart of
// tryRestart (a restart only of units that are active).
func (f *Fake) StartOrRestart(ctx context.Context, start, restart, tryRestart []string) (map[string]error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx); err != nil {
		return map[string]error{}, err
	}
	f.calls = append(f.calls, Call{Op: OpStartOrRestart, Units: slices.Clone(start), Restart: slices.Clone(restart),
		TryRestart: slices.Clone(tryRestart)})
	if f.CancelOn == OpStartOrRestart {
		return map[string]error{}, context.Canceled
	}
	failed := f.unitErrors(slices.Concat(start, restart, tryRestart))
	for _, u := range start {
		if _, bad := failed[u]; !bad {
			if _, running := f.active[u]; !running { // starting an active unit is a no-op
				f.active[u] = f.reloads
			}
		}
	}
	for _, u := range restart {
		if _, bad := failed[u]; !bad {
			f.active[u] = f.reloads
		}
	}
	for _, u := range tryRestart {
		if _, bad := failed[u]; !bad {
			if _, running := f.active[u]; running { // try-restart leaves a stopped unit stopped
				f.active[u] = f.reloads
			}
		}
	}
	return failed, nil
}

// Active reports whether unit is running.
func (f *Fake) Active(unit string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.active[unit]
	return ok
}

// Current reports whether unit is running and was (re)started after the last successful
// Reload, i.e. runs the current config.
func (f *Fake) Current(unit string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	gen, ok := f.active[unit]
	return ok && gen == f.reloads
}

// ActiveUnits returns the sorted running units.
func (f *Fake) ActiveUnits() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.active))
}

// Close marks the Fake closed.
func (f *Fake) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

// Calls returns a copy of the recorded calls in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Reset clears the recorded calls. Unit state is kept.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// Closed reports whether Close was called.
func (f *Fake) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// check returns the call-level error of a call made now; f.mu must be held.
func (f *Fake) check(ctx context.Context) error {
	if f.closed {
		return ErrFakeClosed
	}
	return ctx.Err()
}

func (f *Fake) unitErrors(units []string) map[string]error {
	res := map[string]error{}
	for _, u := range units {
		if err, ok := f.UnitErrors[u]; ok && err != nil {
			res[u] = err
		}
	}
	return res
}

var (
	_ Manager = (*Fake)(nil)
	_ Manager = (*DBus)(nil)
)
