//go:build windows

package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func permissionErrors(err error) []*PermissionError {
	var out []*PermissionError
	if pe, ok := err.(*PermissionError); ok {
		return append(out, pe)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			out = append(out, permissionErrors(e)...)
		}
	}
	return out
}

func runIcacls(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
		t.Fatalf("icacls %v: %v\n%s", args, err, out)
	}
}

func TestCheckPrivateRefusesExtraGrantAndPrintedFixWorks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ace_harness")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(cfg, []byte(`{"api_key":"sk-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// BUILTIN\Users (S-1-5-32-545) gets read access to the directory and,
	// through inheritance, the config file.
	runIcacls(t, dir, "/grant", "*S-1-5-32-545:(OI)(CI)R")

	err := CheckPrivate(dir)
	if err == nil {
		t.Fatal("expected CheckPrivate to refuse a directory readable by Users")
	}
	if !strings.Contains(err.Error(), "S-1-5-32-545") || !strings.Contains(err.Error(), "icacls") {
		t.Fatalf("error should name the account and print the fix: %v", err)
	}
	perrs := permissionErrors(err)
	if len(perrs) != 2 {
		t.Fatalf("expected problems for both the directory and the config file, got %d: %v", len(perrs), err)
	}

	for _, pe := range perrs {
		for _, argv := range pe.Fix {
			if argv[0] != "icacls" {
				t.Fatalf("unexpected fix command %v", argv)
			}
			runIcacls(t, argv[1:]...)
		}
		if pe.Path == dir {
			// The directory fix alone must also fix the inherited file entry.
			break
		}
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("printed fix did not restrict access: %v", err)
	}
	if _, err := os.ReadFile(cfg); err != nil {
		t.Fatalf("owner lost access after the fix: %v", err)
	}
}

