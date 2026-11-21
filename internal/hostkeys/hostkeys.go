// Package hostkeys scans a git server's SSH host keys and records the trusted
// ones in svcman's known_hosts file.
package hostkeys

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // known_hosts hashed hostnames are defined as HMAC-SHA1
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/dima/svcman/internal/config"
	"github.com/dima/svcman/internal/fsutil"
)

// KnownHostsFile is the file name of the known_hosts file inside state_dir.
const KnownHostsFile = "known_hosts"

// DefaultDialTimeout bounds each per-algorithm connection attempt.
const DefaultDialTimeout = 15 * time.Second

// Algorithms are the host key algorithms scanned, in order.
var Algorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512,
}

// errCaptured aborts the handshake once the host key has been captured.
var errCaptured = errors.New("host key captured")

// DefaultSSHPort is the port of an ssh repo URL that doesn't name one.
const DefaultSSHPort = 22

// Endpoint is the ssh server of a repo URL.
type Endpoint struct {
	User string // empty when the URL names none
	Host string // without the brackets of an IPv6 literal
	Port int
}

// Address returns the endpoint's host:port in the form used for dialing and in known_hosts.
func (e Endpoint) Address() string { return Address(e.Host, e.Port) }

// ParseURL returns the endpoint of an ssh repo URL, either scp-style
// (git@host:path) or ssh://user@host:port/path. The port defaults to
// DefaultSSHPort. It uses go-git's parser, so trust-host and the daemon's
// fetch agree on the host and port.
func ParseURL(u string) (Endpoint, error) {
	if config.ClassifyURL(u) != config.URLSSH {
		return Endpoint{}, fmt.Errorf("repo url %q is not an ssh url", u)
	}
	ep, err := transport.NewEndpoint(u)
	if err != nil {
		return Endpoint{}, fmt.Errorf("parse repo url: %w", err)
	}
	// go-git keeps the brackets of an IPv6 literal
	host := strings.TrimSuffix(strings.TrimPrefix(ep.Host, "["), "]")
	if host == "" {
		return Endpoint{}, fmt.Errorf("repo url %q has no host", u)
	}
	port := ep.Port
	if port == 0 {
		port = DefaultSSHPort
	}
	if port < 1 || port > 65535 {
		return Endpoint{}, fmt.Errorf("repo url %q has an invalid port", u)
	}
	return Endpoint{User: ep.User, Host: host, Port: port}, nil
}

// Address returns host:port in the form used for dialing.
func Address(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// KnownHostsPath returns the known_hosts path inside stateDir.
func KnownHostsPath(stateDir string) string {
	return filepath.Join(stateDir, KnownHostsFile)
}

// Scan connects to addr once per algorithm, restricting the negotiation to that
// algorithm, and returns the distinct host keys the server presented. The
// handshake is aborted as soon as the key is received, before authentication.
// Algorithms the server doesn't offer are skipped; a connection the server drops
// is retried once and then fails the scan. timeout bounds each attempt
// (DefaultDialTimeout when zero).
func Scan(ctx context.Context, addr string, algorithms []string, timeout time.Duration) ([]ssh.PublicKey, error) {
	if timeout == 0 {
		timeout = DefaultDialTimeout
	}
	var keys []ssh.PublicKey
	seen := map[string]bool{}
	for _, algo := range algorithms {
		key, err := scanOne(ctx, addr, algo, timeout)
		if errors.Is(err, errDropped) {
			// a server may drop a connection for reasons of its own; one retry tells that
			// apart from a server that refuses every attempt
			key, err = scanOne(ctx, addr, algo, timeout)
		}
		if err != nil {
			return nil, err
		}
		if key == nil {
			continue
		}
		blob := string(key.Marshal())
		if !seen[blob] {
			seen[blob] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s offered none of the host key algorithms %s", addr, strings.Join(algorithms, ", "))
	}
	return keys, nil
}

// scanOne returns the key offered for algo, nil if the server doesn't offer it,
// or an error if the server can't be reached.
func scanOne(ctx context.Context, addr, algo string, timeout time.Duration) (ssh.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	var captured ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User:              "svcman",
		HostKeyAlgorithms: []string{algo},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			return errCaptured
		},
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, cfg)
	if captured != nil {
		return captured, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("scan %s (%s): %w", addr, algo, ctxErr)
	}
	if err != nil && strings.Contains(err.Error(), "no common algorithm") {
		return nil, nil // the server doesn't offer algo
	}
	if err != nil && isDropped(err) {
		return nil, fmt.Errorf("scan %s (%s): %w: %w", addr, algo, errDropped, err)
	}
	return nil, fmt.Errorf("scan %s (%s): %w", addr, algo, err)
}

// errDropped marks a handshake the server ended without saying why. It's not taken as
// "algorithm not offered": that would silently leave a key type out of the trusted set.
var errDropped = errors.New("connection dropped during key exchange")

// isDropped reports whether the server closed or reset the connection.
func isDropped(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		strings.Contains(err.Error(), "connection reset")
}

