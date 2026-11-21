// Package systemd controls systemd units. Manager is the interface the reconcile
// engine uses; DBus implements it over the system bus and Fake is an in-memory
// implementation for tests.
package systemd

import (
	"context"
	"errors"
	"fmt"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

// Manager reloads systemd and stops, starts or restarts units.
//
// Stop and StartOrRestart return per-unit failures in the map and a call-level
// failure (a D-Bus transport error or ctx cancellation) as the second value.
// Cancellation is never reported as a per-unit error.
type Manager interface {
	Reload(ctx context.Context) error
	Stop(ctx context.Context, units []string) (map[string]error, error)
	StartOrRestart(ctx context.Context, start, restart []string) (map[string]error, error)
	Close()
}

const (
	jobMode       = "replace"
	jobResultDone = "done"
	errNoSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
)

// DBus is a Manager backed by a system bus connection.
type DBus struct {
	conn *sddbus.Conn
}

// NewDBus connects to the system bus. The connection isn't bound to a context: godbus
// closes a context-bound connection as soon as the context is done, which on SIGTERM
// would cut it before the webhook server and the worker are stopped. Close closes it.
func NewDBus() (*DBus, error) {
	conn, err := sddbus.NewSystemConnectionContext(context.Background())
	if err != nil {
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	return &DBus{conn: conn}, nil
}

// Reload runs daemon-reload, which regenerates the quadlet units.
func (d *DBus) Reload(ctx context.Context) error {
	if err := d.conn.ReloadContext(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("daemon-reload: %w", err)
	}
	return nil
}

// Stop stops units. A unit that is not loaded counts as stopped.
func (d *DBus) Stop(ctx context.Context, units []string) (map[string]error, error) {
	return d.run(ctx, []job{{units: units, submit: d.conn.StopUnitContext, ignoreNoSuchUnit: true}})
}

// StartOrRestart starts the units in start and restarts the units in restart.
func (d *DBus) StartOrRestart(ctx context.Context, start, restart []string) (map[string]error, error) {
	return d.run(ctx, []job{
		{units: start, submit: d.conn.StartUnitContext},
		{units: restart, submit: d.conn.RestartUnitContext},
	})
}

// Close closes the D-Bus connection.
func (d *DBus) Close() { d.conn.Close() }

type submitFunc func(ctx context.Context, name, mode string, ch chan<- string) (int, error)

type job struct {
	units            []string
	submit           submitFunc
	ignoreNoSuchUnit bool
}

type pending struct {
	unit string
	ch   chan string
}

// run submits every job first and then waits for all of them. There is no
// svcman-side timeout: systemd's own job timeouts apply.
func (d *DBus) run(ctx context.Context, jobs []job) (map[string]error, error) {
	failed := map[string]error{}
	var waits []pending
	for _, j := range jobs {
		for _, unit := range j.units {
			ch := make(chan string, 1)
			if _, err := j.submit(ctx, unit, jobMode, ch); err != nil {
				if ctx.Err() != nil {
					return failed, ctx.Err()
				}
				if j.ignoreNoSuchUnit && dbusErrorName(err) == errNoSuchUnit {
					continue
				}
				if dbusErrorName(err) == "" {
					return failed, fmt.Errorf("submit job for %s: %w", unit, err)
				}
				failed[unit] = err
				continue
			}
			waits = append(waits, pending{unit: unit, ch: ch})
		}
	}
	for _, w := range waits {
		select {
		case <-ctx.Done():
			return failed, ctx.Err()
		case res := <-w.ch:
			if res != jobResultDone {
				failed[w.unit] = fmt.Errorf("job for %s finished with result %q", w.unit, res)
			}
		}
	}
	return failed, nil
}

// dbusErrorName returns the D-Bus error name of err, or "" if err is not an error
// reply from the bus (e.g. a transport failure).
func dbusErrorName(err error) string {
	var v godbus.Error
	if errors.As(err, &v) {
		return v.Name
	}
	var p *godbus.Error
	if errors.As(err, &p) && p != nil {
		return p.Name
	}
	return ""
}
