// Package gitsync keeps a bare clone of the managed repository up to date and reads
// files out of its commits.
package gitsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"

	"github.com/dintel/svcman/internal/config"
	"github.com/dintel/svcman/internal/hostkeys"
	"github.com/dintel/svcman/internal/quadlet"
)

// DefaultTimeout bounds a single Sync call.
const DefaultTimeout = 2 * time.Minute

// Size limits for the files read from one commit under repo.path. A commit over them is
// rejected rather than read into the memory of a root daemon.
const (
	DefaultMaxFileSize  = 8 << 20  // 8 MiB per file
	DefaultMaxTotalSize = 64 << 20 // 64 MiB for all files
)

const (
	remoteName     = "origin"
	repoDirName    = "repo.git"
	defaultSSHUser = "git"
)

// ErrHostKeysNotTrusted is returned for ssh URLs when <state_dir>/known_hosts is missing.
var ErrHostKeysNotTrusted = errors.New("host keys not trusted, run `svcman trust-host`")

// ErrTreeUnavailable is returned by Files when the clone, the commit or one of its objects
// doesn't exist (e.g. the commit was pruned by a force-push). Other read failures, such as
// local I/O errors, are returned without it.
var ErrTreeUnavailable = errors.New("tree unavailable")

// readError wraps a failure to read what from the clone, marking missing objects and a
// missing clone with ErrTreeUnavailable.
func readError(what string, err error) error {
	if errors.Is(err, plumbing.ErrObjectNotFound) || errors.Is(err, git.ErrRepositoryNotExists) {
		return fmt.Errorf("%w: %s: %v", ErrTreeUnavailable, what, err)
	}
	return fmt.Errorf("read %s: %w", what, err)
}

// CommitError means the commit itself is unusable (missing path, symlinks, submodules).
// The worker rejects such a commit instead of retrying it. Issues carry no line numbers.
type CommitError struct {
	Issues []quadlet.Issue
}

func (e *CommitError) Error() string {
	msgs := make([]string, 0, len(e.Issues))
	for _, i := range e.Issues {
		msgs = append(msgs, i.String())
	}
	return "invalid commit: " + strings.Join(msgs, "; ")
}

// localError marks failures to open or read the local clone; they trigger a re-clone.
type localError struct{ err error }

func (e *localError) Error() string { return "local clone: " + e.err.Error() }
func (e *localError) Unwrap() error { return e.err }

// Options configures a Syncer.
type Options struct {
	Repo     config.Repo
	StateDir string
	// Timeout bounds each Sync call; DefaultTimeout when zero.
	Timeout time.Duration
	// MaxFileSize and MaxTotalSize bound the files Files reads; DefaultMaxFileSize and
	// DefaultMaxTotalSize when zero.
	MaxFileSize, MaxTotalSize int64
	Logger                    *slog.Logger
	// Transport, when set, is installed for the URL's scheme (tests use go-git's
	// in-process server transport). It replaces the scheme's transport process-wide.
	Transport transport.Transport
}

// Syncer maintains the bare clone at <state_dir>/repo.git. It is not safe for concurrent use.
type Syncer struct {
	opts Options
	dir  string
	repo *git.Repository
	log  *slog.Logger
}

