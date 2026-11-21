package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/dintel/svcman/internal/config"
	"github.com/dintel/svcman/internal/gitsync"
	"github.com/dintel/svcman/internal/systemd"
)

type runEnv struct {
	repo  *itRepo
	cfg   *config.Config
	fake  *systemd.Fake
	notes *recNotifier
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	dir := t.TempDir()
	return &runEnv{
		repo: &itRepo{t: t, st: memory.NewStorage()},
		cfg: &config.Config{
			Repo:         config.Repo{URL: itURL, Branch: "main", Path: itRepoPath},
			PollInterval: time.Hour,
			// both dirs are missing; Run creates them
			TargetDir: filepath.Join(dir, "etc", "containers", "systemd"),
			StateDir:  filepath.Join(dir, "var", "lib", "svcman"),
		},
		fake:  systemd.NewFake(),
		notes: &recNotifier{},
	}
}

func (e *runEnv) deps(ln net.Listener) Deps {
	return Deps{
		NewSyncer: func(cfg *config.Config) (Syncer, error) {
			return gitsync.New(gitsync.Options{Repo: cfg.Repo, StateDir: cfg.StateDir,
				Transport: server.NewClient(server.MapLoader{itURL: e.repo.st})})
		},
		Systemd:         e.fake,
		Notifier:        e.notes,
		Version:         "v1",
		WebhookListener: ln,
	}
}

// start runs Run in the background and returns a func that cancels it and returns its error.
func (e *runEnv) start(t *testing.T, deps Deps) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, e.cfg, deps) }()
	t.Cleanup(cancel)
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after cancel")
			return nil
		}
	}
}

func (e *runEnv) waitStatus(t *testing.T, want string) {
	t.Helper()
	waitFor(t, func() bool { return slices.Contains(e.notes.all(), "STATUS="+want) })
}

