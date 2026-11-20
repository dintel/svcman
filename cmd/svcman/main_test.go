package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		{name: "run stub", args: []string{"run"}, wantCode: exitError, wantStderr: "svcman run: not implemented"},
		{name: "run with config", args: []string{"run", "-config", "/tmp/x.yaml"}, wantCode: exitError, wantStderr: "not implemented"},
		{name: "trust-host missing config", args: []string{"trust-host", "-config", "/nonexistent/svcman.yaml"}, wantCode: exitError, wantStderr: "svcman trust-host: read config"},
		{name: "status stub", args: []string{"status"}, wantCode: exitError, wantStderr: "svcman status: not implemented"},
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
