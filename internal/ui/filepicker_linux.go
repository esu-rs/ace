//go:build linux && !android

package ui

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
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

func (p *filePickerOS) chooseFile(extensions ...string) (io.ReadCloser, error) {
	conn, err := dbus.SessionBusPrivate()
	if err != nil {
		return nil, fmt.Errorf("connect session D-Bus: %w", err)
	}
	defer conn.Close()
	if err := conn.Auth(nil); err != nil {
		return nil, fmt.Errorf("authenticate session D-Bus: %w", err)
	}
	if err := conn.Hello(); err != nil {
		return nil, fmt.Errorf("initialize session D-Bus: %w", err)
	}

	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return nil, fmt.Errorf("generate portal token: %w", err)
	}
	token := "ace_" + hex.EncodeToString(tokenBytes[:])

	names := conn.Names()
	if len(names) == 0 {
		return nil, errors.New("session D-Bus connection has no unique name")
	}
	sender := strings.TrimPrefix(names[0], ":")
	sender = strings.ReplaceAll(sender, ".", "_")
	expectedHandle := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", sender, token))
	if err := conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.portal.Request"),
		dbus.WithMatchMember("Response"),
		dbus.WithMatchObjectPath(expectedHandle),
	); err != nil {
		return nil, fmt.Errorf("subscribe portal response: %w", err)
	}

	signals := make(chan *dbus.Signal, 2)
	conn.Signal(signals)

	parentWindow := ""
	if xid := p.x11Window.Load(); xid != 0 {
		parentWindow = fmt.Sprintf("x11:%x", xid)
	}
	options := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant(token),
		"multiple":     dbus.MakeVariant(false),
	}
	if v, ok := buildPortalFilter(extensions); ok {
		options["filters"] = v
	}

	portal := conn.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop")
	var actualHandle dbus.ObjectPath
	if err := portal.Call("org.freedesktop.portal.FileChooser.OpenFile", 0, parentWindow, "Attach File", options).Store(&actualHandle); err != nil {
		return nil, fmt.Errorf("open desktop portal file chooser: %w", err)
	}
	if actualHandle != "" && actualHandle != expectedHandle {
		if err := conn.AddMatchSignal(
			dbus.WithMatchInterface("org.freedesktop.portal.Request"),
			dbus.WithMatchMember("Response"),
			dbus.WithMatchObjectPath(actualHandle),
		); err != nil {
			return nil, fmt.Errorf("subscribe portal response path: %w", err)
		}
	}

	sig, ok := <-signals
	if !ok || sig == nil || len(sig.Body) < 2 {
		return nil, errFilePickerCanceled
	}
	if code, ok := sig.Body[0].(uint32); ok && code != 0 {
		return nil, errFilePickerCanceled
	}
	results, ok := sig.Body[1].(map[string]dbus.Variant)
	if !ok {
		return nil, errFilePickerCanceled
	}
	uris, ok := results["uris"].Value().([]string)
	if !ok || len(uris) == 0 {
		return nil, errFilePickerCanceled
	}
	filePath, ok := parseFileURIPath(uris[0])
	if !ok || strings.TrimSpace(filePath) == "" {
		return nil, errFilePickerCanceled
	}
	return os.Open(filePath)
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
	for _, raw := range extensions {
		ext := strings.TrimSpace(raw)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if mt := mime.TypeByExtension(ext); mt != "" {
			if semi := strings.IndexByte(mt, ';'); semi >= 0 {
				mt = strings.TrimSpace(mt[:semi])
			}
			rules = append(rules, portalRule{Kind: 1, Name: mt})
		} else {
			rules = append(rules, portalRule{Kind: 0, Name: "*" + strings.ToLower(ext)})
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
