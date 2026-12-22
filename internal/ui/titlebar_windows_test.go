//go:build windows

package ui

import (
	"image/color"
	"testing"
)

func TestColorRefIsBlueGreenRed(t *testing.T) {
	if got := colorRef(color.NRGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xFF}); got != 0x563412 {
		t.Errorf("colorRef = %#08x, want 0x563412", got)
	}
}
