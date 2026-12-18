//go:build darwin && !ios

package ui

import (
	"fmt"
	"os/exec"
	"strings"
)

// openURLWithOS opens u with Launch Services through /usr/bin/open, passing
// it as a single argument.
func openURLWithOS(u string) error {
	out, err := exec.Command("/usr/bin/open", u).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("open: %s", msg)
		}
		return fmt.Errorf("open: %w", err)
	}
	return nil
}
