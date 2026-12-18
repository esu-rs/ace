//go:build !windows && (!darwin || ios) && (!linux || android) && !freebsd && !openbsd

package ui

import "errors"

func openURLWithOS(string) error {
	return errors.New("opening links is not supported on this platform")
}