func TestCheckPrivateRefusesExplicitFileGrant(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ace_harness")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Make the directory private first so only the file grant is at issue.
	err := CheckPrivate(dir)
	for _, pe := range permissionErrors(err) {
		for _, argv := range pe.Fix {
			runIcacls(t, argv[1:]...)
		}
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("directory should be private now: %v", err)
	}
	cfg := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(cfg, []byte(`{"api_key":"sk-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runIcacls(t, cfg, "/grant", "*S-1-1-0:R") // Everyone

	err = CheckPrivate(dir)
	perrs := permissionErrors(err)
	if len(perrs) != 1 || perrs[0].Path != cfg {
		t.Fatalf("expected exactly the config file to be refused, got %v", err)
	}
	var pe *PermissionError
	if !errors.As(err, &pe) {
		t.Fatal("errors.As should find the PermissionError")
	}
	for _, argv := range pe.Fix {
		runIcacls(t, argv[1:]...)
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("printed fix did not restrict the file: %v", err)
	}
}

func TestCheckPrivateIgnoresMissingPaths(t *testing.T) {
	if err := CheckPrivate(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("missing harness should not be a permission error: %v", err)
	}
}

func TestJunctionIntoHarnessIsDetected(t *testing.T) {
	root := t.TempDir()
	harness := filepath.Join(root, ".ace_harness")
	sessions := filepath.Join(harness, "sessions", "s1")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(sessions, "events.jsonl")
	if err := os.WriteFile(events, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(outside, "j")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, filepath.Join(harness, "sessions")).CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v\n%s", err, out)
	}

	if !IsInsideHarnessDir(harness, filepath.Join(junction, "s1", "events.jsonl")) {
		t.Fatal("file reached through a junction into the harness must be detected")
	}
	if !IsInsideHarnessDir(harness, filepath.Join(junction, "s1", "new.png")) {
		t.Fatal("nonexistent file under a junction into the harness must be detected")
	}
	if !IsInsideHarnessDir(harness, junction) {
		t.Fatal("the junction itself must be detected")
	}

	plain := filepath.Join(outside, "plain.png")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !canSkipIdentityWalk(plain) {
		t.Fatal("a single-link local file should take the fast path")
	}
	if IsInsideHarnessDir(harness, plain) {
		t.Fatal("an unrelated file must not be reported inside the harness")
	}
	linked := filepath.Join(outside, "linked.png")
	if err := os.Link(events, linked); err != nil {
		t.Skipf("cannot create hard link: %v", err)
	}
	if canSkipIdentityWalk(linked) {
		t.Fatal("a file with two links must not take the fast path")
	}
	if !IsInsideHarnessDir(harness, linked) {
		t.Fatal("hard link to a harness file must be detected")
	}
}

func TestSymlinkedHarnessRootIsWalked(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real-harness")
	if err := os.MkdirAll(filepath.Join(real, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(real, "sessions", "events.jsonl")
	if err := os.WriteFile(secret, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, ".ace_harness")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", harness, real).CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v\n%s", err, out)
	}
	linked := filepath.Join(root, "linked.png")
	if err := os.Link(secret, linked); err != nil {
		t.Skipf("cannot create hard link: %v", err)
	}
	info, err := os.Stat(linked)
	if err != nil {
		t.Fatal(err)
	}
	if !ReferencesHarnessFile(harness, info) {
		t.Fatal("walk must follow a junctioned harness root")
	}
}

func TestCheckPrivateRefusesInheritOnlyUntrustedGrantAndAllowsCreatorOwner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ace_harness")
	if err := EnsureHarnessDir(dir); err != nil {
		t.Fatalf("EnsureHarnessDir: %v", err)
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("EnsureHarnessDir should produce a private directory: %v", err)
	}

	// CREATOR OWNER (S-1-3-0) as an inherit-only ACE is benign on directories.
	runIcacls(t, dir, "/grant", "*S-1-3-0:(OI)(CI)(IO)F")
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("CREATOR OWNER inherit-only ACE must be allowed: %v", err)
	}

	// An inherit-only ACE for Everyone (S-1-1-0) and an explicit grant for Users
	// (S-1-5-32-545) would expose every newly created session log and future
	// config.json, so CheckPrivate must refuse both and clear them without /reset.
	runIcacls(t, dir, "/grant", "*S-1-1-0:(OI)(CI)(IO)R", "*S-1-5-32-545:(OI)(CI)R")
	err := CheckPrivate(dir)
	if err == nil || !strings.Contains(err.Error(), "S-1-1-0") || !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Fatalf("expected inherit-only Everyone and Users grants to be refused, got: %v", err)
	}
	perrs := permissionErrors(err)
	if len(perrs) != 1 {
		t.Fatalf("expected 1 PermissionError, got %d: %v", len(perrs), err)
	}
	for _, argv := range perrs[0].Fix {
		for _, a := range argv {
			if strings.EqualFold(a, "/reset") {
				t.Fatalf("ordinary fix should not emit /reset: %v", perrs[0].Fix)
			}
		}
		runIcacls(t, argv[1:]...)
	}
	if err := CheckPrivate(dir); err != nil {
		t.Fatalf("printed fix did not clear inherit-only Everyone grant: %v", err)
	}
}

func TestEnsureHarnessDirLocksDownBroadParentACL(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "shared_parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	// Grant Users read access on the parent so children would inherit it unless locked down.
	runIcacls(t, parent, "/grant", "*S-1-5-32-545:(OI)(CI)R")

	harness := filepath.Join(parent, ".ace_harness")
	if err := EnsureHarnessDir(harness); err != nil {
		t.Fatalf("EnsureHarnessDir: %v", err)
	}
	if err := CheckPrivate(harness); err != nil {
		t.Fatalf("EnsureHarnessDir did not restrict inherited parent ACL: %v", err)
	}
	cfgPath := filepath.Join(harness, ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-or-private"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := CheckPrivate(harness); err != nil {
		t.Fatalf("new file inside locked-down harness dir did not inherit private ACL: %v", err)
	}
}

func TestQuoteArgWindowsSafety(t *testing.T) {
	if got := quoteArg(`C:\Users\a$(whoami)\.ace_harness`); got != `'C:\Users\a$(whoami)\.ace_harness'` {
		t.Fatalf("PowerShell metachars must use single quotes, got %s", got)
	}
	if got := quoteArg(`C:\Users\o'neil$1\.ace_harness`); got != `'C:\Users\o''neil$1\.ace_harness'` {
		t.Fatalf("single quotes inside single-quoted arg must double, got %s", got)
	}
	if got := quoteArg(`C:\Users\%TEMP%\.ace_harness`); got != `'C:\Users\%TEMP%\.ace_harness'` {
		t.Fatalf("percent expansion must use single quotes, got %s", got)
	}
	if got := quoteArg(`C:\Users\Alice Smith\`); got != `"C:\Users\Alice Smith\\"` {
		t.Fatalf("trailing backslash inside double quotes must double, got %s", got)
	}
}
