// Command genwinres writes the Windows resource objects that embed ace's
// application icon in ace.exe, one per architecture in appicon.WindowsArches.
//
// The Go toolchain links the .syso files in a package's directory into that
// package's binary, so the objects live in cmd/ace, whose go:generate
// directive runs this command. Regenerate them after changing the artwork:
//
//	go generate ./cmd/ace
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/esu-rs/ace/internal/appicon"
)

func main() {
	dir := flag.String("dir", ".", "directory to write the resource objects to")
	flag.Parse()
	for _, goarch := range appicon.WindowsArches {
		obj, err := appicon.WindowsResourceObject(goarch)
		if err != nil {
			fmt.Fprintf(os.Stderr, "genwinres: %v\n", err)
			os.Exit(1)
		}
		path := filepath.Join(*dir, appicon.WindowsResourceFile(goarch))
		if err := os.WriteFile(path, obj, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "genwinres: %v\n", err)
			os.Exit(1)
		}
	}
}
