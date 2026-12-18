//go:build (linux && !android) || freebsd || openbsd

package ui

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/godbus/dbus/v5"
)

// xdgOpenWait is how long openURLWithOS waits for xdg-open to report a
// failure; some handlers keep it running for the browser's lifetime.
const xdgOpenWait = 5 * time.Second

// openURLWithOS opens u through the XDG Desktop Portal OpenURI interface,
// falling back to xdg-open when the portal is unavailable or fails. While the
// portal shows an application chooser it waits for the user without a
// deadline; callers run it off the UI goroutine.
func openURLWithOS(u string) error {
	portalErr := openURLViaPortal(u)
	if portalErr == nil {
		return nil
	}
	if err := openURLViaXDGOpen(u); err != nil {
		return fmt.Errorf("%v; fallback: %w", portalErr, err)
	}
	return nil
}

func openURLViaPortal(u string) error {
	conn, err := dialSessionBus()
	if err != nil {
		return err
	}
	defer conn.Close()

	resp, err := callPortalRequest(context.Background(), conn, "org.freedesktop.portal.OpenURI.OpenURI", map[string]dbus.Variant{}, "", u)
	if err != nil {
		return fmt.Errorf("desktop portal: %w", err)
	}
	switch resp.code {
	case 0, 1: // Opened, or the user dismissed the application chooser.
		return nil
	default:
		return fmt.Errorf("the desktop portal could not open the link (response code %d)", resp.code)
	}
}

func openURLViaXDGOpen(u string) error {
	cmd := exec.Command("xdg-open", u)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("xdg-open: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(xdgOpenWait)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("xdg-open: %w", err)
		}
		return nil
	case <-timer.C:
		// Still running; the waiting goroutine reaps it when it exits.
		return nil
	}
}