// New returns a Syncer for the given options.
func New(opts Options) (*Syncer, error) {
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.MaxFileSize == 0 {
		opts.MaxFileSize = DefaultMaxFileSize
	}
	if opts.MaxTotalSize == 0 {
		opts.MaxTotalSize = DefaultMaxTotalSize
	}
	if opts.Repo.Branch == "" {
		opts.Repo.Branch = config.DefaultBranch
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.Transport != nil {
		ep, err := transport.NewEndpoint(opts.Repo.URL)
		if err != nil {
			return nil, fmt.Errorf("parse repo url: %w", err)
		}
		client.InstallProtocol(ep.Protocol, opts.Transport)
	}
	return &Syncer{
		opts: opts,
		dir:  filepath.Join(opts.StateDir, repoDirName),
		log:  opts.Logger,
	}, nil
}

func (s *Syncer) branchRef() plumbing.ReferenceName {
	return plumbing.NewBranchReferenceName(s.opts.Repo.Branch)
}

// refSpec is the forced refspec mirroring the branch into the bare clone.
func (s *Syncer) refSpec() gitconfig.RefSpec {
	return gitconfig.RefSpec(fmt.Sprintf("+%s:%s", s.branchRef(), s.branchRef()))
}

// Sync fetches the branch (cloning first if needed) and returns its head commit sha.
// Errors opening or reading the local clone cause one delete-and-re-clone; network and
// auth errors are returned as they are.
func (s *Syncer) Sync(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()

	auth, err := s.auth()
	if err != nil {
		return "", err
	}
	sha, err := s.sync(ctx, auth)
	var le *localError
	if errors.As(err, &le) {
		s.log.Warn("local clone unusable, re-cloning", "dir", s.dir, "err", err)
		if rmErr := s.reset(); rmErr != nil {
			return "", rmErr
		}
		sha, err = s.sync(ctx, auth)
	}
	return sha, err
}

func (s *Syncer) sync(ctx context.Context, auth transport.AuthMethod) (string, error) {
	repo, err := s.open()
	if err != nil {
		return "", err
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: remoteName,
		RefSpecs:   []gitconfig.RefSpec{s.refSpec()},
		Auth:       auth,
		Tags:       git.NoTags,
		Force:      true,
	})
	var nomatch git.NoMatchingRefSpecError
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
	case errors.As(err, &nomatch):
		return "", fmt.Errorf("fetch: branch %q not found on remote", s.opts.Repo.Branch)
	default:
		return "", fmt.Errorf("fetch: %w", err)
	}

	ref, err := repo.Reference(s.branchRef(), true)
	if err != nil {
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return "", fmt.Errorf("fetch: branch %q not found on remote", s.opts.Repo.Branch)
		}
		return "", &localError{fmt.Errorf("read branch ref: %w", err)}
	}
	if _, err := repo.CommitObject(ref.Hash()); err != nil {
		return "", &localError{fmt.Errorf("read head commit: %w", err)}
	}
	s.repo = repo
	return ref.Hash().String(), nil
}

// open opens the bare clone, creating it if missing and re-creating it if its origin URL
// differs from the configured one.
func (s *Syncer) open() (*git.Repository, error) {
	repo, err := git.PlainOpen(s.dir)
	switch {
	case errors.Is(err, git.ErrRepositoryNotExists):
		return s.create()
	case err != nil:
		return nil, &localError{err}
	}
	remote, err := repo.Remote(remoteName)
	if err != nil {
		return nil, &localError{fmt.Errorf("read remote: %w", err)}
	}
	if urls := remote.Config().URLs; len(urls) != 1 || urls[0] != s.opts.Repo.URL {
		s.log.Info("repo url changed, re-cloning", "dir", s.dir)
		if err := s.reset(); err != nil {
			return nil, err
		}
		return s.create()
	}
	return repo, nil
}

func (s *Syncer) create() (*git.Repository, error) {
	// the clone holds the private repo: keep it out of reach of local users
	if err := os.MkdirAll(s.opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	repo, err := git.PlainInit(s.dir, true)
	if err != nil {
		return nil, fmt.Errorf("init bare clone: %w", err)
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{
		Name:  remoteName,
		URLs:  []string{s.opts.Repo.URL},
		Fetch: []gitconfig.RefSpec{s.refSpec()},
	}); err != nil {
		return nil, fmt.Errorf("configure remote: %w", err)
	}
	head := plumbing.NewSymbolicReference(plumbing.HEAD, s.branchRef())
	if err := repo.Storer.SetReference(head); err != nil {
		return nil, fmt.Errorf("set HEAD: %w", err)
	}
	return repo, nil
}

func (s *Syncer) reset() error {
	s.repo = nil
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("remove clone: %w", err)
	}
	return nil
}

