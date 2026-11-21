package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "s3cret"

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

func newTestServer(t *testing.T) (*Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	s, err := New("127.0.0.1:0", nil, []byte(testSecret), func() { n.Add(1) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, &n
}

func do(t *testing.T, s *Server, method, path, body string, hdr map[string]string) int {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestNewValidation(t *testing.T) {
	if _, err := New(":0", nil, nil, func() {}, nil); err == nil {
		t.Error("empty secret accepted")
	}
	if _, err := New(":0", nil, []byte("x"), nil, nil); err == nil {
		t.Error("nil trigger accepted")
	}
}

func TestSignatures(t *testing.T) {
	body := `{"ref":"refs/heads/main"}`
	good := sign(testSecret, body)
	bad := sign("other", body)

	tests := []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"github valid", map[string]string{"X-Hub-Signature-256": "sha256=" + good}, http.StatusAccepted},
		{"github invalid", map[string]string{"X-Hub-Signature-256": "sha256=" + bad}, http.StatusUnauthorized},
		{"github missing prefix", map[string]string{"X-Hub-Signature-256": good}, http.StatusUnauthorized},
		{"github non-hex", map[string]string{"X-Hub-Signature-256": "sha256=zz"}, http.StatusUnauthorized},
		{"gitea valid", map[string]string{"X-Gitea-Signature": good}, http.StatusAccepted},
		{"gitea invalid", map[string]string{"X-Gitea-Signature": bad}, http.StatusUnauthorized},
		{"forgejo valid", map[string]string{"X-Forgejo-Signature": good}, http.StatusAccepted},
		{"forgejo invalid", map[string]string{"X-Forgejo-Signature": bad}, http.StatusUnauthorized},
		{"forgejo sends both", map[string]string{"X-Gitea-Signature": good, "X-Forgejo-Signature": good}, http.StatusAccepted},
		{"sha1 header only", map[string]string{"X-Hub-Signature": "sha1=" + good}, http.StatusUnauthorized},
		{"missing", nil, http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, n := newTestServer(t)
			if got := do(t, s, http.MethodPost, Path, body, tc.hdr); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
			wantTriggers := int32(0)
			if tc.want == http.StatusAccepted {
				wantTriggers = 1
			}
			if got := n.Load(); got != wantTriggers {
				t.Fatalf("triggers = %d, want %d", got, wantTriggers)
			}
		})
	}
}

func TestSignatureOverDifferentBody(t *testing.T) {
	s, n := newTestServer(t)
	hdr := map[string]string{"X-Gitea-Signature": sign(testSecret, "original")}
	if got := do(t, s, http.MethodPost, Path, "tampered", hdr); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
	if n.Load() != 0 {
		t.Fatal("triggered on tampered body")
	}
}

func TestOversizedBody(t *testing.T) {
	s, n := newTestServer(t)
	body := strings.Repeat("a", MaxBody+1)
	hdr := map[string]string{"X-Hub-Signature-256": "sha256=" + sign(testSecret, body)}
	if got := do(t, s, http.MethodPost, Path, body, hdr); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", got)
	}
	if n.Load() != 0 {
		t.Fatal("triggered on oversized body")
	}

	// exactly at the limit is fine
	body = strings.Repeat("a", MaxBody)
	hdr = map[string]string{"X-Hub-Signature-256": "sha256=" + sign(testSecret, body)}
	if got := do(t, s, http.MethodPost, Path, body, hdr); got != http.StatusAccepted {
		t.Fatalf("status at limit = %d, want 202", got)
	}
}

func TestOtherRoutes404(t *testing.T) {
	body := "{}"
	hdr := map[string]string{"X-Hub-Signature-256": "sha256=" + sign(testSecret, body)}
	tests := []struct{ method, path string }{
		{http.MethodGet, Path},
		{http.MethodPut, Path},
		{http.MethodPost, "/"},
		{http.MethodPost, "/webhook/"},
		{http.MethodPost, "/webhooks"},
		{http.MethodGet, "/healthz"},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			s, n := newTestServer(t)
			if got := do(t, s, tc.method, tc.path, body, hdr); got != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", got)
			}
			if n.Load() != 0 {
				t.Fatal("triggered")
			}
		})
	}
}

func TestServeAndShutdown(t *testing.T) {
	s, n := newTestServer(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	body := "{}"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+ln.Addr().String()+Path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forgejo-Signature", sign(testSecret, body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	if n.Load() != 1 {
		t.Fatalf("triggers = %d, want 1", n.Load())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if _, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		t.Fatal("listener still accepting after shutdown")
	}
}

func TestRunListenError(t *testing.T) {
	s, err := New("256.0.0.1:bad", nil, []byte(testSecret), func() {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("Run with a bad address returned nil")
	}
}

func TestRunShutdown(t *testing.T) {
	// find a free port, then let Run listen on it
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	_ = free.Close()
	s, err := New(addr, nil, []byte(testSecret), func() {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = c.Close()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Run returned before listening: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run never listened on %s: %v", addr, err)
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Fatal("still listening after shutdown")
	}
}

func TestRunWithListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	s, err := New("unused:1", ln, []byte(testSecret), func() { n.Add(1) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+ln.Addr().String()+Path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Gitea-Signature", sign(testSecret, "{}"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || n.Load() != 1 {
		t.Fatalf("status = %d, triggers = %d", resp.StatusCode, n.Load())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// errReader fails every read with a non-size error.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestBodyReadError(t *testing.T) {
	s, n := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, Path, errReader{})
	req.Header.Set("X-Hub-Signature-256", "sha256="+sign(testSecret, ""))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if n.Load() != 0 {
		t.Fatal("triggered on a failed body read")
	}
}
