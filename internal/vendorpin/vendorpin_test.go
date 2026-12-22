package vendorpin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// patchedVendorFiles maps each vendored file ace patches by hand to the marker
// comments that only ace's patched copy contains. If go mod vendor reverts a
// patch, its marker disappears and TestVendorPatchesPresent fails.
var patchedVendorFiles = map[string][]string{
	"vendor/gioui.org/app/os_unix.go":                  {"ace patch: paste-images"},
	"vendor/gioui.org/app/os_wayland.go":               {"ace patch: answer-empty-paste", "ace patch: paste-images"},
	"vendor/gioui.org/app/os_x11.go":                   {"ace patch: answer-empty-paste", "ace patch: paste-images"},
	"vendor/gioui.org/internal/d3d11/d3d11_windows.go": {"ace patch: gpu-default-igpu"},
	"vendor/gioui.org/text/gotext.go":                  {"ace patch: blank-line-face"},
}

// repoRoot reports the ace module root, found from this test package's
// directory (internal/vendorpin) by walking up to go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test's working directory")
		}
		dir = parent
	}
}

// TestVendorPatchesPresent fails when a hand-applied patch to a vendored file
// is missing, which normally means `go mod vendor` regenerated vendor/ and
// dropped it.
func TestVendorPatchesPresent(t *testing.T) {
	root := repoRoot(t)
	for rel, markers := range patchedVendorFiles {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("%s: %v (ace patches this vendored file by hand; re-apply the patch after go mod vendor)", rel, err)
		}
		for _, marker := range markers {
			if !strings.Contains(string(data), marker) {
				t.Errorf("%s lacks %q; ace's patch was reverted (probably by go mod vendor). Re-apply it.", rel, marker)
			}
		}
	}
}