func TestRunWithWebhook(t *testing.T) {
	e := newRunEnv(t)
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg.Webhook = config.Webhook{Listen: "127.0.0.1:0", SecretFile: secretFile}
	shaA := e.repo.commit("A", map[string]string{"system/web/web.container": ctr("web:1")})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := e.start(t, e.deps(ln))

	// the first reconcile runs right away
	e.waitStatus(t, "applied "+short(shaA))
	if got := e.notes.all()[0]; got != "READY=1" {
		t.Errorf("first notify = %q, want READY=1", got)
	}
	if fi, err := os.Stat(e.cfg.TargetDir); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("target dir: %v, %v", fi, err)
	}
	if fi, err := os.Stat(e.cfg.StateDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state dir: %v, %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TargetDir, "web", "web.container")); err != nil {
		t.Errorf("web.container not applied: %v", err)
	}

	// a signed webhook triggers the next reconcile (the poller is an hour away)
	shaB := e.repo.commit("B", map[string]string{"system/web/web.container": ctr("web:2")})
	url := "http://" + ln.Addr().String() + "/webhook"
	body := []byte(`{"ref":"refs/heads/main"}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("webhook status = %d, want 202", resp.StatusCode)
	}
	e.waitStatus(t, "applied "+short(shaB))

	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !e.fake.Closed() {
		t.Error("systemd manager not closed")
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Error("webhook still listening after shutdown")
	}
}

// eventLog records shutdown steps from several goroutines.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// shutdownSyncer blocks every Sync until the worker is cancelled and then records whether
// the webhook still accepts connections.
type shutdownSyncer struct {
	Syncer
	addr    string
	log     *eventLog
	started chan struct{}
	once    sync.Once
}

func (s *shutdownSyncer) Sync(ctx context.Context) (string, error) {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	if c, err := net.DialTimeout("tcp", s.addr, time.Second); err == nil {
		_ = c.Close()
		s.log.add("worker cancelled while webhook up")
	} else {
		s.log.add("worker cancelled")
	}
	return "", ctx.Err()
}

// closeRecorder records when the manager is closed.
type closeRecorder struct {
	*systemd.Fake
	log *eventLog
}

func (c *closeRecorder) Close() {
	c.log.add("dbus closed")
	c.Fake.Close()
}

func TestRunShutdownOrder(t *testing.T) {
	e := newRunEnv(t)
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg.Webhook = config.Webhook{Listen: "127.0.0.1:0", SecretFile: secretFile}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	events := &eventLog{}
	syncer := &shutdownSyncer{addr: ln.Addr().String(), log: events, started: make(chan struct{})}
	deps := e.deps(ln)
	deps.NewSyncer = func(*config.Config) (Syncer, error) { return syncer, nil }
	deps.Systemd = &closeRecorder{Fake: e.fake, log: events}
	stop := e.start(t, deps)

	<-syncer.started // the worker is inside a reconcile
	waitFor(t, func() bool {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// server first, then the worker, then D-Bus
	if want := []string{"worker cancelled", "dbus closed"}; !slices.Equal(events.all(), want) {
		t.Fatalf("shutdown events = %q, want %q", events.all(), want)
	}
}

func TestRunWithoutWebhook(t *testing.T) {
	e := newRunEnv(t)
	sha := e.repo.commit("A", map[string]string{"system/web/web.container": ctr("web:1")})
	stop := e.start(t, e.deps(nil))
	e.waitStatus(t, "applied "+short(sha))
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !e.fake.Closed() {
		t.Error("systemd manager not closed")
	}
}

func TestRunWebhookListenFailure(t *testing.T) {
	e := newRunEnv(t)
	e.repo.commit("A", map[string]string{"system/web/web.container": ctr("web:1")})
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg.Webhook = config.Webhook{Listen: busy.Addr().String(), SecretFile: secretFile}

	err = Run(context.Background(), e.cfg, e.deps(nil))
	if err == nil || !strings.Contains(err.Error(), "webhook listen") {
		t.Fatalf("Run error = %v, want a webhook listen error", err)
	}
	if !e.fake.Closed() {
		t.Error("systemd manager not closed")
	}
}

func TestRunClosesUnusedListener(t *testing.T) {
	e := newRunEnv(t)
	sha := e.repo.commit("A", map[string]string{"system/web/web.container": ctr("web:1")})

	// webhook.listen unset: the listener is never served and is closed
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := e.start(t, e.deps(ln))
	e.waitStatus(t, "applied "+short(sha))
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	assertClosed(t, ln, "without webhook.listen")

	// a setup error after the listener was handed over still closes it
	e = newRunEnv(t)
	e.cfg.Webhook = config.Webhook{Listen: "127.0.0.1:0", SecretFile: filepath.Join(t.TempDir(), "missing")}
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), e.cfg, e.deps(ln)); err == nil {
		t.Fatal("missing secret: want error")
	}
	assertClosed(t, ln, "after a setup error")
}

func assertClosed(t *testing.T, ln net.Listener, when string) {
	t.Helper()
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Errorf("listener not closed %s", when)
	}
}

func TestRunSetupErrors(t *testing.T) {
	e := newRunEnv(t)
	if err := Run(context.Background(), e.cfg, Deps{Systemd: e.fake}); err == nil {
		t.Error("missing syncer factory: want error")
	}

	e = newRunEnv(t)
	e.cfg.Webhook = config.Webhook{Listen: "127.0.0.1:0", SecretFile: filepath.Join(t.TempDir(), "missing")}
	err := Run(context.Background(), e.cfg, e.deps(nil))
	if err == nil || !strings.Contains(err.Error(), "read webhook secret") {
		t.Errorf("missing secret: err = %v", err)
	}
	if !e.fake.Closed() {
		t.Error("systemd manager not closed on setup error")
	}

	e = newRunEnv(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg.TargetDir = filepath.Join(blocker, "sub")
	if err := Run(context.Background(), e.cfg, e.deps(nil)); err == nil || !strings.Contains(err.Error(), "create target dir") {
		t.Errorf("target dir under a file: err = %v", err)
	}
}
