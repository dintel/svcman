package systemd

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	godbus "github.com/godbus/dbus/v5"
)

func TestFakeRecordsCallsInOrder(t *testing.T) {
	f := NewFake()
	ctx := context.Background()

	if errs, err := f.Stop(ctx, []string{"a.service", "b.service"}); err != nil || len(errs) != 0 {
		t.Fatalf("Stop: errs=%v err=%v", errs, err)
	}
	if err := f.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if errs, err := f.StartOrRestart(ctx, []string{"c.service"}, []string{"d.service"}, nil); err != nil || len(errs) != 0 {
		t.Fatalf("StartOrRestart: errs=%v err=%v", errs, err)
	}
	f.Close()

	want := []Call{
		{Op: OpStop, Units: []string{"a.service", "b.service"}},
		{Op: OpReload},
		{Op: OpStartOrRestart, Units: []string{"c.service"}, Restart: []string{"d.service"}},
	}
	if got := f.Calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n got  %#v\n want %#v", got, want)
	}
	if !f.Closed() {
		t.Fatal("expected Closed")
	}

	f.Reset()
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("after Reset: %v", got)
	}
}

func TestFakeCallsAreCopies(t *testing.T) {
	f := NewFake()
	units := []string{"a.service"}
	if _, err := f.Stop(context.Background(), units); err != nil {
		t.Fatal(err)
	}
	units[0] = "changed"
	calls := f.Calls()
	calls[0].Op = "mutated"
	if got := f.Calls()[0]; got.Op != OpStop || got.Units[0] != "a.service" {
		t.Fatalf("recorded call was mutated: %#v", got)
	}
}

func TestFakeUnitErrors(t *testing.T) {
	f := NewFake()
	boom := errors.New("boom")
	f.UnitErrors["bad.service"] = boom
	f.UnitErrors["nil.service"] = nil
	ctx := context.Background()

	errs, err := f.Stop(ctx, []string{"ok.service", "bad.service", "nil.service"})
	if err != nil {
		t.Fatalf("Stop call error: %v", err)
	}
	if want := map[string]error{"bad.service": boom}; !reflect.DeepEqual(errs, want) {
		t.Fatalf("Stop errs = %v, want %v", errs, want)
	}

	errs, err = f.StartOrRestart(ctx, []string{"ok.service"}, []string{"bad.service"}, nil)
	if err != nil {
		t.Fatalf("StartOrRestart call error: %v", err)
	}
	if want := map[string]error{"bad.service": boom}; !reflect.DeepEqual(errs, want) {
		t.Fatalf("StartOrRestart errs = %v, want %v", errs, want)
	}
}

func TestFakeReloadError(t *testing.T) {
	f := NewFake()
	boom := errors.New("reload failed")
	f.ReloadErr = boom
	if err := f.Reload(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Reload = %v, want %v", err, boom)
	}
	if got := f.Calls(); len(got) != 1 || got[0].Op != OpReload {
		t.Fatalf("calls = %v", got)
	}
}

func TestFakeCancelOn(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{OpReload, OpStop, OpStartOrRestart} {
		t.Run(op, func(t *testing.T) {
			f := NewFake()
			f.CancelOn = op
			f.UnitErrors["a.service"] = errors.New("unit error must not leak")
			var err error
			var errs map[string]error
			switch op {
			case OpReload:
				err = f.Reload(ctx)
			case OpStop:
				errs, err = f.Stop(ctx, []string{"a.service"})
			case OpStartOrRestart:
				errs, err = f.StartOrRestart(ctx, []string{"a.service"}, nil, nil)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if len(errs) != 0 {
				t.Fatalf("cancellation reported as per-unit errors: %v", errs)
			}
			if got := f.Calls(); len(got) != 1 || got[0].Op != op {
				t.Fatalf("calls = %v", got)
			}
			// other operations are unaffected
			if op != OpReload {
				if err := f.Reload(ctx); err != nil {
					t.Fatalf("Reload: %v", err)
				}
			}
		})
	}
}

func TestFakeCancelledContext(t *testing.T) {
	f := NewFake()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := f.Reload(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reload = %v", err)
	}
	if errs, err := f.Stop(ctx, []string{"a.service"}); !errors.Is(err, context.Canceled) || len(errs) != 0 {
		t.Fatalf("Stop = %v, %v", errs, err)
	}
	if errs, err := f.StartOrRestart(ctx, []string{"a.service"}, nil, nil); !errors.Is(err, context.Canceled) || len(errs) != 0 {
		t.Fatalf("StartOrRestart = %v, %v", errs, err)
	}
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("calls recorded on cancelled ctx: %v", got)
	}
}