// auth builds the transport auth for the configured URL. Secrets are never logged.
func (s *Syncer) auth() (transport.AuthMethod, error) {
	a := s.opts.Repo.Auth
	switch config.ClassifyURL(s.opts.Repo.URL) {
	case config.URLSSH:
		khPath := hostkeys.KnownHostsPath(s.opts.StateDir)
		if _, err := os.Stat(khPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ErrHostKeysNotTrusted
			}
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		ep, err := hostkeys.ParseURL(s.opts.Repo.URL)
		if err != nil {
			return nil, err
		}
		user := ep.User
		if user == "" {
			user = defaultSSHUser
		}
		keys, err := gitssh.NewPublicKeysFromFile(user, a.SSHKeyFile, "")
		if err != nil {
			return nil, fmt.Errorf("load ssh key %s: %w", a.SSHKeyFile, err)
		}
		db, err := gitssh.NewKnownHostsDb(khPath)
		if err != nil {
			return nil, fmt.Errorf("load known_hosts: %w", err)
		}
		keys.HostKeyCallback = db.HostKeyCallback()
		// the same host:port trust-host recorded the keys under
		keys.HostKeyAlgorithms = db.HostKeyAlgorithms(ep.Address())
		return keys, nil
	case config.URLHTTPS:
		tok, err := os.ReadFile(a.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("read token file: %w", err)
		}
		user := a.TokenUser
		if user == "" {
			user = config.DefaultTokenUser
		}
		return &githttp.BasicAuth{Username: user, Password: strings.TrimSpace(string(tok))}, nil
	default:
		// only reachable with an injected test transport; config.Validate rejects other URLs
		return nil, nil
	}
}

// Files returns every file under dir (relative to the repo root) in commit sha, keyed by
// slash-separated paths relative to dir. A missing dir, symlinks, submodules, unsafe entry
// names, crafted trees (duplicate entries, entries of the wrong object type) and files over
// the size limits give a *CommitError; a missing sha or object gives an error wrapping
// ErrTreeUnavailable.
func (s *Syncer) Files(sha, dir string) (map[string][]byte, error) {
	repo := s.repo
	if repo == nil {
		r, err := git.PlainOpen(s.dir)
		if err != nil {
			return nil, readError("open clone", err)
		}
		repo = r
	}
	if !plumbing.IsHash(sha) {
		return nil, fmt.Errorf("%w: invalid sha %q", ErrTreeUnavailable, sha)
	}
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		return nil, readError("commit "+sha, err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, readError("tree of "+sha, err)
	}

	dir = path.Clean(strings.TrimPrefix(filepath.ToSlash(dir), "/"))
	w := &walker{repo: repo, base: dir, files: map[string][]byte{},
		maxFile: s.opts.MaxFileSize, maxTotal: s.opts.MaxTotalSize}
	if dir != "." {
		if tree, err = w.subtree(tree, dir); err != nil {
			return nil, err
		}
	}
	if err := w.walk(tree, ""); err != nil {
		return nil, err
	}
	if len(w.problems) > 0 {
		return nil, &CommitError{Issues: w.problems}
	}
	return w.files, nil
}

type walker struct {
	repo              *git.Repository
	base              string
	files             map[string][]byte
	problems          []quadlet.Issue
	maxFile, maxTotal int64
	total             int64
	overTotal         bool
}

func commitError(file, msg string) *CommitError {
	return &CommitError{Issues: []quadlet.Issue{{File: file, Msg: msg}}}
}

