// Package config loads and validates the svcman configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// defaults applied by Load
const (
	DefaultBranch       = "main"
	DefaultPath         = "."
	DefaultTokenUser    = "x-access-token"
	DefaultPollInterval = 60 * time.Second
	DefaultTargetDir    = "/etc/containers/systemd"
	DefaultStateDir     = "/var/lib/svcman"

	// MinPollInterval is the shortest allowed poll interval.
	MinPollInterval = 10 * time.Second
)

// Config is the svcman configuration.
type Config struct {
	Repo         Repo          `yaml:"repo"`
	PollInterval time.Duration `yaml:"poll_interval"`
	Webhook      Webhook       `yaml:"webhook"`
	TargetDir    string        `yaml:"target_dir"`
	StateDir     string        `yaml:"state_dir"`

	// path is the file the config was loaded from, used for permission warnings
	path string
}

// Repo describes the managed git repository.
type Repo struct {
	URL    string `yaml:"url"`
	Branch string `yaml:"branch"`
	// Path is the directory inside the repo that is mirrored into TargetDir.
	Path string `yaml:"path"`
	Auth Auth   `yaml:"auth"`
}

// Auth holds the repo credentials. Exactly one of SSHKeyFile and TokenFile is set.
type Auth struct {
	SSHKeyFile string `yaml:"ssh_key_file"`
	TokenFile  string `yaml:"token_file"`
	TokenUser  string `yaml:"token_user"`
}

// Webhook configures the optional webhook listener.
type Webhook struct {
	Listen     string `yaml:"listen"`
	SecretFile string `yaml:"secret_file"`
}

// URLKind is the transport class of a repo URL.
type URLKind int

// URL kinds
const (
	URLInvalid URLKind = iota
	URLSSH
	URLHTTPS
)

// scpRe matches scp-style ssh URLs such as git@host:org/repo.git.
var scpRe = regexp.MustCompile(`^(?:[^@/:\s]+@)?[^@/:\s]+:[^\s]*$`)

// ClassifyURL reports whether u is an ssh (ssh:// or scp-style) or https URL.
func ClassifyURL(u string) URLKind {
	switch {
	case strings.HasPrefix(u, "ssh://"):
		if len(u) > len("ssh://") {
			return URLSSH
		}
		return URLInvalid
	case strings.HasPrefix(u, "https://"):
		if len(u) > len("https://") {
			return URLHTTPS
		}
		return URLInvalid
	case strings.Contains(u, "://"):
		return URLInvalid
	case scpRe.MatchString(u):
		// a single-letter "host" is a windows drive letter, not a host
		host := u[strings.Index(u, "@")+1 : strings.Index(u, ":")]
		if len(host) < 2 {
			return URLInvalid
		}
		return URLSSH
	}
	return URLInvalid
}

// Load reads the config at path, rejecting unknown fields, and applies defaults.
// It does not validate; call Validate for that.
func Load(p string) (*Config, error) {
	data, err := os.ReadFile(p) //nolint:gosec // config path comes from the operator
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %s: %w", p, err)
	}
	cfg.path = p
	cfg.applyDefaults()
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Repo.Branch == "" {
		c.Repo.Branch = DefaultBranch
	}
	if c.Repo.Path == "" {
		c.Repo.Path = DefaultPath
	}
	if c.Repo.Auth.TokenUser == "" {
		c.Repo.Auth.TokenUser = DefaultTokenUser
	}
	if c.PollInterval == 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.TargetDir == "" {
		c.TargetDir = DefaultTargetDir
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
}

// Validate checks the config and returns all problems joined into one error.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	kind := URLInvalid
	if c.Repo.URL == "" {
		add("repo.url is required")
	} else {
		kind = ClassifyURL(c.Repo.URL)
		if kind == URLInvalid {
			add("repo.url %q must be an ssh:// URL, an scp-style ssh URL (user@host:path) or an https:// URL", c.Repo.URL)
		}
	}

	a := c.Repo.Auth
	switch {
	case a.SSHKeyFile == "" && a.TokenFile == "":
		add("exactly one of repo.auth.ssh_key_file and repo.auth.token_file is required")
	case a.SSHKeyFile != "" && a.TokenFile != "":
		add("repo.auth.ssh_key_file and repo.auth.token_file are mutually exclusive")
	case a.SSHKeyFile != "" && kind == URLHTTPS:
		add("repo.auth.ssh_key_file requires an ssh repo.url")
	case a.TokenFile != "" && kind == URLSSH:
		add("repo.auth.token_file requires an https repo.url")
	}
	for _, f := range []struct{ key, path string }{
		{"repo.auth.ssh_key_file", a.SSHKeyFile},
		{"repo.auth.token_file", a.TokenFile},
		{"webhook.secret_file", c.Webhook.SecretFile},
	} {
		if f.path == "" {
			continue
		}
		if err := checkNonEmptyFile(f.path); err != nil {
			add("%s: %w", f.key, err)
		}
	}

	if c.Repo.Branch == "" {
		add("repo.branch must not be empty")
	}
	if c.PollInterval < MinPollInterval {
		add("poll_interval %s is below the minimum of %s", c.PollInterval, MinPollInterval)
	}
	if c.Webhook.Listen != "" && c.Webhook.SecretFile == "" {
		add("webhook.secret_file is required when webhook.listen is set")
	}
	if !filepath.IsAbs(c.TargetDir) {
		add("target_dir %q must be an absolute path", c.TargetDir)
	}
	if !filepath.IsAbs(c.StateDir) {
		add("state_dir %q must be an absolute path", c.StateDir)
	}
	if err := checkRepoPath(c.Repo.Path); err != nil {
		add("repo.path: %w", err)
	}
	return errors.Join(errs...)
}

// Warnings returns non-fatal problems: the config or a secret file being
// group/world-readable, or living under /root or /home (hidden from the service
// by ProtectHome=yes).
func (c *Config) Warnings() []string {
	var warns []string
	for _, f := range []struct{ key, path string }{
		{"config file", c.path},
		{"repo.auth.ssh_key_file", c.Repo.Auth.SSHKeyFile},
		{"repo.auth.token_file", c.Repo.Auth.TokenFile},
		{"webhook.secret_file", c.Webhook.SecretFile},
	} {
		if f.path == "" {
			continue
		}
		if fi, err := os.Stat(f.path); err == nil && fi.Mode().Perm()&0o077 != 0 {
			warns = append(warns, fmt.Sprintf("%s %s is accessible by group or others (mode %04o); use 0600",
				f.key, f.path, fi.Mode().Perm()))
		}
		if underHome(f.path) {
			warns = append(warns, fmt.Sprintf("%s %s is under /root or /home, which the service can't read (ProtectHome=yes); move it to /etc/svcman/",
				f.key, f.path))
		}
	}
	return warns
}

func underHome(p string) bool {
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	for _, dir := range []string{"/root", "/home"} {
		if abs == dir || strings.HasPrefix(abs, dir+"/") {
			return true
		}
	}
	return false
}

func checkNonEmptyFile(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Size() == 0 {
		return fmt.Errorf("%s is empty", p)
	}
	return nil
}

func checkRepoPath(p string) error {
	if p == "" {
		return errors.New("must not be empty")
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q must be relative", p)
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == ".." {
			return fmt.Errorf("%q must not contain a .. component", p)
		}
	}
	return nil
}