func TestFakeFailsAfterClose(t *testing.T) {
	f := NewFake()
	f.Close()
	ctx := context.Background()
	if err := f.Reload(ctx); !errors.Is(err, ErrFakeClosed) {
		t.Errorf("Reload = %v", err)
	}
	if _, err := f.Stop(ctx, []string{"a.service"}); !errors.Is(err, ErrFakeClosed) {
		t.Errorf("Stop = %v", err)
	}
	if _, err := f.StartOrRestart(ctx, []string{"a.service"}, nil, nil); !errors.Is(err, ErrFakeClosed) {
		t.Errorf("StartOrRestart = %v", err)
	}
	if got := f.Calls(); len(got) != 0 {
		t.Errorf("calls recorded after Close: %v", got)
	}
}

// result returns a submitFunc that finishes every job with res.
func result(res string) submitFunc {
	return func(_ context.Context, _, mode string, ch chan<- string) (int, error) {
		if mode != jobMode {
			return 0, fmt.Errorf("mode %q", mode)
		}
		ch <- res
		return 1, nil
	}
}

func failSubmit(err error) submitFunc {
	return func(context.Context, string, string, chan<- string) (int, error) { return 0, err }
}

// never submits a job that doesn't finish until the test ends.
func never(context.Context, string, string, chan<- string) (int, error) { return 1, nil }

func TestDBusRun(t *testing.T) {
	noSuchUnit := godbus.Error{Name: errNoSuchUnit}
	tests := []struct {
		name       string
		jobs       []job
		wantFailed []string
		wantErr    string
	}{
		{name: "all done", jobs: []job{{units: []string{"a", "b"}, submit: result("done")}}},
		{name: "job results other than done fail the unit",
			jobs: []job{
				{units: []string{"a"}, submit: result("failed")},
				{units: []string{"b"}, submit: result("canceled")},
				{units: []string{"c"}, submit: result("done")},
			},
			wantFailed: []string{"a", "b"}},
		{name: "missing unit ignored on stop",
			jobs: []job{{units: []string{"a"}, submit: failSubmit(noSuchUnit), ignoreNoSuchUnit: true}}},
		{name: "missing unit fails a start",
			jobs:       []job{{units: []string{"a"}, submit: failSubmit(noSuchUnit)}},
			wantFailed: []string{"a"}},
		{name: "other bus error fails the unit only",
			jobs: []job{
				{units: []string{"a"}, submit: failSubmit(&godbus.Error{Name: "org.freedesktop.systemd1.UnitMasked"})},
				{units: []string{"b"}, submit: result("done")},
			},
			wantFailed: []string{"a"}},
		{name: "transport error aborts",
			jobs: []job{
				{units: []string{"a"}, submit: failSubmit(errors.New("connection closed"))},
				{units: []string{"b"}, submit: result("done")},
			},
			wantErr: "submit job for a: connection closed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failed, err := (&DBus{}).run(context.Background(), tt.jobs)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			var got []string
			for u := range failed {
				got = append(got, u)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.wantFailed) {
				t.Fatalf("failed = %v, want %v", failed, tt.wantFailed)
			}
		})
	}
}

func TestDBusRunSubmitsAllBeforeWaiting(t *testing.T) {
	// a's job only finishes once b's has been submitted: waiting for a before submitting
	// b would block until the timeout
	var aCh chan<- string
	jobs := []job{
		{units: []string{"a"}, submit: func(_ context.Context, _, _ string, ch chan<- string) (int, error) {
			aCh = ch
			return 1, nil
		}},
		{units: []string{"b"}, submit: func(_ context.Context, _, _ string, ch chan<- string) (int, error) {
			aCh <- "done"
			ch <- "done"
			return 2, nil
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	failed, err := (&DBus{}).run(ctx, jobs)
	if err != nil || len(failed) != 0 {
		t.Fatalf("failed = %v, err = %v", failed, err)
	}
}

func TestDBusRunCancellation(t *testing.T) {
	t.Run("while waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		jobs := []job{
			{units: []string{"a"}, submit: result("failed")},
			{units: []string{"b"}, submit: never},
		}
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()
		failed, err := (&DBus{}).run(ctx, jobs)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if _, ok := failed["b"]; ok {
			t.Fatalf("cancellation reported as a unit error: %v", failed)
		}
	})
	t.Run("while submitting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		jobs := []job{{units: []string{"a", "b"}, submit: func(ctx context.Context, _, _ string, _ chan<- string) (int, error) {
			cancel()
			return 0, ctx.Err()
		}}}
		failed, err := (&DBus{}).run(ctx, jobs)
		if !errors.Is(err, context.Canceled) || len(failed) != 0 {
			t.Fatalf("failed = %v, err = %v; want only context.Canceled", failed, err)
		}
	})
}

