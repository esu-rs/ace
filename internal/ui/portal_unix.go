//go:build (linux && !android) || freebsd || openbsd

package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	portalBusName          = "org.freedesktop.portal.Desktop"
	portalObjectPath       = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	portalRequestInterface = "org.freedesktop.portal.Request"
	// portalCallTimeout bounds each D-Bus method call made while starting a
	// request (the default D-Bus reply timeout). The portal answers these at
	// once; only the wait for the request's Response involves the user and
	// is unbounded.
	portalCallTimeout = 25 * time.Second
	// portalCloseTimeout bounds the best-effort Request.Close call made when
	// a wait is canceled, so a wedged portal cannot block cancellation.
	portalCloseTimeout = 2 * time.Second
)

var errPortalExited = errors.New("the desktop portal service exited before responding")

// dialSessionBus opens a private, authenticated session-bus connection, so
// its signal subscriptions and teardown never affect other D-Bus users in
// the process.
func dialSessionBus() (*dbus.Conn, error) {
	conn, err := dbus.SessionBusPrivate()
	if err != nil {
		return nil, fmt.Errorf("connect session D-Bus: %w", err)
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("authenticate session D-Bus: %w", err)
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("initialize session D-Bus: %w", err)
	}
	return conn, nil
}

// portalResponse is the payload of an org.freedesktop.portal.Request
// Response signal.
type portalResponse struct {
	code    uint32
	results map[string]dbus.Variant
}

