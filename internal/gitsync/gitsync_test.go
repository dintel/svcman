package gitsync

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"golang.org/x/crypto/ssh"

	"github.com/dintel/svcman/internal/config"
	"github.com/dintel/svcman/internal/hostkeys"
	"github.com/dintel/svcman/internal/quadlet"
)

const testScheme = "svcmantest"

// entry is a file in a test commit; mode defaults to a regular file.
type entry struct {
	data string
	mode filemode.FileMode
	hash plumbing.Hash // for submodules
}

// srcRepo is a source repository on disk, served through the in-process transport.
type srcRepo struct {
	t  *testing.T
	st *filesystem.Storage
}

func newSrcRepo(t *testing.T) *srcRepo {
	t.Helper()
	st := filesystem.NewStorage(osfs.New(t.TempDir()), cache.NewObjectLRUDefault())
	if err := st.Init(); err != nil {
		t.Fatal(err)
	}
	return &srcRepo{t: t, st: st}
}

func (r *srcRepo) store(o plumbing.EncodedObject) plumbing.Hash {
	r.t.Helper()
	h, err := r.st.SetEncodedObject(o)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func (r *srcRepo) blob(data string) plumbing.Hash {
	o := r.st.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, _ := o.Writer()
	_, _ = w.Write([]byte(data))
	_ = w.Close()
	return r.store(o)
}

// tree builds nested trees from slash-separated paths.
func (r *srcRepo) tree(files map[string]entry) plumbing.Hash {
	r.t.Helper()
	sub := map[string]map[string]entry{}
	var entries []object.TreeEntry
	for p, e := range files {
		if before, after, ok := strings.Cut(p, "/"); ok {
			if sub[before] == nil {
				sub[before] = map[string]entry{}
			}
			sub[before][after] = e
			continue
		}
		mode := e.mode
		if mode == 0 {
			mode = filemode.Regular
		}
		h := e.hash
		if mode != filemode.Submodule {
			h = r.blob(e.data)
		}
		entries = append(entries, object.TreeEntry{Name: p, Mode: mode, Hash: h})
	}
	for name, files := range sub {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: r.tree(files)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	o := r.st.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(o); err != nil {
		r.t.Fatal(err)
	}
	return r.store(o)
}

// commit creates a commit with the given parent (zero hash for none) and points branch at it.
func (r *srcRepo) commit(branch string, parent plumbing.Hash, files map[string]entry) plumbing.Hash {
	r.t.Helper()
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
	c := &object.Commit{Author: sig, Committer: sig, Message: "c", TreeHash: r.tree(files)}
	if !parent.IsZero() {
		c.ParentHashes = []plumbing.Hash{parent}
	}
	o := r.st.NewEncodedObject()
	if err := c.Encode(o); err != nil {
		r.t.Fatal(err)
	}
	h := r.store(o)
	if err := r.st.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), h)); err != nil {
		r.t.Fatal(err)
	}
	return h
}

func files(kv ...string) map[string]entry {
	m := map[string]entry{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = entry{data: kv[i+1]}
	}
	return m
}