// Fingerprint formats a key as "<type> SHA256:<hash>", the hash being the same
// as `ssh-keygen -lf` prints.
func Fingerprint(key ssh.PublicKey) string {
	return key.Type() + " " + ssh.FingerprintSHA256(key)
}

// Confirm writes prompt to out and reads one line from in. Only "y" or "yes"
// (any case) confirm; anything else, including EOF, declines.
func Confirm(in io.Reader, out io.Writer, prompt string) (bool, error) {
	if _, err := fmt.Fprint(out, prompt); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

// Merge returns existing known_hosts content with every entry for addr
// (host:port) replaced by keys, plus the keys that were replaced. Entries for
// other hosts, comments and marker lines are kept; unparseable lines are
// dropped. A line listing several hosts keeps the other hosts.
func Merge(existing []byte, addr string, keys []ssh.PublicKey) (merged []byte, old []ssh.PublicKey) {
	norm := knownhosts.Normalize(addr)
	var buf bytes.Buffer
	for line := range bytes.Lines(existing) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] == '#' || trimmed[0] == '@' {
			writeLine(&buf, trimmed)
			continue
		}
		_, hosts, key, _, _, err := ssh.ParseKnownHosts(trimmed)
		if err != nil {
			// an unparseable line would make the whole file unloadable for gitsync
			continue
		}
		var rest []string
		matched := false
		for _, h := range hosts {
			if hostMatches(h, norm) {
				matched = true
				continue
			}
			rest = append(rest, h)
		}
		if !matched {
			writeLine(&buf, trimmed)
			continue
		}
		old = append(old, key)
		if len(rest) > 0 {
			writeLine(&buf, []byte(strings.Join(rest, ",")+" "+serialize(key)))
		}
	}
	for _, k := range keys {
		writeLine(&buf, []byte(knownhosts.Line([]string{addr}, k)))
	}
	return buf.Bytes(), old
}

func writeLine(buf *bytes.Buffer, line []byte) {
	buf.Write(line)
	buf.WriteByte('\n')
}

func serialize(k ssh.PublicKey) string {
	return k.Type() + " " + base64.StdEncoding.EncodeToString(k.Marshal())
}

// hostMatches reports whether a known_hosts host entry (plain or hashed) is
// exactly the normalized address norm. Wildcard patterns never match.
func hostMatches(entry, norm string) bool {
	if !strings.HasPrefix(entry, "|1|") {
		return entry == norm
	}
	parts := strings.Split(entry[len("|1|"):], "|")
	if len(parts) != 2 {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(parts[0])
	want, err2 := base64.StdEncoding.DecodeString(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(norm))
	return hmac.Equal(mac.Sum(nil), want)
}

// writeFile atomically replaces path with data (mode 0644), creating the
// parent directory (0755) if missing.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // state_dir is world-readable by design
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return fsutil.WriteFile(path, data, 0o644, "")
}

// Options configures Trust.
type Options struct {
	URL      string
	StateDir string
	In       io.Reader
	Out      io.Writer
}

// ErrDeclined is returned by Trust when the operator doesn't confirm the keys.
var ErrDeclined = errors.New("host keys not trusted")

// Trust scans the repo host's keys, shows their fingerprints (and the ones
// they replace, if different), asks for confirmation and on "y" writes them
// to <state_dir>/known_hosts.
func Trust(ctx context.Context, opts Options) error {
	ep, err := ParseURL(opts.URL)
	if err != nil {
		return err
	}
	addr := ep.Address()
	keys, err := Scan(ctx, addr, Algorithms, DefaultDialTimeout)
	if err != nil {
		return err
	}

	khPath := KnownHostsPath(opts.StateDir)
	existing, err := os.ReadFile(khPath) //nolint:gosec // path is under the configured state_dir
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", khPath, err)
	}
	merged, old := Merge(existing, addr, keys)

	out := opts.Out
	_, _ = fmt.Fprintf(out, "host keys for %s:\n", knownhosts.Normalize(addr))
	for _, k := range keys {
		_, _ = fmt.Fprintf(out, "  %s\n", Fingerprint(k))
	}
	if len(old) > 0 && !sameKeys(old, keys) {
		_, _ = fmt.Fprintf(out, "these replace the currently trusted keys:\n")
		for _, k := range old {
			_, _ = fmt.Fprintf(out, "  %s\n", Fingerprint(k))
		}
	}
	ok, err := Confirm(opts.In, out, "Trust these keys? [y/N] ")
	if err != nil {
		return fmt.Errorf("read answer: %w", err)
	}
	if !ok {
		_, _ = fmt.Fprintln(out, "not written")
		return ErrDeclined
	}
	if err := writeFile(khPath, merged); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "wrote %s\n", khPath)
	return nil
}

// sameKeys reports whether a and b hold the same set of keys.
func sameKeys(a, b []ssh.PublicKey) bool {
	return slices.Equal(marshalled(a), marshalled(b))
}

// marshalled returns the sorted, de-duplicated wire forms of keys.
func marshalled(keys []ssh.PublicKey) []string {
	res := make([]string, 0, len(keys))
	for _, k := range keys {
		res = append(res, string(k.Marshal()))
	}
	slices.Sort(res)
	return slices.Compact(res)
}
