package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestValidateClean(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"web/nginx.container":           "[Container]\nImage=nginx\n[Install]\nWantedBy=multi-user.target\n",
		"web/nginx.container.d/10.conf": "[Container]\nPublishPort=80:80\n",
		"web/conf/nginx.conf":           "server {}\n",
		"data.volume":                   "[Volume]\n",
		".git/config":                   "ignored",
	})
	code, stdout, stderr := runArgs(t, "validate", dir)
	if code != exitOK {
		t.Fatalf("exit code = %d, stdout: %s stderr: %s", code, stdout, stderr)
	}
	for _, want := range []string{
		"4 files (2 quadlet, 1 drop-in, 1 support), 2 units: data-volume.service (manual), nginx.service",
		"0 errors, 0 warnings",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout %q does not contain %q", stdout, want)
		}
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"a/web.container":          "[Container]\nImage=nginx\n",
		"b/web.container":          "[Container]\nImage=nginx\n",
		"bad.container":            "[Container]\nImage=x\nnot a key value\n",
		"novol.volume":             "[Container]\n",
		"ghost.container.d/x.conf": "[Container]\nServiceName=boo\n",
		"tpl@.container":           "[Container]\nImage=x\n",
	})
	if err := os.Symlink("bad.container", filepath.Join(dir, "link.container")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runArgs(t, "validate", dir)
	if code != exitError {
		t.Fatalf("exit code = %d, want %d; stdout: %s", code, exitError, stdout)
	}
	for _, want := range []string{
		"b/web.container: duplicate base filename",
		"bad.container:3:",
		"novol.volume: missing [Volume] section",
		"ghost.container.d/x.conf:2: ServiceName= is not allowed in drop-ins",
		"ghost.container.d/x.conf: drop-in has no matching ghost.container",
		"tpl@.container: templates (@) are not supported",
		"link.container: symlinks are not supported",
		"8 errors, 0 warnings",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout %q does not contain %q", stdout, want)
		}
	}
	if !strings.Contains(stderr, "validation failed with 8 errors") {
		t.Errorf("stderr %q missing failure summary", stderr)
	}
}

func TestValidateWarningsOnly(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"web.container":          "[Container]\nImage=nginx\n",
		"db-.container.d/x.conf": "[Container]\nEnvironment=A=1\n",
	})
	code, stdout, stderr := runArgs(t, "validate", dir)
	if code != exitOK {
		t.Fatalf("exit code = %d, stdout: %s stderr: %s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "warning: db-.container.d/x.conf: prefix drop-in") {
		t.Errorf("stdout %q missing warning", stdout)
	}
	if !strings.Contains(stdout, "0 errors, 1 warnings") {
		t.Errorf("stdout %q missing summary", stdout)
	}
}

func TestValidateMissingDir(t *testing.T) {
	code, _, stderr := runArgs(t, "validate", filepath.Join(t.TempDir(), "missing"))
	if code != exitError {
		t.Fatalf("exit code = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr, "no such file or directory") {
		t.Errorf("stderr %q", stderr)
	}
}

func TestValidateNotADir(t *testing.T) {
	dir := writeTree(t, map[string]string{"f": "x"})
	code, _, stderr := runArgs(t, "validate", filepath.Join(dir, "f"))
	if code != exitError || !strings.Contains(stderr, "is not a directory") {
		t.Errorf("code = %d, stderr %q", code, stderr)
	}
}