func TestDBusErrorName(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"value", godbus.Error{Name: errNoSuchUnit}, errNoSuchUnit},
		{"pointer", &godbus.Error{Name: "org.example.Other"}, "org.example.Other"},
		{"wrapped", fmt.Errorf("x: %w", godbus.Error{Name: errNoSuchUnit}), errNoSuchUnit},
		{"transport", errors.New("connection closed"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dbusErrorName(tt.err); got != tt.want {
				t.Fatalf("dbusErrorName = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFakeUnitState(t *testing.T) {
	f := NewFake()
	ctx := context.Background()
	if _, err := f.StartOrRestart(ctx, []string{"a.service", "b.service"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !f.Active("a.service") || !f.Current("a.service") {
		t.Fatal("a.service not running after start")
	}

	// after a reload, a start of an active unit is a no-op and keeps the old config
	if err := f.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.StartOrRestart(ctx, []string{"a.service"}, []string{"b.service"}, nil); err != nil {
		t.Fatal(err)
	}
	if !f.Active("a.service") || f.Current("a.service") {
		t.Error("start of an active unit applied the new config")
	}
	if !f.Current("b.service") {
		t.Error("restart didn't apply the new config")
	}

	// a failed stop leaves the unit running; a failed restart keeps the old config
	f.UnitErrors["b.service"] = errors.New("boom")
	if _, err := f.Stop(ctx, []string{"a.service", "b.service"}); err != nil {
		t.Fatal(err)
	}
	if f.Active("a.service") || !f.Active("b.service") {
		t.Errorf("active = %v", f.ActiveUnits())
	}
	_ = f.Reload(ctx)
	if _, err := f.StartOrRestart(ctx, nil, []string{"b.service"}, nil); err != nil {
		t.Fatal(err)
	}
	if f.Current("b.service") {
		t.Error("failed restart applied the new config")
	}

	// a failed reload doesn't change the config generation
	delete(f.UnitErrors, "b.service")
	if _, err := f.StartOrRestart(ctx, nil, []string{"b.service"}, nil); err != nil {
		t.Fatal(err)
	}
	f.ReloadErr = errors.New("reload failed")
	_ = f.Reload(ctx)
	if !f.Current("b.service") {
		t.Error("failed reload made b.service stale")
	}
	if got := f.ActiveUnits(); !reflect.DeepEqual(got, []string{"b.service"}) {
		t.Errorf("active units = %v", got)
	}
}

func TestDBusRunWaitLimit(t *testing.T) {
	jobs := []job{
		{units: []string{"a"}, submit: result("done")},
		{units: []string{"b", "c"}, submit: never},
	}
	start := time.Now()
	failed, err := (&DBus{jobWait: 20 * time.Millisecond}).run(context.Background(), jobs)
	if err != nil {
		t.Fatalf("err = %v, want per-unit errors only", err)
	}
	if _, ok := failed["a"]; ok || len(failed) != 2 || !strings.Contains(failed["b"].Error(), "didn't finish within 20ms") {
		t.Fatalf("failed = %v", failed)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("run took %v despite a 20ms limit", d)
	}
}

func TestFakeTryRestart(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	if _, err := f.StartOrRestart(ctx, []string{"on.service"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.StartOrRestart(ctx, nil, nil, []string{"on.service", "off.service"}); err != nil {
		t.Fatal(err)
	}
	if !f.Current("on.service") {
		t.Error("active unit not restarted by try-restart")
	}
	if f.Active("off.service") {
		t.Error("try-restart started an inactive unit")
	}
	if c := f.Calls()[2]; !slices.Equal(c.TryRestart, []string{"on.service", "off.service"}) {
		t.Errorf("call = %+v", c)
	}
}
