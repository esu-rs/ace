package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSignalExitCode(t *testing.T) {
	if got := signalExitCode(os.Interrupt); got != 130 {
		t.Fatalf("interrupt should exit 130, got %d", got)
	}
	if got := signalExitCode(syscall.SIGTERM); got != 143 {
		t.Fatalf("SIGTERM should exit 143, got %d", got)
	}
}

func TestValidateStartupFlags(t *testing.T) {
	for _, eff := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if err := validateStartupFlags("anthropic/claude-opus-4.6", eff, "openai/gpt-5-mini", eff, nil); err != nil {
			t.Fatalf("expected valid effort %q, got %v", eff, err)
		}
	}
	// Case and surrounding whitespace are normalized via strings.ToLower(strings.TrimSpace(...)).
	if err := validateStartupFlags("anthropic/claude-opus-4.6", "  MAX  ", "openai/gpt-5-mini", "Low", nil); err != nil {
		t.Fatalf("expected case/whitespace-insensitive effort validation to pass, got %v", err)
	}
	if err := validateStartupFlags("m", "high", "r", "low", []string{"./extra-dir"}); err == nil {
		t.Fatal("expected error for unexpected positional arguments")
	}
	if err := validateStartupFlags("", "high", "openai/gpt-5-mini", "low", nil); err == nil {
		t.Fatal("expected error for missing --model")
	}
	if err := validateStartupFlags("m", "ultra", "r", "low", nil); err == nil {
		t.Fatal("expected error for invalid --effort")
	}
	if err := validateStartupFlags("m", "high", "", "low", nil); err == nil {
		t.Fatal("expected error for missing --reviewer-model")
	}
	if err := validateStartupFlags("m", "high", "r", "", nil); err == nil {
		t.Fatal("expected error for missing --reviewer-effort")
	}
}

func TestResolveWorkspaceDirRejectsHarnessDirAndNonDirectories(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()

	got, err := resolveWorkspaceDir(workDir, harnessDir)
	if err != nil || got != filepath.Clean(workDir) {
		t.Fatalf("expected valid workDir %q, got %q err=%v", workDir, got, err)
	}

	if _, err := resolveWorkspaceDir("", harnessDir); err != nil {
		t.Fatalf("expected empty rawDir to resolve current working directory, got %v", err)
	}

	// Non-existent path and regular file must fail.
	if _, err := resolveWorkspaceDir(filepath.Join(workDir, "does-not-exist"), harnessDir); err == nil {
		t.Fatal("expected non-existent --dir to be rejected")
	}
	filePath := filepath.Join(workDir, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorkspaceDir(filePath, harnessDir); err == nil {
		t.Fatal("expected regular file --dir to be rejected")
	}

	// harnessDir itself and subdirectories inside harnessDir must be rejected before creating any session.
	if _, err := resolveWorkspaceDir(harnessDir, harnessDir); err == nil {
		t.Fatal("expected harnessDir itself to be rejected as workspace")
	}
	subHarness := filepath.Join(harnessDir, "sessions")
	if err := os.MkdirAll(subHarness, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorkspaceDir(subHarness, harnessDir); err == nil {
		t.Fatal("expected subdirectory inside harnessDir to be rejected as workspace")
	}

	// Symlink outside harnessDir pointing inside harnessDir must also be rejected when symlinks are available.
	symDir := filepath.Join(t.TempDir(), "linked-ws")
	if err := os.Symlink(subHarness, symDir); err == nil {
		if _, err := resolveWorkspaceDir(symDir, harnessDir); err == nil {
			t.Fatal("expected symlink pointing inside harnessDir to be rejected as workspace")
		}
	}
}
