//go:build windows

package ui

import (
	"testing"
	"unicode/utf16"
)

// The dialog lists what can be attached, without an "All Files" entry.
func TestWin32FileFilterListsOnlyTheGivenTypes(t *testing.T) {
	got := string(utf16.Decode(buildWin32FileFilter([]string{".png", "JPG"})))
	if want := "PNG and JPEG images (*.png, *.jpg)\x00*.png;*.jpg\x00\x00"; got != want {
		t.Fatalf("filter = %q, want %q", got, want)
	}
}