// subtree resolves dir inside root one component at a time, so that a missing or
// non-directory component is a commit error rather than an unavailable tree.
func (w *walker) subtree(root *object.Tree, dir string) (*object.Tree, error) {
	cur := root
	parts := strings.Split(dir, "/")
	for i, name := range parts {
		at := strings.Join(parts[:i+1], "/")
		var found *object.TreeEntry
		for j := range cur.Entries {
			if cur.Entries[j].Name != name {
				continue
			}
			if found != nil {
				return nil, commitError(at, "duplicate tree entry")
			}
			found = &cur.Entries[j]
		}
		switch {
		case found == nil:
			return nil, commitError(dir, "path not found in commit")
		case found.Mode != filemode.Dir:
			return nil, commitError(at, "path is not a directory")
		}
		sub, err := w.repo.TreeObject(found.Hash)
		if err != nil {
			if w.wrongType(found.Hash, err) {
				return nil, commitError(at, "entry has the wrong object type")
			}
			return nil, readError(at, err)
		}
		cur = sub
	}
	return cur, nil
}

// wrongType reports whether err, from reading object h as a tree or blob, is because h
// exists as another type of object. go-git reports that as a missing object.
func (w *walker) wrongType(h plumbing.Hash, err error) bool {
	return errors.Is(err, plumbing.ErrObjectNotFound) && w.repo.Storer.HasEncodedObject(h) == nil
}

func (w *walker) fullPath(rel string) string {
	if w.base == "." {
		return rel
	}
	return w.base + "/" + rel
}

func (w *walker) problem(rel, msg string) {
	w.problems = append(w.problems, quadlet.Issue{File: w.fullPath(rel), Msg: msg})
}

func (w *walker) walk(tree *object.Tree, prefix string) error {
	seen := make(map[string]bool, len(tree.Entries))
	for _, e := range tree.Entries {
		rel := e.Name
		if prefix != "" {
			rel = prefix + "/" + e.Name
		}
		if msg := quadlet.CheckName(e.Name); msg != "" {
			// the name itself is unsafe, so report the directory holding it
			at := w.base
			if prefix != "" {
				at = w.fullPath(prefix)
			}
			w.problems = append(w.problems, quadlet.Issue{File: at, Msg: msg})
			continue
		}
		if seen[e.Name] {
			w.problem(rel, "duplicate tree entry")
			continue
		}
		seen[e.Name] = true
		switch e.Mode {
		case filemode.Dir:
			sub, err := w.repo.TreeObject(e.Hash)
			if err != nil {
				if w.wrongType(e.Hash, err) {
					w.problem(rel, "entry has the wrong object type")
					continue
				}
				return readError(w.fullPath(rel), err)
			}
			if err := w.walk(sub, rel); err != nil {
				return err
			}
		case filemode.Symlink:
			w.problem(rel, "symlinks are not supported")
		case filemode.Submodule:
			w.problem(rel, "submodules are not supported")
		case filemode.Regular, filemode.Executable, filemode.Deprecated:
			if err := w.readFile(rel, e.Hash); err != nil {
				return err
			}
		default:
			w.problem(rel, "unsupported file mode "+e.Mode.String())
		}
	}
	return nil
}

// readFile reads blob h into w.files[rel], unless it or the running total is over the
// size limits.
func (w *walker) readFile(rel string, h plumbing.Hash) error {
	blob, err := w.repo.BlobObject(h)
	if err != nil {
		if w.wrongType(h, err) {
			w.problem(rel, "entry has the wrong object type")
			return nil
		}
		return readError(w.fullPath(rel), err)
	}
	if blob.Size > w.maxFile {
		w.problem(rel, fmt.Sprintf("file is %d bytes, over the %d byte limit", blob.Size, w.maxFile))
		return nil
	}
	w.total += blob.Size
	if w.total > w.maxTotal {
		if !w.overTotal {
			w.overTotal = true
			w.problems = append(w.problems, quadlet.Issue{File: w.base,
				Msg: fmt.Sprintf("files are over the %d byte total limit", w.maxTotal)})
		}
		return nil
	}
	r, err := blob.Reader()
	if err != nil {
		return readError(w.fullPath(rel), err)
	}
	defer r.Close() //nolint:errcheck // read-only
	data, err := io.ReadAll(io.LimitReader(r, w.maxFile+1))
	if err != nil {
		return readError(w.fullPath(rel), err)
	}
	w.files[rel] = data
	return nil
}
