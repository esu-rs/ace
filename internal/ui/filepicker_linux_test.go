//go:build linux && !android

package ui

import (
	"strings"
	"testing"
)

// The dialog lists what can be attached, without an "All Files" entry.
func TestPortalFilterListsOnlyTheGivenTypes(t *testing.T) {
	v, ok := buildPortalFilter([]string{".png", ".jpg", ".jpeg"})
	got := v.String()
	if !ok || !strings.Contains(got, "PNG and JPEG images") || !strings.Contains(got, "png") || strings.Contains(got, "All Files") || strings.Contains(got, `"*"`) {
		t.Fatalf("filter = %s", got)
	}
}
