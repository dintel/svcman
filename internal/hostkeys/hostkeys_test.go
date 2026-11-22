package hostkeys

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestParseURL(t *testing.T) {
	tests := []struct {
		url      string
		user     string
		host     string
		port     int
		wantErrS string
	}{
		{url: "git@github.com:org/repo.git", user: "git", host: "github.com", port: 22},
		{url: "github.com:org/repo.git", host: "github.com", port: 22},
		{url: "ssh://git@example.com/org/repo.git", user: "git", host: "example.com", port: 22},
		{url: "ssh://git@example.com:2222/org/repo.git", user: "git", host: "example.com", port: 2222},
		{url: "ssh://example.com:22/repo", host: "example.com", port: 22},
		{url: "ssh://git@[::1]:2222/repo", user: "git", host: "::1", port: 2222},
		{url: "git@example.com:2222:org/repo.git", user: "git", host: "example.com", port: 2222},
		{url: "https://example.com/org/repo.git", wantErrS: "not an ssh url"},
		{url: "/srv/repo.git", wantErrS: "not an ssh url"},
		{url: "file:///srv/repo.git", wantErrS: "not an ssh url"},
		{url: "ssh://git@example.com:99999/repo", wantErrS: "invalid port"},
		{url: "ssh://git@:22/repo", wantErrS: "no host"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			ep, err := ParseURL(tt.url)
			if tt.wantErrS != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrS) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErrS)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ep.User != tt.user || ep.Host != tt.host || ep.Port != tt.port {
				t.Errorf("got %s@%s:%d, want %s@%s:%d", ep.User, ep.Host, ep.Port, tt.user, tt.host, tt.port)
			}
		})
	}
}

func TestConfirm(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"y\n", true}, {"Y\n", true}, {"yes\n", true}, {" y \n", true}, {"y", true},
		{"n\n", false}, {"\n", false}, {"", false}, {"nope\n", false}, {"yy\n", false},
	}
	for _, tt := range tests {
		var out bytes.Buffer
		got, err := Confirm(strings.NewReader(tt.in), &out, "ok? ")
		if err != nil {
			t.Fatalf("%q: %v", tt.in, err)
		}
		if got != tt.want {
			t.Errorf("Confirm(%q) = %v, want %v", tt.in, got, tt.want)
		}
		if out.String() != "ok? " {
			t.Errorf("prompt = %q", out.String())
		}
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestConfirmReadError(t *testing.T) {
	if _, err := Confirm(errReader{}, &bytes.Buffer{}, "? "); err == nil {
		t.Fatal("expected error")
	}
}

func newEd25519(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newECDSA(t *testing.T, c elliptic.Curve) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(c, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// startServer runs an ssh server that only performs the key exchange; no
// client ever authenticates. It returns the listen address.
func startServer(t *testing.T, signers ...ssh.Signer) string {
	t.Helper()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	for _, s := range signers {
		cfg.AddHostKey(s)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _, _, _ = ssh.NewServerConn(c, cfg)
			}()
		}
	}()
	return ln.Addr().String()
}

func TestScan(t *testing.T) {
	ed := newEd25519(t)
	ec384 := newECDSA(t, elliptic.P384())
	addr := startServer(t, ed, ec384)

	keys, err := Scan(context.Background(), addr, Algorithms, 5*time.Second)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("got %d keys, want 2", len(keys))
	}
	if !bytes.Equal(keys[0].Marshal(), ed.PublicKey().Marshal()) {
		t.Errorf("first key is %s, want ed25519", keys[0].Type())
	}
	if !bytes.Equal(keys[1].Marshal(), ec384.PublicKey().Marshal()) {
		t.Errorf("second key is %s, want ecdsa-384", keys[1].Type())
	}
}

func TestScanOnlyECDSA384(t *testing.T) {
	ec384 := newECDSA(t, elliptic.P384())
	addr := startServer(t, ec384)
	keys, err := Scan(context.Background(), addr, Algorithms, 5*time.Second)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(keys) != 1 || keys[0].Type() != ssh.KeyAlgoECDSA384 {
		t.Fatalf("keys = %v", keys)
	}
}

