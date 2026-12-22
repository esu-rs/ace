package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A program that briefly holds a new file open must not lose the saved output.
func TestRenameNewFileWaitsForAnotherProgram(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "spill.tmp"), filepath.Join(dir, "call.log")
	if err := os.WriteFile(from, []byte("output"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(from)
	if err != nil {
		t.Fatal(err)
	}
	// Open without FILE_SHARE_DELETE, as scanners do.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err == nil {
		_ = windows.CloseHandle(h)
		t.Fatal("expected the open handle to block a plain rename")
	}
	time.AfterFunc(60*time.Millisecond, func() { _ = windows.CloseHandle(h) })
	if err := renameNewFile(from, to); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(to); err != nil || string(got) != "output" {
		t.Fatalf("got %q, %v", got, err)
	}
}
