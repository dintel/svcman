package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dintel/svcman/internal/state"
)

func runArgs(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunDispatch(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "no subcommand", args: nil, wantCode: exitUsage, wantStderr: "usage: svcman <subcommand>"},
		{name: "unknown subcommand", args: []string{"bogus"}, wantCode: exitUsage, wantStderr: `unknown subcommand "bogus"`},
		{name: "help", args: []string{"help"}, wantCode: exitOK, wantStdout: "subcommands:"},
		{name: "--help", args: []string{"--help"}, wantCode: exitOK, wantStdout: "trust-host"},
		{name: "version", args: []string{"version"}, wantCode: exitOK, wantStdout: "svcman dev"},
		{name: "run missing config", args: []string{"run", "-config", "/nonexistent/svcman.yaml"}, wantCode: exitError, wantStderr: "svcman run: read config"},
		{name: "run extra args", args: []string{"run", "extra"}, wantCode: exitUsage, wantStderr: "unexpected arguments"},
		{name: "trust-host missing config", args: []string{"trust-host", "-config", "/nonexistent/svcman.yaml"}, wantCode: exitError, wantStderr: "svcman trust-host: read config"},
		{name: "status missing config", args: []string{"status", "-config", "/nonexistent/svcman.yaml"}, wantCode: exitError, wantStderr: "svcman status: read config"},
		{name: "validate nonexistent dir", args: []string{"validate", "/nonexistent/svcman-dir"}, wantCode: exitError, wantStderr: "svcman validate:"},
		{name: "validate missing dir", args: []string{"validate"}, wantCode: exitUsage, wantStderr: "expected exactly one directory argument"},
		{name: "validate has no config flag", args: []string{"validate", "-config", "x", "dir"}, wantCode: exitUsage, wantStderr: "flag provided but not defined: -config"},
		{name: "unknown flag", args: []string{"run", "-nope"}, wantCode: exitUsage, wantStderr: "flag provided but not defined: -nope"},
		{name: "extra args", args: []string{"status", "extra"}, wantCode: exitUsage, wantStderr: "unexpected arguments"},
		{name: "subcommand help", args: []string{"run", "-h"}, wantCode: exitOK, wantStderr: "/etc/svcman/config.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runArgs(t, tt.args...)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d (stderr: %s)", code, tt.wantCode, stderr)
			}
			if tt.wantStdout != "" && !strings.Contains(stdout, tt.wantStdout) {
				t.Errorf("stdout %q does not contain %q", stdout, tt.wantStdout)
			}
			if tt.wantStderr != "" && !strings.Contains(stderr, tt.wantStderr) {
				t.Errorf("stderr %q does not contain %q", stderr, tt.wantStderr)
			}
		})
	}
}

func TestConfigFlagPassed(t *testing.T) {
	var got string
	orig := commands
	t.Cleanup(func() { commands = orig })
	commands = []command{{name: "status", usesConfig: true, run: func(_ context.Context, _ env, cfg string, _ []string) error {
		got = cfg
		return nil
	}}}

	if code, _, stderr := runArgs(t, "status"); code != exitOK {
		t.Fatalf("exit code = %d, stderr: %s", code, stderr)
	}
	if got != defaultConfigPath {
		t.Errorf("default config = %q, want %q", got, defaultConfigPath)
	}
	if code, _, _ := runArgs(t, "status", "-config", "/x/c.yaml"); code != exitOK {
		t.Fatalf("exit code = %d", code)
	}
	if got != "/x/c.yaml" {
		t.Errorf("config = %q, want /x/c.yaml", got)
	}
}

func TestTrustHostRejectsHTTPS(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("repo:\n  url: https://example.com/r.git\nstate_dir: "+t.TempDir()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runArgs(t, "trust-host", "-config", cfg)
	if code != exitError || !strings.Contains(stderr, "not an ssh url") {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
}

func TestStatus(t *testing.T) {
	stateDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("repo:\n  url: git@example.com:r.git\nstate_dir: "+stateDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runArgs(t, "status", "-config", cfg)
	if code != exitOK || stdout != "no reconcile has run yet\n" {
		t.Fatalf("fresh host: code = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}

	st := &state.State{LastAppliedSHA: "abc1234", LastAttemptTime: time.Now(), UnitErrors: map[string]string{"a.service": "boom"}}
	if err := st.Save(state.Path(stateDir)); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runArgs(t, "status", "-config", cfg)
	if code != exitOK || !strings.Contains(stdout, "last applied:     abc1234") || !strings.Contains(stdout, "a.service: boom") {
		t.Fatalf("code = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}

	if err := os.WriteFile(state.Path(stateDir), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runArgs(t, "status", "-config", cfg)
	if code != exitError || !strings.Contains(stderr, "parse state") {
		t.Fatalf("corrupt state: code = %d, stderr = %s", code, stderr)
	}
}

func TestRunRejectsInvalidConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("poll_interval: 1s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runArgs(t, "run", "-config", cfg)
	if code != exitError || !strings.Contains(stderr, "invalid config") || !strings.Contains(stderr, "repo.url is required") ||
		!strings.Contains(stderr, "poll_interval 1s is below the minimum") {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
}
