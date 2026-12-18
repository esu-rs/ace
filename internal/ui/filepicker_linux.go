//go:build linux && !android

package ui

import (
	"context"
	"fmt"
	"mime"
	"strings"
	"sync/atomic"

	"gioui.org/app"
	"gioui.org/io/event"
	"github.com/godbus/dbus/v5"
)

type filePickerOS struct {
	x11Window atomic.Uintptr
}

func (p *filePickerOS) listenEvents(evt event.Event) {
	if view, ok := evt.(app.X11ViewEvent); ok {
		p.x11Window.Store(view.Window)
	}
}

// chooseFile shows the XDG Desktop Portal file chooser and returns the chosen
// local path. Canceling ctx closes the portal dialog. If the portal service
// exits while the dialog is open, or ends the request without a selection
// (response code 2), an error is returned instead of waiting forever or
// reporting a silent cancel.
func (p *filePickerOS) chooseFile(ctx context.Context, extensions ...string) (string, error) {
	conn, err := dialSessionBus()
	if err != nil {
		return "", err
	}
	defer conn.Close()

	parentWindow := ""
	if xid := p.x11Window.Load(); xid != 0 {
		parentWindow = fmt.Sprintf("x11:%x", xid)
	}
	options := map[string]dbus.Variant{
		"multiple": dbus.MakeVariant(false),
	}
	if v, ok := buildPortalFilter(extensions); ok {
		options["filters"] = v
	}

	resp, err := callPortalRequest(ctx, conn, "org.freedesktop.portal.FileChooser.OpenFile", options, parentWindow, "Attach File")
	if err != nil {
		if ctx.Err() != nil {
			return "", errFilePickerCanceled
		}
		return "", fmt.Errorf("desktop portal file chooser: %w", err)
	}
	if err := fileChooserResponseErr(resp.code); err != nil {
		return "", err
	}
	uris, ok := resp.results["uris"].Value().([]string)
	if !ok || len(uris) == 0 {
		return "", errFilePickerCanceled
	}
	filePath, ok := parseFileURIPath(uris[0])
	if !ok || strings.TrimSpace(filePath) == "" {
		return "", fmt.Errorf("the file chooser returned a location that is not a local file: %q", uris[0])
	}
	return filePath, nil
}

func buildPortalFilter(extensions []string) (dbus.Variant, bool) {
	type portalRule struct {
		Kind uint32
		Name string
	}
	type portalFilter struct {
		Label string
		Rules []portalRule
	}
	var rules []portalRule
	seen := make(map[portalRule]bool, len(extensions))
	for _, raw := range extensions {
		ext := strings.TrimSpace(raw)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		var rule portalRule
		if mt := mime.TypeByExtension(ext); mt != "" {
			if semi := strings.IndexByte(mt, ';'); semi >= 0 {
				mt = strings.TrimSpace(mt[:semi])
			}
			rule = portalRule{Kind: 1, Name: mt}
		} else {
			rule = portalRule{Kind: 0, Name: "*" + strings.ToLower(ext)}
		}
		if !seen[rule] {
			seen[rule] = true
			rules = append(rules, rule)
		}
	}
	if len(rules) == 0 {
		return dbus.Variant{}, false
	}
	filters := []portalFilter{
		{Label: "Supported Attachments", Rules: rules},
		{Label: "All Files", Rules: []portalRule{{Kind: 0, Name: "*"}}},
	}
	return dbus.MakeVariantWithSignature(filters, dbus.ParseSignatureMust("a(sa(us))")), true
}
