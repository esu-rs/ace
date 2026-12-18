//go:build !windows

package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckPrivateRefusesLooseModesAndPrintedFixWorks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ace_harness")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(cfg, []byte(`{"api_key":"sk-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("0700/0600 should pass: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	err := CheckPrivate(dir)
	if err == nil {
		t.Fatal("expected loose modes to be refused")
	}
	msg := err.Error()
	if !strings.Contains(msg, "chmod 700") || !strings.Contains(msg, "chmod 600") {
		t.Fatalf("error should print chmod fixes for both paths: %v", err)
	}
	var perrs []*PermissionError
	for _, e := range err.(interface{ Unwrap() []error }).Unwrap() {
		perrs = append(perrs, e.(*PermissionError))
	}
	for _, pe := range perrs {
		for _, argv := range pe.Fix {
			if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", argv, err, out)
			}
		}
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("printed fix did not restrict access: %v", err)
	}
}

func TestCheckPrivateIgnoresMissingPaths(t *testing.T) {
	if err := CheckPrivate(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("missing harness should not be a permission error: %v", err)
	}
}

func TestSingleLinkFileTakesFastPath(t *testing.T) {
	root := t.TempDir()
	harness := filepath.Join(root, ".ace_harness")
	if err := os.MkdirAll(harness, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(harness, ConfigFileName)
	if err := os.WriteFile(secret, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "plain.png")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !canSkipIdentityWalk(plain) || IsInsideHarnessDir(harness, plain) {
		t.Fatal("a single-link outside file should take the fast path and be outside")
	}
	linked := filepath.Join(root, "linked.png")
	if err := os.Link(secret, linked); err != nil {
		t.Skipf("cannot create hard link: %v", err)
	}
	if canSkipIdentityWalk(linked) || !IsInsideHarnessDir(harness, linked) {
		t.Fatal("hard link to a harness file must be detected")
	}
	symRoot := filepath.Join(root, "sym-harness")
	if err := os.Symlink(harness, symRoot); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	info, err := os.Stat(linked)
	if err != nil {
		t.Fatal(err)
	}
	if !ReferencesHarnessFile(symRoot, info) {
		t.Fatal("walk must follow a symlinked harness root")
	}
}
