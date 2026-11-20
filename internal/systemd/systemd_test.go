package systemd

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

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
	if errs, err := f.StartOrRestart(ctx, []string{"c.service"}, []string{"d.service"}); err != nil || len(errs) != 0 {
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

	errs, err = f.StartOrRestart(ctx, []string{"ok.service"}, []string{"bad.service"})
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
				errs, err = f.StartOrRestart(ctx, []string{"a.service"}, nil)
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
	if errs, err := f.StartOrRestart(ctx, []string{"a.service"}, nil); !errors.Is(err, context.Canceled) || len(errs) != 0 {
		t.Fatalf("StartOrRestart = %v, %v", errs, err)
	}
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("calls recorded on cancelled ctx: %v", got)
	}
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
