package vendorpin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// acePatchMarker is a string that only ace's patched copy of Gio contains. If
// go mod vendor reverts the patch, the marker disappears and this test fails.
const acePatchMarker = "ace patch: gpu-default-igpu"

// patchedVendorFiles maps each vendored file ace patches by hand to the marker
// that shows its patch is still applied.
var patchedVendorFiles = map[string]string{
	"vendor/gioui.org/internal/d3d11/d3d11_windows.go": acePatchMarker,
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
	for rel, marker := range patchedVendorFiles {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("%s: %v (ace patches this vendored file by hand; re-apply the patch after go mod vendor)", rel, err)
		}
		if !strings.Contains(string(data), marker) {
			t.Errorf("%s lacks %q; ace's patch was reverted (probably by go mod vendor). Re-apply it.", rel, marker)
		}
	}
}
