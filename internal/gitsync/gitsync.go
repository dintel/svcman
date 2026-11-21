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
	"strconv"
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

	"github.com/dima/svcman/internal/config"
)

// DefaultTimeout bounds a single Sync call.
const DefaultTimeout = 2 * time.Minute

const (
	remoteName     = "origin"
	repoDirName    = "repo.git"
	knownHosts     = "known_hosts"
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

// Problem is one reason a commit can't be applied.
type Problem struct {
	Path string
	Msg  string
}

// CommitError means the commit itself is unusable (missing path, symlinks, submodules).
// The worker rejects such a commit instead of retrying it.
type CommitError struct {
	Problems []Problem
}

func (e *CommitError) Error() string {
	msgs := make([]string, 0, len(e.Problems))
	for _, p := range e.Problems {
		msgs = append(msgs, p.Path+": "+p.Msg)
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
	Logger  *slog.Logger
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
	if err := os.MkdirAll(s.opts.StateDir, 0o755); err != nil { //nolint:gosec // state dir is world-readable by design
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
		khPath := filepath.Join(s.opts.StateDir, knownHosts)
		if _, err := os.Stat(khPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ErrHostKeysNotTrusted
			}
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		ep, err := transport.NewEndpoint(s.opts.Repo.URL)
		if err != nil {
			return nil, fmt.Errorf("parse repo url: %w", err)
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
		port := ep.Port
		if port == 0 {
			port = 22
		}
		keys.HostKeyCallback = db.HostKeyCallback()
		// ep.Host keeps the brackets of an IPv6 literal ("[::1]"), so plain concatenation
		// gives the known_hosts form; net.JoinHostPort would bracket it twice
		keys.HostKeyAlgorithms = db.HostKeyAlgorithms(ep.Host + ":" + strconv.Itoa(port))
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
// slash-separated paths relative to dir. A missing dir, symlinks, submodules and unsafe
// entry names give a *CommitError; a missing sha or object gives an error wrapping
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
	if dir != "." {
		entry, err := tree.FindEntry(dir)
		switch {
		case errors.Is(err, object.ErrEntryNotFound), errors.Is(err, object.ErrDirectoryNotFound):
			return nil, &CommitError{Problems: []Problem{{Path: dir, Msg: "path not found in commit"}}}
		case err != nil:
			return nil, readError(dir, err)
		case entry.Mode != filemode.Dir:
			return nil, &CommitError{Problems: []Problem{{Path: dir, Msg: "path is not a directory"}}}
		}
		if tree, err = repo.TreeObject(entry.Hash); err != nil {
			return nil, readError(dir, err)
		}
	}

	w := &walker{repo: repo, base: dir, files: map[string][]byte{}}
	if err := w.walk(tree, ""); err != nil {
		return nil, err
	}
	if len(w.problems) > 0 {
		return nil, &CommitError{Problems: w.problems}
	}
	return w.files, nil
}

// badName returns why a tree entry name can't be mirrored to disk, or "" if it can. git
// itself never creates such names, but a crafted tree object can hold them, and they
// would let a path escape the target dir.
func badName(name string) string {
	switch {
	case name == "", name == ".", name == "..", strings.EqualFold(name, ".git"):
		return fmt.Sprintf("invalid file name %q", name)
	case strings.ContainsAny(name, "/\\\x00"):
		return fmt.Sprintf("file name %q contains a path separator or NUL", name)
	}
	return ""
}

type walker struct {
	repo     *git.Repository
	base     string
	files    map[string][]byte
	problems []Problem
}

func (w *walker) fullPath(rel string) string {
	if w.base == "." {
		return rel
	}
	return w.base + "/" + rel
}

func (w *walker) walk(tree *object.Tree, prefix string) error {
	for _, e := range tree.Entries {
		rel := e.Name
		if prefix != "" {
			rel = prefix + "/" + e.Name
		}
		if msg := badName(e.Name); msg != "" {
			// the name itself is unsafe, so report the directory holding it
			at := w.base
			if prefix != "" {
				at = w.fullPath(prefix)
			}
			w.problems = append(w.problems, Problem{Path: at, Msg: msg})
			continue
		}
		switch e.Mode {
		case filemode.Dir:
			sub, err := w.repo.TreeObject(e.Hash)
			if err != nil {
				return readError(w.fullPath(rel), err)
			}
			if err := w.walk(sub, rel); err != nil {
				return err
			}
		case filemode.Symlink:
			w.problems = append(w.problems, Problem{Path: w.fullPath(rel), Msg: "symlinks are not supported"})
		case filemode.Submodule:
			w.problems = append(w.problems, Problem{Path: w.fullPath(rel), Msg: "submodules are not supported"})
		case filemode.Regular, filemode.Executable, filemode.Deprecated:
			data, err := w.readBlob(e.Hash)
			if err != nil {
				return readError(w.fullPath(rel), err)
			}
			w.files[rel] = data
		default:
			w.problems = append(w.problems, Problem{Path: w.fullPath(rel), Msg: "unsupported file mode " + e.Mode.String()})
		}
	}
	return nil
}

func (w *walker) readBlob(h plumbing.Hash) ([]byte, error) {
	blob, err := w.repo.BlobObject(h)
	if err != nil {
		return nil, err
	}
	r, err := blob.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close() //nolint:errcheck // read-only
	return io.ReadAll(r)
}
