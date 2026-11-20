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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/dima/svcman/internal/config"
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

// ParseURL returns the host and port of an ssh repo URL, either scp-style
// (git@host:path) or ssh://user@host:port/path. The port defaults to 22.
func ParseURL(u string) (host string, port int, err error) {
	if config.ClassifyURL(u) != config.URLSSH {
		return "", 0, fmt.Errorf("repo url %q is not an ssh url", u)
	}
	if !strings.HasPrefix(u, "ssh://") {
		// scp-style: [user@]host:path
		rest := u[strings.Index(u, "@")+1:]
		return rest[:strings.Index(rest, ":")], 22, nil
	}
	pu, err := url.Parse(u)
	if err != nil {
		return "", 0, fmt.Errorf("parse repo url: %w", err)
	}
	host = pu.Hostname()
	if host == "" {
		return "", 0, fmt.Errorf("repo url %q has no host", u)
	}
	port = 22
	if p := pu.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("repo url %q has an invalid port", u)
		}
	}
	return host, port, nil
}

// Address returns host:port in the form used for dialing.
func Address(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// Scan connects to addr once per algorithm, restricting the negotiation to that
// algorithm, and returns the distinct host keys the server presented. The
// handshake is aborted as soon as the key is received, before authentication.
// Algorithms the server doesn't offer are skipped. timeout bounds each attempt
// (DefaultDialTimeout when zero).
func Scan(ctx context.Context, addr string, algorithms []string, timeout time.Duration) ([]ssh.PublicKey, error) {
	if timeout == 0 {
		timeout = DefaultDialTimeout
	}
	var keys []ssh.PublicKey
	seen := map[string]bool{}
	for _, algo := range algorithms {
		key, err := scanOne(ctx, addr, algo, timeout)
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
	if err != nil && isNegotiationError(err) {
		return nil, nil
	}
	return nil, fmt.Errorf("scan %s (%s): %w", addr, algo, err)
}

// isNegotiationError reports whether the handshake failed because the server
// doesn't offer the requested algorithm. Servers commonly just drop the
// connection in that case, so EOF and connection resets count too.
func isNegotiationError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no common algorithm") ||
		errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		strings.Contains(msg, "connection reset")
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

// WriteFile atomically replaces path with data (mode 0644), creating the
// parent directory (0755) if missing.
func WriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // state_dir is world-readable by design
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(0o644); err != nil { //nolint:gosec // known_hosts holds public keys
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return nil
}

// Options configures Trust.
type Options struct {
	URL      string
	StateDir string
	In       io.Reader
	Out      io.Writer
	// Algorithms to scan; Algorithms when nil.
	Algorithms []string
	// Timeout per connection attempt; DefaultDialTimeout when zero.
	Timeout time.Duration
}

// ErrDeclined is returned by Trust when the operator doesn't confirm the keys.
var ErrDeclined = errors.New("host keys not trusted")

// Trust scans the repo host's keys, shows their fingerprints (and the ones
// they replace, if different), asks for confirmation and on "y" writes them
// to <state_dir>/known_hosts.
func Trust(ctx context.Context, opts Options) error {
	host, port, err := ParseURL(opts.URL)
	if err != nil {
		return err
	}
	algos := opts.Algorithms
	if algos == nil {
		algos = Algorithms
	}
	addr := Address(host, port)
	keys, err := Scan(ctx, addr, algos, opts.Timeout)
	if err != nil {
		return err
	}

	khPath := filepath.Join(opts.StateDir, KnownHostsFile)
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
	if err := WriteFile(khPath, merged); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "wrote %s\n", khPath)
	return nil
}

// sameKeys reports whether a and b hold the same set of keys.
func sameKeys(a, b []ssh.PublicKey) bool {
	set := map[string]bool{}
	for _, k := range a {
		set[string(k.Marshal())] = true
	}
	other := map[string]bool{}
	for _, k := range b {
		other[string(k.Marshal())] = true
	}
	if len(set) != len(other) {
		return false
	}
	for k := range set {
		if !other[k] {
			return false
		}
	}
	return true
}