// newSyncer serves repos (keyed by URL) through the in-process transport.
func newSyncer(t *testing.T, stateDir, url, branch string, repos map[string]*srcRepo) *Syncer {
	t.Helper()
	loader := server.MapLoader{}
	for u, r := range repos {
		loader[u] = r.st
	}
	s, err := New(Options{
		Repo:      config.Repo{URL: url, Branch: branch},
		StateDir:  stateDir,
		Transport: server.NewClient(loader),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustSync(t *testing.T, s *Syncer) string {
	t.Helper()
	sha, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return sha
}

func assertFiles(t *testing.T, got map[string][]byte, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("files = %v, want %v", keys(got), want)
	}
	for k, v := range want {
		if string(got[k]) != v {
			t.Errorf("file %s = %q, want %q", k, got[k], v)
		}
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

const urlA = testScheme + "://host/a.git"

func TestSyncCloneAndFetch(t *testing.T) {
	src := newSrcRepo(t)
	c1 := src.commit("main", plumbing.ZeroHash, files("system/web.container", "[Container]\n", "README", "x"))
	state := t.TempDir()
	s := newSyncer(t, state, urlA, "main", map[string]*srcRepo{urlA: src})

	if sha := mustSync(t, s); sha != c1.String() {
		t.Fatalf("initial sha = %s, want %s", sha, c1)
	}
	if _, err := os.Stat(filepath.Join(state, "repo.git", "HEAD")); err != nil {
		t.Fatalf("bare clone missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "repo.git", ".git")); err == nil {
		t.Fatal("clone is not bare")
	}
	// up to date
	if sha := mustSync(t, s); sha != c1.String() {
		t.Fatalf("up-to-date sha = %s, want %s", sha, c1)
	}

	c2 := src.commit("main", c1, files("system/web.container", "[Container]\nImage=x\n"))
	if sha := mustSync(t, s); sha != c2.String() {
		t.Fatalf("new commit sha = %s, want %s", sha, c2)
	}
	got, err := s.Files(c2.String(), "system")
	if err != nil {
		t.Fatal(err)
	}
	assertFiles(t, got, map[string]string{"web.container": "[Container]\nImage=x\n"})

	// old commits stay readable
	got, err = s.Files(c1.String(), ".")
	if err != nil {
		t.Fatal(err)
	}
	assertFiles(t, got, map[string]string{"system/web.container": "[Container]\n", "README": "x"})

	// force-push: unrelated history
	c3 := src.commit("main", plumbing.ZeroHash, files("system/db.container", "[Container]\n"))
	if sha := mustSync(t, s); sha != c3.String() {
		t.Fatalf("force-push sha = %s, want %s", sha, c3)
	}

	// a fresh Syncer on the existing clone (daemon restart) reads files without syncing
	s2 := newSyncer(t, state, urlA, "main", map[string]*srcRepo{urlA: src})
	got, err = s2.Files(c3.String(), "system/")
	if err != nil {
		t.Fatal(err)
	}
	assertFiles(t, got, map[string]string{"db.container": "[Container]\n"})
}

func TestSyncURLChangeReclones(t *testing.T) {
	a, b := newSrcRepo(t), newSrcRepo(t)
	ca := a.commit("main", plumbing.ZeroHash, files("a", "1"))
	cb := b.commit("main", plumbing.ZeroHash, files("b", "2"))
	urlB := testScheme + "://host/b.git"
	repos := map[string]*srcRepo{urlA: a, urlB: b}
	state := t.TempDir()

	if sha := mustSync(t, newSyncer(t, state, urlA, "main", repos)); sha != ca.String() {
		t.Fatalf("sha = %s, want %s", sha, ca)
	}
	s := newSyncer(t, state, urlB, "main", repos)
	if sha := mustSync(t, s); sha != cb.String() {
		t.Fatalf("sha after url change = %s, want %s", sha, cb)
	}
	// objects from the old remote are gone
	if _, err := s.Files(ca.String(), "."); !errors.Is(err, ErrTreeUnavailable) {
		t.Fatalf("old remote commit: err = %v, want ErrTreeUnavailable", err)
	}
}

func TestSyncCorruptCloneReclones(t *testing.T) {
	src := newSrcRepo(t)
	c1 := src.commit("main", plumbing.ZeroHash, files("a", "1"))
	state := t.TempDir()
	s := newSyncer(t, state, urlA, "main", map[string]*srcRepo{urlA: src})
	mustSync(t, s)

	// corrupt the clone: the config can't be parsed
	if err := os.WriteFile(filepath.Join(state, "repo.git", "config"), []byte("[[[garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sha := mustSync(t, s); sha != c1.String() {
		t.Fatalf("sha = %s, want %s", sha, c1)
	}
}

func TestSyncErrors(t *testing.T) {
	src := newSrcRepo(t)
	src.commit("main", plumbing.ZeroHash, files("a", "1"))

	t.Run("missing branch", func(t *testing.T) {
		s := newSyncer(t, t.TempDir(), urlA, "nope", map[string]*srcRepo{urlA: src})
		_, err := s.Sync(context.Background())
		if err == nil || !strings.Contains(err.Error(), `branch "nope" not found`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing repo is not a local error", func(t *testing.T) {
		s := newSyncer(t, t.TempDir(), testScheme+"://host/missing.git", "main", map[string]*srcRepo{urlA: src})
		_, err := s.Sync(context.Background())
		if _, local := errors.AsType[*localError](err); err == nil || local {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing known_hosts for ssh", func(t *testing.T) {
		state := t.TempDir()
		key := filepath.Join(state, "id")
		if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := New(Options{
			Repo:     config.Repo{URL: "git@example.com:org/repo.git", Auth: config.Auth{SSHKeyFile: key}},
			StateDir: state,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Sync(context.Background()); !errors.Is(err, ErrHostKeysNotTrusted) {
			t.Fatalf("err = %v, want ErrHostKeysNotTrusted", err)
		}
		if _, err := os.Stat(filepath.Join(state, "repo.git")); err == nil {
			t.Fatal("clone created despite auth failure")
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		state := t.TempDir()
		s := newSyncer(t, state, urlA, "main", map[string]*srcRepo{urlA: src})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.Sync(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		// cancellation is not a local error: the clone created before the fetch is kept
		if _, err := os.Stat(filepath.Join(state, "repo.git", "HEAD")); err != nil {
			t.Fatalf("clone removed after cancellation: %v", err)
		}
	})
}

func TestFilesCommitErrors(t *testing.T) {
	src := newSrcRepo(t)
	sub := src.blob("not really a commit")
	c := src.commit("main", plumbing.ZeroHash, map[string]entry{
		"system/web.container": {data: "[Container]\n"},
		"system/link":          {data: "web.container", mode: filemode.Symlink},
		"system/vendor/lib":    {mode: filemode.Submodule, hash: sub},
		"other/ok":             {data: "x"},
		"file":                 {data: "x"},
	})
	s := newSyncer(t, t.TempDir(), urlA, "main", map[string]*srcRepo{urlA: src})
	mustSync(t, s)

	tests := []struct {
		name, path string
		want       []quadlet.Issue
	}{
		{"symlink and submodule", "system", []quadlet.Issue{
			{File: "system/link", Msg: "symlinks are not supported"},
			{File: "system/vendor/lib", Msg: "submodules are not supported"},
		}},
		{"from root", ".", []quadlet.Issue{
			{File: "system/link", Msg: "symlinks are not supported"},
			{File: "system/vendor/lib", Msg: "submodules are not supported"},
		}},
		{"missing path", "nope", []quadlet.Issue{{File: "nope", Msg: "path not found in commit"}}},
		{"missing nested path", "system/nope/deeper", []quadlet.Issue{{File: "system/nope/deeper", Msg: "path not found in commit"}}},
		{"path is a file", "file", []quadlet.Issue{{File: "file", Msg: "path is not a directory"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Files(c.String(), tt.path)
			ce, ok := errors.AsType[*CommitError](err)
			if !ok {
				t.Fatalf("err = %v, want *CommitError", err)
			}
			if len(ce.Issues) != len(tt.want) {
				t.Fatalf("problems = %v, want %v", ce.Issues, tt.want)
			}
			for i := range tt.want {
				if ce.Issues[i] != tt.want[i] {
					t.Errorf("problem[%d] = %v, want %v", i, ce.Issues[i], tt.want[i])
				}
			}
		})
	}

	got, err := s.Files(c.String(), "other")
	if err != nil {
		t.Fatal(err)
	}
	assertFiles(t, got, map[string]string{"ok": "x"})
}

// blockingTransport never answers: every session blocks until its context is done.
type blockingTransport struct{ transport.Transport }

func (blockingTransport) NewUploadPackSession(*transport.Endpoint, transport.AuthMethod) (transport.UploadPackSession, error) {
	return blockingSession{}, nil
}

type blockingSession struct{ transport.UploadPackSession }

func (blockingSession) AdvertisedReferencesContext(ctx context.Context) (*packp.AdvRefs, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingSession) Close() error { return nil }

func TestSyncTimeout(t *testing.T) {
	s, err := New(Options{
		Repo:      config.Repo{URL: "svcmanblock://host/r.git", Branch: "main"},
		StateDir:  t.TempDir(),
		Timeout:   50 * time.Millisecond,
		Transport: blockingTransport{},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = s.Sync(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Sync took %v despite a 50ms timeout", d)
	}
	d, err := New(Options{Repo: config.Repo{URL: "https://example.com/r.git"}})
	if err != nil || d.opts.Timeout != DefaultTimeout {
		t.Errorf("default timeout = %v, %v", d.opts.Timeout, err)
	}
}

func TestFilesUnsafeNames(t *testing.T) {
	for _, name := range []string{"..", ".", ".git", ".GIT", "a/b", `a\b`} {
		t.Run(name, func(t *testing.T) {
			src := newSrcRepo(t)
			inner := src.tree(files("evil.container", "[Container]\n"))
			entries := []object.TreeEntry{
				{Name: name, Mode: filemode.Dir, Hash: inner},
				{Name: "ok.container", Mode: filemode.Regular, Hash: src.blob("[Container]\n")},
			}
			sort.Sort(object.TreeEntrySorter(entries))
			o := src.st.NewEncodedObject()
			if err := (&object.Tree{Entries: entries}).Encode(o); err != nil {
				t.Fatal(err)
			}
			sysTree := src.store(o)
			root := []object.TreeEntry{{Name: "system", Mode: filemode.Dir, Hash: sysTree}}
			o = src.st.NewEncodedObject()
			if err := (&object.Tree{Entries: root}).Encode(o); err != nil {
				t.Fatal(err)
			}
			sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
			c := &object.Commit{Author: sig, Committer: sig, Message: "c", TreeHash: src.store(o)}
			o = src.st.NewEncodedObject()
			if err := c.Encode(o); err != nil {
				t.Fatal(err)
			}
			ch := src.store(o)
			if err := src.st.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), ch)); err != nil {
				t.Fatal(err)
			}

			s := newSyncer(t, t.TempDir(), urlA, "main", map[string]*srcRepo{urlA: src})
			mustSync(t, s)
			for _, dir := range []string{"system", "."} {
				got, err := s.Files(ch.String(), dir)
				ce, ok := errors.AsType[*CommitError](err)
				if !ok {
					t.Fatalf("Files(%s) = %v, %v; want *CommitError", dir, keys(got), err)
				}
				if len(ce.Issues) != 1 || ce.Issues[0].File != "system" ||
					!strings.Contains(ce.Issues[0].Msg, "name") {
					t.Errorf("problems = %+v", ce.Issues)
				}
			}
		})
	}
}

func TestFilesTreeUnavailable(t *testing.T) {
	src := newSrcRepo(t)
	src.commit("main", plumbing.ZeroHash, files("a", "1"))
	state := t.TempDir()

	// no clone yet
	s := newSyncer(t, state, urlA, "main", map[string]*srcRepo{urlA: src})
	if _, err := s.Files(strings.Repeat("a", 40), "."); !errors.Is(err, ErrTreeUnavailable) {
		t.Fatalf("no clone: err = %v", err)
	}
	mustSync(t, s)
	for _, sha := range []string{strings.Repeat("a", 40), "", "not-a-sha"} {
		if _, err := s.Files(sha, "."); !errors.Is(err, ErrTreeUnavailable) {
			t.Errorf("sha %q: err = %v, want ErrTreeUnavailable", sha, err)
		}
	}
}

func TestAuthHTTPS(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	if err := os.WriteFile(tok, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Repo:     config.Repo{URL: "https://example.com/r.git", Auth: config.Auth{TokenFile: tok}},
		StateDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.auth()
	if err != nil {
		t.Fatal(err)
	}
	if a.Name() != "http-basic-auth" || !strings.Contains(a.String(), config.DefaultTokenUser) {
		t.Fatalf("auth = %s", a)
	}
	if strings.Contains(a.String(), "secret") {
		t.Fatal("auth String() leaks the token")
	}

	s.opts.Repo.Auth.TokenFile = filepath.Join(dir, "missing")
	if _, err := s.auth(); err == nil {
		t.Fatal("expected error for missing token file")
	}
}

func TestAuthSSHBadKey(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "id")
	if err := os.WriteFile(key, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Repo:     config.Repo{URL: "ssh://git@example.com:2222/r.git", Auth: config.Auth{SSHKeyFile: key}},
		StateDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.auth(); err == nil || !strings.Contains(err.Error(), "load ssh key") {
		t.Fatalf("err = %v", err)
	}
}

// compile-time check that the test storage satisfies the server loader
var _ storer.Storer = (*filesystem.Storage)(nil)

func TestAuthSSH(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, url, user string
		host            string
		port            int
	}{
		{"ssh url with port", "ssh://deploy@example.com:2222/r.git", "deploy", "example.com", 2222},
		{"scp style", "git@example.com:org/r.git", "git", "example.com", 22},
		{"ipv6", "ssh://git@[::1]:2222/r.git", "git", "::1", 2222},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			key := filepath.Join(dir, "id")
			if err := os.WriteFile(key, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
				t.Fatal(err)
			}
			// known_hosts as `svcman trust-host` writes it
			kh, _ := hostkeys.Merge(nil, hostkeys.Address(tt.host, tt.port), []ssh.PublicKey{sshPub})
			if err := os.WriteFile(filepath.Join(dir, "known_hosts"), kh, 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := New(Options{
				Repo:     config.Repo{URL: tt.url, Auth: config.Auth{SSHKeyFile: key}},
				StateDir: dir,
			})
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.auth()
			if err != nil {
				t.Fatal(err)
			}
			pk, ok := a.(*gitssh.PublicKeys)
			if !ok {
				t.Fatalf("auth type %T", a)
			}
			if pk.User != tt.user {
				t.Errorf("user = %q, want %q", pk.User, tt.user)
			}
			if pk.HostKeyCallback == nil {
				t.Fatal("no host key callback")
			}
			if len(pk.HostKeyAlgorithms) != 1 || pk.HostKeyAlgorithms[0] != ssh.KeyAlgoED25519 {
				t.Errorf("host key algorithms = %v, want [%s]", pk.HostKeyAlgorithms, ssh.KeyAlgoED25519)
			}
			hostport := net.JoinHostPort(tt.host, strconv.Itoa(tt.port))
			addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tt.port}
			if err := pk.HostKeyCallback(hostport, addr, sshPub); err != nil {
				t.Errorf("trusted key rejected: %v", err)
			}
			otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
			other, _ := ssh.NewPublicKey(otherPub)
			if err := pk.HostKeyCallback(hostport, addr, other); err == nil {
				t.Error("untrusted key accepted")
			}
		})
	}
}

// rawTree stores a tree with exactly the given entries (no sorting or de-duplication).
func (r *srcRepo) rawTree(entries ...object.TreeEntry) plumbing.Hash {
	r.t.Helper()
	o := r.st.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(o); err != nil {
		r.t.Fatal(err)
	}
	return r.store(o)
}

// rawCommit points main at a new commit of tree.
func (r *srcRepo) rawCommit(tree plumbing.Hash) plumbing.Hash {
	r.t.Helper()
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
	o := r.st.NewEncodedObject()
	if err := (&object.Commit{Author: sig, Committer: sig, Message: "c", TreeHash: tree}).Encode(o); err != nil {
		r.t.Fatal(err)
	}
	h := r.store(o)
	if err := r.st.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), h)); err != nil {
		r.t.Fatal(err)
	}
	return h
}

// Crafted trees that git itself wouldn't produce are commit errors, not retried forever.
func TestFilesCraftedTrees(t *testing.T) {
	src := newSrcRepo(t)
	blob := src.blob("[Container]\n")
	inner := src.tree(files("x.container", "[Container]\n"))
	tests := []struct {
		name, dir string
		root      []object.TreeEntry
		want      quadlet.Issue
	}{
		{"path through a file", "file/sub", []object.TreeEntry{
			{Name: "file", Mode: filemode.Regular, Hash: blob},
		}, quadlet.Issue{File: "file", Msg: "path is not a directory"}},
		{"duplicate file and directory", ".", []object.TreeEntry{
			{Name: "a", Mode: filemode.Regular, Hash: blob},
			{Name: "a", Mode: filemode.Dir, Hash: inner},
		}, quadlet.Issue{File: "a", Msg: "duplicate tree entry"}},
		{"duplicate on the repo path", "a", []object.TreeEntry{
			{Name: "a", Mode: filemode.Dir, Hash: inner},
			{Name: "a", Mode: filemode.Dir, Hash: inner},
		}, quadlet.Issue{File: "a", Msg: "duplicate tree entry"}},
		// the blob is also a regular file, so the fetch transfers it
		{"directory entry pointing at a blob", "s", []object.TreeEntry{
			{Name: "b", Mode: filemode.Regular, Hash: blob},
			{Name: "s", Mode: filemode.Dir, Hash: src.rawTree(object.TreeEntry{Name: "d", Mode: filemode.Dir, Hash: blob})},
		}, quadlet.Issue{File: "s/d", Msg: "entry has the wrong object type"}},
		{"repo path pointing at a blob", "d", []object.TreeEntry{
			{Name: "b", Mode: filemode.Regular, Hash: blob},
			{Name: "d", Mode: filemode.Dir, Hash: blob},
		}, quadlet.Issue{File: "d", Msg: "entry has the wrong object type"}},
		{"file entry pointing at a tree", ".", []object.TreeEntry{
			{Name: "f.container", Mode: filemode.Regular, Hash: inner},
		}, quadlet.Issue{File: "f.container", Msg: "entry has the wrong object type"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := src.rawCommit(src.rawTree(tt.root...))
			s := newSyncer(t, t.TempDir(), urlA, "main", map[string]*srcRepo{urlA: src})
			mustSync(t, s)
			got, err := s.Files(c.String(), tt.dir)
			ce, ok := errors.AsType[*CommitError](err)
			if !ok {
				t.Fatalf("Files = %v, %v; want *CommitError", keys(got), err)
			}
			if len(ce.Issues) != 1 || ce.Issues[0] != tt.want {
				t.Errorf("problems = %+v, want %+v", ce.Issues, tt.want)
			}
		})
	}
}

func TestFilesSizeLimits(t *testing.T) {
	src := newSrcRepo(t)
	c := src.commit("main", plumbing.ZeroHash, files(
		"sys/a.container", "[Container]\n", "sys/big.txt", strings.Repeat("x", 100),
		"other/a", strings.Repeat("y", 40), "other/b", strings.Repeat("y", 40), "other/c", strings.Repeat("z", 40)))
	s := newSyncer(t, t.TempDir(), urlA, "main", map[string]*srcRepo{urlA: src})
	s.opts.MaxFileSize, s.opts.MaxTotalSize = 64, 100
	mustSync(t, s)

	_, err := s.Files(c.String(), "sys")
	ce, ok := errors.AsType[*CommitError](err)
	if !ok || len(ce.Issues) != 1 ||
		ce.Issues[0] != (quadlet.Issue{File: "sys/big.txt", Msg: "file is 100 bytes, over the 64 byte limit"}) {
		t.Fatalf("per-file limit: err = %v", err)
	}
	_, err = s.Files(c.String(), "other")
	ce, ok = errors.AsType[*CommitError](err)
	if !ok || len(ce.Issues) != 1 ||
		ce.Issues[0] != (quadlet.Issue{File: "other", Msg: "files are over the 100 byte total limit"}) {
		t.Fatalf("total limit: err = %v", err)
	}
	s.opts.MaxTotalSize = 120
	got, err := s.Files(c.String(), "other")
	if err != nil || len(got) != 3 {
		t.Fatalf("within limits: %v, %v", keys(got), err)
	}

	d, err := New(Options{Repo: config.Repo{URL: "https://example.com/r.git"}})
	if err != nil || d.opts.MaxFileSize != DefaultMaxFileSize || d.opts.MaxTotalSize != DefaultMaxTotalSize {
		t.Errorf("default limits = %d, %d, %v", d.opts.MaxFileSize, d.opts.MaxTotalSize, err)
	}
}
