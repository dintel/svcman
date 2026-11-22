package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const examplePath = "../../dist/config.example.yaml"

// loadExample loads dist/config.example.yaml after applying edit and pointing every
// /etc/svcman/ secret path at a non-empty temp file.
func loadExample(t *testing.T, edit func(string) string) *Config {
	t.Helper()
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	content := edit(string(data))
	for _, name := range []string{"deploy_key", "token", "webhook_secret"} {
		p := writeFile(t, dir, name, "secret", 0o600)
		content = strings.ReplaceAll(content, "/etc/svcman/"+name, p)
	}
	cfg, err := Load(writeFile(t, dir, "config.yaml", content, 0o600))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return cfg
}

func TestExampleConfig(t *testing.T) {
	cfg := loadExample(t, func(s string) string { return s })
	if cfg.Repo.URL != "git@git.example.com:infra/quadlets.git" || cfg.Repo.Branch != "main" || cfg.Repo.Path != "system" {
		t.Errorf("repo: %+v", cfg.Repo)
	}
	if !strings.HasSuffix(cfg.Repo.Auth.SSHKeyFile, "deploy_key") || cfg.Repo.Auth.TokenFile != "" {
		t.Errorf("auth: %+v", cfg.Repo.Auth)
	}
	if cfg.PollInterval != 60*time.Second {
		t.Errorf("poll_interval = %s", cfg.PollInterval)
	}
	if cfg.Webhook.Listen != "" {
		t.Errorf("webhook should be off by default: %+v", cfg.Webhook)
	}
	if cfg.TargetDir != DefaultTargetDir || cfg.StateDir != DefaultStateDir {
		t.Errorf("dirs: %q %q", cfg.TargetDir, cfg.StateDir)
	}
}

// TestExampleConfigAlternatives uncomments the documented https-token and webhook
// settings, so the commented-out keys are checked against the schema too.
func TestExampleConfigAlternatives(t *testing.T) {
	cfg := loadExample(t, func(s string) string {
		r := strings.NewReplacer(
			"url: git@git.example.com:infra/quadlets.git", "url: https://git.example.com/infra/quadlets.git",
			"    ssh_key_file: /etc/svcman/deploy_key\n", "",
			"# token_file:", "token_file:",
			"# token_user:", "token_user:",
			"# webhook:", "webhook:",
			"#   listen:", "  listen:",
			"#   secret_file:", "  secret_file:",
		)
		out := r.Replace(s)
		if out == s {
			t.Fatal("example config has no replaceable lines")
		}
		return out
	})
	a := cfg.Repo.Auth
	if a.SSHKeyFile != "" || !strings.HasSuffix(a.TokenFile, "token") || a.TokenUser != DefaultTokenUser {
		t.Errorf("auth: %+v", a)
	}
	if cfg.Webhook.Listen != "127.0.0.1:8080" || filepath.Base(cfg.Webhook.SecretFile) != "webhook_secret" {
		t.Errorf("webhook: %+v", cfg.Webhook)
	}
}
