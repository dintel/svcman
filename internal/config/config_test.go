package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFile writes content to dir/name with the given mode and returns its path.
func writeFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // bypass umask
		t.Fatal(err)
	}
	return p
}

func loadString(t *testing.T, content string) *Config {
	t.Helper()
	p := writeFile(t, t.TempDir(), "config.yaml", content, 0o600)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func TestLoadDefaults(t *testing.T) {
	cfg := loadString(t, "repo:\n  url: git@example.com:org/repo.git\n  auth:\n    ssh_key_file: /etc/svcman/id\n")
	if cfg.Repo.Branch != "main" || cfg.Repo.Path != "." || cfg.Repo.Auth.TokenUser != "x-access-token" {
		t.Errorf("repo defaults: %+v", cfg.Repo)
	}
	if cfg.PollInterval != 60*time.Second {
		t.Errorf("poll_interval = %s", cfg.PollInterval)
	}
	if cfg.TargetDir != "/etc/containers/systemd" || cfg.StateDir != "/var/lib/svcman" {
		t.Errorf("dirs: %q %q", cfg.TargetDir, cfg.StateDir)
	}
	if cfg.Webhook.Listen != "" || cfg.Webhook.SecretFile != "" {
		t.Errorf("webhook should be empty: %+v", cfg.Webhook)
	}
}

func TestLoadFull(t *testing.T) {
	dir := t.TempDir()
	key := writeFile(t, dir, "id", "key", 0o600)
	secret := writeFile(t, dir, "secret", "s3cret", 0o600)
	cfg := loadString(t, `
repo:
  url: ssh://git@example.com:2222/org/repo.git
  branch: prod
  path: system
  auth:
    ssh_key_file: `+key+`
poll_interval: 5m
webhook:
  listen: 127.0.0.1:9000
  secret_file: `+secret+`
target_dir: /srv/quadlets
state_dir: /srv/state
`)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Repo.Branch != "prod" || cfg.Repo.Path != "system" || cfg.PollInterval != 5*time.Minute ||
		cfg.Webhook.Listen != "127.0.0.1:9000" || cfg.TargetDir != "/srv/quadlets" || cfg.StateDir != "/srv/state" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}

func TestLoadHTTPSToken(t *testing.T) {
	tok := writeFile(t, t.TempDir(), "token", "abc", 0o600)
	cfg := loadString(t, "repo:\n  url: https://example.com/org/repo.git\n  auth:\n    token_file: "+tok+"\n    token_user: oauth2\n")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Repo.Auth.TokenUser != "oauth2" {
		t.Errorf("token_user = %q", cfg.Repo.Auth.TokenUser)
	}
}

func TestLoadErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: expected error")
	}
	for name, content := range map[string]string{
		"unknown top-level": "repo:\n  url: x\nbogus: 1\n",
		"unknown nested":    "repo:\n  url: x\n  auth:\n    password: x\n",
		"bad duration":      "poll_interval: soon\n",
		"bad yaml":          "repo: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := writeFile(t, t.TempDir(), "c.yaml", content, 0o600)
			if _, err := Load(p); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestLoadEmptyFile(t *testing.T) {
	cfg := loadString(t, "")
	if cfg.Repo.Branch != DefaultBranch {
		t.Errorf("defaults not applied on empty file")
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "repo.url is required") {
		t.Errorf("Validate = %v", err)
	}
}

func TestClassifyURL(t *testing.T) {
	tests := []struct {
		url  string
		want URLKind
	}{
		{"ssh://git@example.com/org/repo.git", URLSSH},
		{"ssh://git@example.com:2222/org/repo.git", URLSSH},
		{"git@example.com:org/repo.git", URLSSH},
		{"example.com:org/repo.git", URLSSH},
		{"https://example.com/org/repo.git", URLHTTPS},
		{"http://example.com/org/repo.git", URLInvalid},
		{"file:///srv/repo.git", URLInvalid},
		{"git://example.com/repo.git", URLInvalid},
		{"/srv/repo.git", URLInvalid},
		{"./repo", URLInvalid},
		{"repo", URLInvalid},
		{"C:repo", URLInvalid},
		{"ssh://", URLInvalid},
		{"https://", URLInvalid},
		{"", URLInvalid},
	}
	for _, tt := range tests {
		if got := ClassifyURL(tt.url); got != tt.want {
			t.Errorf("ClassifyURL(%q) = %v, want %v", tt.url, got, tt.want)
		}
	}
}

func TestValidateErrors(t *testing.T) {
	dir := t.TempDir()
	key := writeFile(t, dir, "id", "key", 0o600)
	tok := writeFile(t, dir, "token", "tok", 0o600)
	empty := writeFile(t, dir, "empty", "", 0o600)
	missing := filepath.Join(dir, "missing")

	// valid returns a config that passes validation
	valid := func() *Config {
		c := &Config{Repo: Repo{URL: "git@example.com:org/repo.git", Auth: Auth{SSHKeyFile: key}}}
		c.applyDefaults()
		return c
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("baseline config invalid: %v", err)
	}

	tests := []struct {
		name   string
		modify func(c *Config)
		want   string
	}{
		{"url missing", func(c *Config) { c.Repo.URL = "" }, "repo.url is required"},
		{"url local path", func(c *Config) { c.Repo.URL = "/srv/repo.git" }, "must be an ssh:// URL"},
		{"url file", func(c *Config) { c.Repo.URL = "file:///srv/repo.git" }, "must be an ssh:// URL"},
		{"url http", func(c *Config) { c.Repo.URL = "http://example.com/r.git" }, "must be an ssh:// URL"},
		{"no auth", func(c *Config) { c.Repo.Auth.SSHKeyFile = "" }, "exactly one of"},
		{"both auth", func(c *Config) { c.Repo.Auth.TokenFile = tok }, "mutually exclusive"},
		{"ssh key with https", func(c *Config) { c.Repo.URL = "https://example.com/r.git" }, "ssh_key_file requires an ssh"},
		{"token with ssh", func(c *Config) {
			c.Repo.Auth = Auth{TokenFile: tok, TokenUser: DefaultTokenUser}
		}, "token_file requires an https"},
		{"token with ssh scheme", func(c *Config) {
			c.Repo.URL = "ssh://git@example.com/r.git"
			c.Repo.Auth = Auth{TokenFile: tok, TokenUser: DefaultTokenUser}
		}, "token_file requires an https"},
		{"key missing", func(c *Config) { c.Repo.Auth.SSHKeyFile = missing }, "repo.auth.ssh_key_file"},
		{"key empty", func(c *Config) { c.Repo.Auth.SSHKeyFile = empty }, "is empty"},
		{"key is dir", func(c *Config) { c.Repo.Auth.SSHKeyFile = dir }, "not a regular file"},
		{"token empty", func(c *Config) {
			c.Repo.URL = "https://example.com/r.git"
			c.Repo.Auth = Auth{TokenFile: empty, TokenUser: DefaultTokenUser}
		}, "repo.auth.token_file"},
		{"secret missing", func(c *Config) {
			c.Webhook = Webhook{Listen: ":9000", SecretFile: missing}
		}, "webhook.secret_file"},
		{"secret empty", func(c *Config) {
			c.Webhook = Webhook{Listen: ":9000", SecretFile: empty}
		}, "is empty"},
		{"listen without secret", func(c *Config) { c.Webhook.Listen = ":9000" }, "webhook.secret_file is required"},
		{"poll too short", func(c *Config) { c.PollInterval = 9 * time.Second }, "poll_interval"},
		{"empty branch", func(c *Config) { c.Repo.Branch = "" }, "repo.branch"},
		{"relative target", func(c *Config) { c.TargetDir = "etc/containers" }, "target_dir"},
		{"relative state", func(c *Config) { c.StateDir = "state" }, "state_dir"},
		{"absolute repo path", func(c *Config) { c.Repo.Path = "/system" }, "must be relative"},
		{"dotdot repo path", func(c *Config) { c.Repo.Path = "system/../.." }, "must not contain a .. component"},
		{"leading dotdot", func(c *Config) { c.Repo.Path = "../x" }, "must not contain a .. component"},
		{"empty repo path", func(c *Config) { c.Repo.Path = "" }, "repo.path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := valid()
			tt.modify(c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	c := &Config{}
	c.applyDefaults()
	c.PollInterval = time.Second
	c.TargetDir = "rel"
	err := c.Validate()
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"repo.url is required", "exactly one of", "poll_interval", "target_dir"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestValidRepoPaths(t *testing.T) {
	for _, p := range []string{".", "system", "system/", "./system", "a/b/c", "a..b"} {
		if err := checkRepoPath(p); err != nil {
			t.Errorf("checkRepoPath(%q) = %v", p, err)
		}
	}
}

func TestWarnings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeFile(t, dir, "config.yaml", "repo:\n  url: git@example.com:o/r.git\n", 0o644)
	key := writeFile(t, dir, "id", "key", 0o640)
	secret := writeFile(t, dir, "secret", "s", 0o600)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Repo.Auth.SSHKeyFile = key
	cfg.Webhook.SecretFile = secret
	w := cfg.Warnings()
	if len(w) != 2 {
		t.Fatalf("want 2 warnings, got %v", w)
	}
	if !strings.Contains(w[0], "config file") || !strings.Contains(w[0], "0644") {
		t.Errorf("config warning: %q", w[0])
	}
	if !strings.Contains(w[1], "ssh_key_file") || !strings.Contains(w[1], "0640") {
		t.Errorf("key warning: %q", w[1])
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("warnings must not fail validation: %v", err)
	}
}

func TestWarningsUnderHome(t *testing.T) {
	cfg := &Config{Repo: Repo{Auth: Auth{SSHKeyFile: "/root/.ssh/id_ed25519", TokenFile: "/home/user/token"}}}
	cfg.Webhook.SecretFile = "/homework/secret" // not under /home
	w := cfg.Warnings()
	if len(w) != 2 {
		t.Fatalf("want 2 warnings, got %v", w)
	}
	for i, want := range []string{"ssh_key_file /root/", "token_file /home/"} {
		if !strings.Contains(w[i], want) || !strings.Contains(w[i], "ProtectHome") {
			t.Errorf("warning %d = %q, want %q", i, w[i], want)
		}
	}
}

func TestWarningsNone(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeFile(t, dir, "config.yaml", "", 0o600)
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}
