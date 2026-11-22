// Package systemd controls systemd units. Manager is the interface the reconcile
// engine uses; DBus implements it over the system bus and Fake is an in-memory
// implementation for tests.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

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
	// StartOrRestart starts start, restarts restart, and restarts tryRestart only if they
	// are running (systemd's try-restart: a stopped unit stays stopped).
	StartOrRestart(ctx context.Context, start, restart, tryRestart []string) (map[string]error, error)
	Close()
}

const (
	jobMode       = "replace"
	jobResultDone = "done"
	errNoSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
)

// DefaultJobWait bounds how long one Stop or StartOrRestart call waits for its jobs. It's
// far above systemd's own job timeouts (90s by default) and only guards against waiting
// forever, e.g. on a job whose result signal was lost.
const DefaultJobWait = 30 * time.Minute

// DBus is a Manager backed by a system bus connection. It reconnects on the next call
// after the connection drops (e.g. when dbus-broker restarts).
type DBus struct {
	mu   sync.Mutex
	conn *sddbus.Conn
	// jobWait bounds the wait for jobs; DefaultJobWait when zero
	jobWait time.Duration
}

// NewDBus connects to the system bus. The connection isn't bound to a context: godbus
// closes a context-bound connection as soon as the context is done, which on SIGTERM
// would cut it before the webhook server and the worker are stopped. Close closes it.
func NewDBus() (*DBus, error) {
	conn, err := dial()
	if err != nil {
		return nil, err
	}
	return &DBus{conn: conn}, nil
}

func dial() (*sddbus.Conn, error) {
	conn, err := sddbus.NewSystemConnectionContext(context.Background())
	if err != nil {
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	return conn, nil
}

// connection returns a connected connection, reconnecting if the current one dropped.
// A failed reconnect is a call-level error; the next call tries again.
func (d *DBus) connection() (*sddbus.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil && d.conn.Connected() {
		return d.conn, nil
	}
	if d.conn != nil {
		d.conn.Close()
		d.conn = nil
	}
	conn, err := dial()
	if err != nil {
		return nil, err
	}
	d.conn = conn
	return conn, nil
}

// Reload runs daemon-reload, which regenerates the quadlet units.
func (d *DBus) Reload(ctx context.Context) error {
	conn, err := d.connection()
	if err != nil {
		return err
	}
	if err := conn.ReloadContext(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("daemon-reload: %w", err)
	}
	return nil
}

// Stop stops units. A unit that is not loaded counts as stopped.
func (d *DBus) Stop(ctx context.Context, units []string) (map[string]error, error) {
	conn, err := d.connection()
	if err != nil {
		return map[string]error{}, err
	}
	return d.run(ctx, []job{{units: units, submit: conn.StopUnitContext, ignoreNoSuchUnit: true}})
}

// StartOrRestart starts the units in start, restarts the units in restart and try-restarts
// the units in tryRestart.
func (d *DBus) StartOrRestart(ctx context.Context, start, restart, tryRestart []string) (map[string]error, error) {
	conn, err := d.connection()
	if err != nil {
		return map[string]error{}, err
	}
	return d.run(ctx, []job{
		{units: start, submit: conn.StartUnitContext},
		{units: restart, submit: conn.RestartUnitContext},
		{units: tryRestart, submit: conn.TryRestartUnitContext},
	})
}

// Close closes the D-Bus connection.
func (d *DBus) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		d.conn.Close()
		d.conn = nil
	}
}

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

// run submits every job first and then waits for all of them, for at most jobWait in
// total; units whose job hasn't finished by then fail with a per-unit error.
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
	limit := d.jobWait
	if limit == 0 {
		limit = DefaultJobWait
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for i, w := range waits {
		select {
		case <-ctx.Done():
			return failed, ctx.Err()
		case <-timer.C:
			for _, rest := range waits[i:] {
				failed[rest.unit] = fmt.Errorf("job for %s didn't finish within %s", rest.unit, limit)
			}
			return failed, nil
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
	if v, ok := errors.AsType[godbus.Error](err); ok {
		return v.Name
	}
	if p, ok := errors.AsType[*godbus.Error](err); ok && p != nil {
		return p.Name
	}
	return ""
}
