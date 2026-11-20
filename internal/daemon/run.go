package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/dima/svcman/internal/config"
	"github.com/dima/svcman/internal/server"
	"github.com/dima/svcman/internal/systemd"
)

// Deps are the external dependencies of Run, injected so tests can use an in-process git
// transport and the fake systemd manager.
type Deps struct {
	// NewSyncer builds the repo syncer. It's called after state_dir exists.
	NewSyncer func(cfg *config.Config) (Syncer, error)
	// Systemd is an already connected manager. Run owns it and closes it on return.
	Systemd  systemd.Manager
	Notifier Notifier // SdNotifier when nil
	Version  string
	Logger   *slog.Logger
	// WebhookListener, when set, is used instead of listening on webhook.listen. The
	// webhook server still runs only when webhook.listen is set.
	WebhookListener net.Listener
}

// Run runs the daemon until ctx is cancelled: it creates target_dir and state_dir, starts
// the worker, the poller and, when webhook.listen is set, the webhook server. On
// cancellation it stops the server first, then the worker and poller, then closes D-Bus.
// cfg is expected to be validated by the caller.
func Run(ctx context.Context, cfg *config.Config, deps Deps) error {
	if deps.Systemd == nil || deps.NewSyncer == nil {
		return errors.New("daemon: syncer factory and systemd manager are required")
	}
	defer deps.Systemd.Close()
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	log := deps.Logger

	if err := os.MkdirAll(cfg.TargetDir, 0o755); err != nil { //nolint:gosec // quadlet dirs are world-readable
		return fmt.Errorf("create target dir: %w", err)
	}
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil { //nolint:gosec // state_dir is world-readable by design
		return fmt.Errorf("create state dir: %w", err)
	}

	w, err := newWorker(cfg, deps)
	if err != nil {
		return err
	}

	var srv *server.Server
	if cfg.Webhook.Listen != "" {
		secret, err := os.ReadFile(cfg.Webhook.SecretFile)
		if err != nil {
			return fmt.Errorf("read webhook secret: %w", err)
		}
		srv, err = server.New(cfg.Webhook.Listen, []byte(strings.TrimSpace(string(secret))), w.Trigger, log)
		if err != nil {
			return err
		}
	} else if deps.WebhookListener != nil {
		_ = deps.WebhookListener.Close()
	}
	return serve(ctx, cfg, w, srv, deps.WebhookListener, log)
}

func newWorker(cfg *config.Config, deps Deps) (*Worker, error) {
	s, err := deps.NewSyncer(cfg)
	if err != nil {
		return nil, err
	}
	return New(Options{
		Syncer:    s,
		Systemd:   deps.Systemd,
		Notifier:  deps.Notifier,
		TargetDir: cfg.TargetDir,
		StateDir:  cfg.StateDir,
		RepoPath:  cfg.Repo.Path,
		Version:   deps.Version,
		Logger:    deps.Logger,
	})
}

// serve runs the worker, poller and optional webhook server, and shuts them down in order.
// A webhook server failure (e.g. the address is in use) stops everything and is returned.
func serve(ctx context.Context, cfg *config.Config, w *Worker, srv *server.Server, ln net.Listener,
	log *slog.Logger) error {
	workerCtx, stopWorker := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWorker()
	var wg sync.WaitGroup
	wg.Go(func() { w.Run(workerCtx) })
	wg.Go(func() { Poll(workerCtx, cfg.PollInterval, w.Trigger) })

	var srvErr error
	if srv != nil {
		srvCtx, stopSrv := context.WithCancel(ctx)
		defer stopSrv()
		errCh := make(chan error, 1)
		go func() {
			if ln != nil {
				errCh <- srv.Serve(srvCtx, ln)
				return
			}
			errCh <- srv.Run(srvCtx)
		}()
		select {
		case srvErr = <-errCh:
			// the server failed on its own; shut the rest down
		case <-ctx.Done():
			stopSrv()
			srvErr = <-errCh
		}
	} else {
		<-ctx.Done()
	}

	log.Info("shutting down")
	stopWorker()
	wg.Wait()
	return srvErr
}
