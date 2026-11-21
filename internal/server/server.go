// Package server is the optional webhook listener. A request with a valid HMAC-SHA256
// signature triggers a reconcile; the payload itself is never used.
package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// Path is the only route the server answers.
const Path = "/webhook"

// MaxBody is the largest request body accepted.
const MaxBody = 1 << 20

const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 5 * time.Second
)

// Server verifies webhook signatures and calls trigger for each valid request.
type Server struct {
	addr    string
	ln      net.Listener
	secret  []byte
	trigger func()
	log     *slog.Logger
}

// New returns a server that listens on addr once Run is called, or serves ln instead when
// ln isn't nil. The secret must not be empty.
func New(addr string, ln net.Listener, secret []byte, trigger func(), log *slog.Logger) (*Server, error) {
	if len(secret) == 0 {
		return nil, errors.New("server: webhook secret is empty")
	}
	if trigger == nil {
		return nil, errors.New("server: trigger is required")
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{addr: addr, ln: ln, secret: secret, trigger: trigger, log: log}, nil
}

// Run listens on the configured address (or uses the listener given to New) and serves
// until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	if s.ln != nil {
		return s.Serve(ctx, s.ln)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("webhook listen: %w", err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is cancelled, then shuts down gracefully. It closes ln.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	s.log.Info("webhook listening", "addr", ln.Addr().String())

	select {
	case err := <-errCh:
		return fmt.Errorf("webhook serve: %w", err)
	case <-ctx.Done():
	}

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("webhook shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("webhook serve: %w", err)
	}
	return nil
}

// Handler returns the HTTP handler: POST /webhook with a valid signature returns 202 and
// triggers a reconcile; a bad or missing signature returns 401; anything else is 404.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.handle)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if !s.verify(r.Header, body) {
		s.log.Warn("webhook signature rejected", "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	s.log.Info("webhook accepted", "remote", r.RemoteAddr)
	s.trigger()
	w.WriteHeader(http.StatusAccepted)
}

// verify checks the first signature header present: X-Hub-Signature-256 (GitHub,
// "sha256=<hex>"), then X-Gitea-Signature and X-Forgejo-Signature (bare hex).
func (s *Server) verify(h http.Header, body []byte) bool {
	var sigHex string
	switch {
	case h.Get("X-Hub-Signature-256") != "":
		v, ok := strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256=")
		if !ok {
			return false
		}
		sigHex = v
	case h.Get("X-Gitea-Signature") != "":
		sigHex = h.Get("X-Gitea-Signature")
	case h.Get("X-Forgejo-Signature") != "":
		sigHex = h.Get("X-Forgejo-Signature")
	default:
		return false
	}

	sig, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}
