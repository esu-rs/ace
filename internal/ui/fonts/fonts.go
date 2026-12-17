// Package fonts embeds IBM Plex Sans and IBM Plex Mono (SIL Open Font License 1.1;
// see LICENSE.txt in this directory) for ace's Gio desktop interface.
package fonts

import (
	_ "embed"
	"fmt"
	"sync"

	"gioui.org/font"
	"gioui.org/font/opentype"
)

const (
	// SansTypeface is ace's primary UI typeface.
	SansTypeface font.Typeface = "IBM Plex Sans"
	// MonoTypeface is ace's monospace typeface for code, commands, diffs, and telemetry.
	MonoTypeface font.Typeface = "IBM Plex Mono"
)

var (
	//go:embed IBMPlexSans-Regular.ttf
	plexSansRegular []byte

	//go:embed IBMPlexSans-Italic.ttf
	plexSansItalic []byte

	//go:embed IBMPlexSans-SemiBold.ttf
	plexSansSemiBold []byte

	//go:embed IBMPlexSans-Bold.ttf
	plexSansBold []byte

	//go:embed IBMPlexMono-Regular.ttf
	plexMonoRegular []byte

	//go:embed IBMPlexMono-SemiBold.ttf
	plexMonoSemiBold []byte

	//go:embed IBMPlexMono-Bold.ttf
	plexMonoBold []byte

	once       sync.Once
	collection []font.FontFace
)

// Collection parses and returns the embedded IBM Plex Sans and IBM Plex Mono
// font faces, caching the parsed collection across calls.
func Collection() []font.FontFace {
	once.Do(func() {
		sources := []struct {
			name string
			data []byte
		}{
			{"IBMPlexSans-Regular.ttf", plexSansRegular},
			{"IBMPlexSans-Italic.ttf", plexSansItalic},
			{"IBMPlexSans-SemiBold.ttf", plexSansSemiBold},
			{"IBMPlexSans-Bold.ttf", plexSansBold},
			{"IBMPlexMono-Regular.ttf", plexMonoRegular},
			{"IBMPlexMono-SemiBold.ttf", plexMonoSemiBold},
			{"IBMPlexMono-Bold.ttf", plexMonoBold},
		}
		for _, src := range sources {
			faces, err := opentype.ParseCollection(src.data)
			if err != nil {
				panic(fmt.Sprintf("fonts: parse embedded %s: %v", src.name, err))
			}
			collection = append(collection, faces...)
		}
		n := len(collection)
		collection = collection[:n:n]
	})
	return collection
}