// callPortalRequest calls a desktop portal method that starts an
// org.freedesktop.portal.Request and waits for the request's Response. args
// are the method's leading arguments; options, extended with a unique
// handle_token, is passed last.
//
// Starting the request is bounded by portalCallTimeout, so a wedged portal
// produces an error. The wait for the Response has no deadline of its own,
// so a user who is still working in a portal dialog is never cut off. It
// ends early with errPortalExited if the connection serving the portal gives
// up the portal's bus name (reported by NameOwnerChanged), because no
// Response can follow, and with ctx's error if ctx is canceled, in which
// case the request is closed so the portal dismisses its dialog.
func callPortalRequest(ctx context.Context, conn *dbus.Conn, method string, options map[string]dbus.Variant, args ...any) (portalResponse, error) {
	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return portalResponse{}, fmt.Errorf("generate portal token: %w", err)
	}
	token := "ace_" + hex.EncodeToString(tokenBytes[:])

	names := conn.Names()
	if len(names) == 0 {
		return portalResponse{}, errors.New("session D-Bus connection has no unique name")
	}
	sender := strings.TrimPrefix(names[0], ":")
	sender = strings.ReplaceAll(sender, ".", "_")
	expectedHandle := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", sender, token))
	if err := conn.AddMatchSignal(
		dbus.WithMatchInterface(portalRequestInterface),
		dbus.WithMatchMember("Response"),
		dbus.WithMatchObjectPath(expectedHandle),
	); err != nil {
		return portalResponse{}, fmt.Errorf("subscribe portal response: %w", err)
	}
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.freedesktop.DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, portalBusName),
	); err != nil {
		return portalResponse{}, fmt.Errorf("watch desktop portal: %w", err)
	}

	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)

	callOptions := make(map[string]dbus.Variant, len(options)+1)
	for k, v := range options {
		callOptions[k] = v
	}
	callOptions["handle_token"] = dbus.MakeVariant(token)

	callCtx, cancelCall := context.WithTimeout(ctx, portalCallTimeout)
	defer cancelCall()

	// Capture the current portal owner BEFORE invoking the portal method (after
	// subscribing to NameOwnerChanged), so a crash+restart during the call is
	// detected as an owner loss rather than hanging forever on the new instance.
	// If the portal is not yet running, owner stays empty until D-Bus activates
	// it and NameOwnerChanged reports the new owner.
	var owner string
	_ = conn.BusObject().CallWithContext(callCtx, "org.freedesktop.DBus.GetNameOwner", 0, portalBusName).Store(&owner)

	portal := conn.Object(portalBusName, portalObjectPath)
	var actualHandle dbus.ObjectPath
	if err := portal.CallWithContext(callCtx, method, 0, append(args, callOptions)...).Store(&actualHandle); err != nil {
		if ctx.Err() != nil || callCtx.Err() != nil {
			// The portal may have started the request without replying yet.
			closePortalRequest(conn, expectedHandle)
		}
		if ctx.Err() != nil {
			return portalResponse{}, ctx.Err()
		}
		return portalResponse{}, fmt.Errorf("call %s: %w", method, err)
	}
	handle := expectedHandle
	if actualHandle != "" && actualHandle != expectedHandle {
		// Portals older than version 0.9 ignore handle_token.
		if err := conn.AddMatchSignal(
			dbus.WithMatchInterface(portalRequestInterface),
			dbus.WithMatchMember("Response"),
			dbus.WithMatchObjectPath(actualHandle),
		); err != nil {
			return portalResponse{}, fmt.Errorf("subscribe portal response path: %w", err)
		}
		handle = actualHandle
	}

	// Drain any signals queued during the call first so a fast Response emitted
	// right before the portal exited is never discarded, and any owner loss
	// during the call is observed before waiting indefinitely.
	ownerLost := false
	processSignal := func(sig *dbus.Signal) (portalResponse, bool, error) {
		switch sig.Name {
		case portalRequestInterface + ".Response":
			if sig.Path == handle {
				resp, err := parsePortalResponse(sig.Body)
				return resp, true, err
			}
		case "org.freedesktop.DBus.NameOwnerChanged":
			if owner == "" {
				if len(sig.Body) >= 3 {
					name, ok1 := sig.Body[0].(string)
					newOwner, ok3 := sig.Body[2].(string)
					if ok1 && ok3 && name == portalBusName && newOwner != "" {
						owner = newOwner
					}
				}
			} else if portalOwnerLost(sig.Body, portalBusName, owner) {
				ownerLost = true
			}
		}
		return portalResponse{}, false, nil
	}

	for draining := true; draining; {
		select {
		case sig, ok := <-signals:
			if !ok {
				return portalResponse{}, errors.New("session D-Bus connection closed while waiting for the desktop portal")
			}
			if resp, done, err := processSignal(sig); done {
				return resp, err
			}
		default:
			draining = false
		}
	}
	if ownerLost {
		return portalResponse{}, errPortalExited
	}
	if owner == "" {
		if err := conn.BusObject().CallWithContext(callCtx, "org.freedesktop.DBus.GetNameOwner", 0, portalBusName).Store(&owner); err != nil {
			// Check once more for a buffered Response before failing.
			for {
				select {
				case sig, ok := <-signals:
					if !ok {
						return portalResponse{}, errPortalExited
					}
					if resp, done, rerr := processSignal(sig); done {
						return resp, rerr
					}
				default:
					if ctx.Err() != nil {
						closePortalRequest(conn, handle)
						return portalResponse{}, ctx.Err()
					}
					if callCtx.Err() != nil {
						closePortalRequest(conn, handle)
						return portalResponse{}, fmt.Errorf("query desktop portal owner: %w", callCtx.Err())
					}
					return portalResponse{}, errPortalExited
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			closePortalRequest(conn, handle)
			return portalResponse{}, ctx.Err()
		case sig, ok := <-signals:
			if !ok {
				return portalResponse{}, errors.New("session D-Bus connection closed while waiting for the desktop portal")
			}
			if resp, done, err := processSignal(sig); done {
				return resp, err
			}
			if ownerLost {
				return portalResponse{}, errPortalExited
			}
		}
	}
}

func parsePortalResponse(body []any) (portalResponse, error) {
	if len(body) < 2 {
		return portalResponse{}, errors.New("malformed desktop portal response")
	}
	code, ok1 := body[0].(uint32)
	results, ok2 := body[1].(map[string]dbus.Variant)
	if !ok1 || !ok2 {
		return portalResponse{}, errors.New("malformed desktop portal response")
	}
	return portalResponse{code: code, results: results}, nil
}

// closePortalRequest asks the portal to end the request at handle and
// dismiss its dialog. It is best effort and bounded by portalCloseTimeout.
func closePortalRequest(conn *dbus.Conn, handle dbus.ObjectPath) {
	ctx, cancel := context.WithTimeout(context.Background(), portalCloseTimeout)
	defer cancel()
	_ = conn.Object(portalBusName, handle).CallWithContext(ctx, portalRequestInterface+".Close", 0).Err
}