func TestScanNoCommonAlgorithm(t *testing.T) {
	addr := startServer(t, newEd25519(t))
	_, err := Scan(context.Background(), addr, []string{ssh.KeyAlgoECDSA256}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "offered none") {
		t.Fatalf("err = %v", err)
	}
}

func TestScanDroppedConnectionFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	_, err = Scan(context.Background(), ln.Addr().String(), []string{ssh.KeyAlgoED25519}, 5*time.Second)
	if !errors.Is(err, errDropped) {
		t.Fatalf("err = %v, want a dropped-connection error", err)
	}
	if n := accepted.Load(); n != 2 {
		t.Errorf("connections = %d, want 2 (one retry)", n)
	}
}

func TestScanUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	if _, err := Scan(context.Background(), addr, Algorithms, time.Second); err == nil || !strings.Contains(err.Error(), "connect to") {
		t.Fatalf("err = %v", err)
	}
}

func TestFingerprint(t *testing.T) {
	s := newEd25519(t)
	got := Fingerprint(s.PublicKey())
	if !strings.HasPrefix(got, "ssh-ed25519 SHA256:") {
		t.Errorf("fingerprint = %q", got)
	}
}

func TestMerge(t *testing.T) {
	a := newEd25519(t).PublicKey()
	b := newEd25519(t).PublicKey()
	c := newEd25519(t).PublicKey()
	other := newEd25519(t).PublicKey()

	existing := strings.Join([]string{
		"# comment",
		knownhosts.Line([]string{"example.com:22"}, a),
		knownhosts.Line([]string{"other.com:22"}, other),
		knownhosts.Line([]string{"example.com:2222"}, other),
		knownhosts.Line([]string{"example.com:22", "alias.com:22"}, b),
		knownhosts.HashHostname("example.com") + " " + serialize(c),
		"@cert-authority *.example.com " + serialize(other),
		"garbage line",
		"",
	}, "\n")

	merged, old := Merge([]byte(existing), "example.com:22", []ssh.PublicKey{c})
	if len(old) != 3 {
		t.Fatalf("old = %d keys, want 3", len(old))
	}
	got := string(merged)
	for _, want := range []string{
		"# comment\n",
		knownhosts.Line([]string{"other.com:22"}, other) + "\n",
		knownhosts.Line([]string{"example.com:2222"}, other) + "\n",
		"alias.com " + serialize(b) + "\n",
		"@cert-authority *.example.com ",
		knownhosts.Line([]string{"example.com:22"}, c) + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("merged missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, serialize(a)) {
		t.Errorf("old key a kept:\n%s", got)
	}
	if strings.Contains(got, "garbage") {
		t.Errorf("unparseable line kept:\n%s", got)
	}
	if strings.Contains(got, "|1|") {
		t.Errorf("hashed entry for host kept:\n%s", got)
	}

	// the merged file accepts the new key and rejects the old one
	path := filepath.Join(t.TempDir(), "kh")
	if err := os.WriteFile(path, merged, 0o600); err != nil {
		t.Fatal(err)
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		t.Fatalf("parse merged: %v", err)
	}
	remote := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 22}
	if err := cb("example.com:22", remote, c); err != nil {
		t.Errorf("new key rejected: %v", err)
	}
	if err := cb("example.com:22", remote, a); err == nil {
		t.Error("old key accepted")
	}
}

func TestMergeNonDefaultPort(t *testing.T) {
	k := newEd25519(t).PublicKey()
	merged, old := Merge(nil, "example.com:2222", []ssh.PublicKey{k})
	if len(old) != 0 {
		t.Errorf("old = %v", old)
	}
	if !strings.HasPrefix(string(merged), "[example.com]:2222 ssh-ed25519 ") {
		t.Errorf("merged = %q", merged)
	}
}

func TestWriteFileCreatesDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "known_hosts")
	if err := writeFile(path, []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v", st.Mode())
	}
	dst, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if !dst.IsDir() {
		t.Error("dir not created")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}
}

func trustURL(addr string) string {
	return "ssh://git@" + addr + "/repo.git"
}

func TestTrustYes(t *testing.T) {
	ed := newEd25519(t)
	addr := startServer(t, ed)
	stateDir := filepath.Join(t.TempDir(), "state") // missing, must be created
	var out bytes.Buffer
	err := Trust(context.Background(), Options{URL: trustURL(addr), StateDir: stateDir, In: strings.NewReader("y\n"), Out: &out})
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}
	if !strings.Contains(out.String(), ssh.FingerprintSHA256(ed.PublicKey())) {
		t.Errorf("fingerprint not shown:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Trust these keys? [y/N]") {
		t.Errorf("no prompt:\n%s", out.String())
	}
	data, err := os.ReadFile(KnownHostsPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != knownhosts.Line([]string{addr}, ed.PublicKey())+"\n" {
		t.Errorf("known_hosts = %q", data)
	}
	if !strings.HasPrefix(string(data), "[127.0.0.1]:") {
		t.Errorf("non-22 port not bracketed: %q", data)
	}
	st, _ := os.Stat(stateDir)
	if st.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode = %v", st.Mode().Perm())
	}
}

func TestTrustDeclined(t *testing.T) {
	addr := startServer(t, newEd25519(t))
	for _, in := range []string{"n\n", ""} {
		stateDir := t.TempDir()
		var out bytes.Buffer
		err := Trust(context.Background(), Options{URL: trustURL(addr), StateDir: stateDir, In: strings.NewReader(in), Out: &out})
		if !errors.Is(err, ErrDeclined) {
			t.Fatalf("input %q: err = %v", in, err)
		}
		if _, err := os.Stat(KnownHostsPath(stateDir)); !os.IsNotExist(err) {
			t.Errorf("input %q: known_hosts written", in)
		}
	}
}

func TestTrustReplacesAndShowsOld(t *testing.T) {
	oldKey := newEd25519(t)
	newKey := newEd25519(t)
	addr := startServer(t, newKey)
	stateDir := t.TempDir()
	kh := KnownHostsPath(stateDir)
	otherLine := knownhosts.Line([]string{"other.com:22"}, oldKey.PublicKey())
	initial := knownhosts.Line([]string{addr}, oldKey.PublicKey()) + "\n" + otherLine + "\n"
	if err := os.WriteFile(kh, []byte(initial), 0o644); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := Trust(context.Background(), Options{URL: trustURL(addr), StateDir: stateDir, In: strings.NewReader("y\n"), Out: &out})
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}
	if !strings.Contains(out.String(), "replace the currently trusted keys") ||
		!strings.Contains(out.String(), ssh.FingerprintSHA256(oldKey.PublicKey())) {
		t.Errorf("old fingerprint not shown:\n%s", out.String())
	}
	data, _ := os.ReadFile(kh) //nolint:gosec // test file
	want := otherLine + "\n" + knownhosts.Line([]string{addr}, newKey.PublicKey()) + "\n"
	if string(data) != want {
		t.Errorf("known_hosts =\n%s\nwant\n%s", data, want)
	}

	// re-trusting the same keys doesn't show a replacement
	out.Reset()
	if err := Trust(context.Background(), Options{URL: trustURL(addr), StateDir: stateDir, In: strings.NewReader("y\n"), Out: &out}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "replace") {
		t.Errorf("unexpected replacement notice:\n%s", out.String())
	}
	data2, _ := os.ReadFile(kh) //nolint:gosec // test file
	if string(data2) != want {
		t.Errorf("known_hosts changed on re-trust:\n%s", data2)
	}
}

func TestTrustNonSSH(t *testing.T) {
	err := Trust(context.Background(), Options{URL: "https://example.com/r.git", StateDir: t.TempDir(), In: strings.NewReader("y\n"), Out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "not an ssh url") {
		t.Fatalf("err = %v", err)
	}
}
