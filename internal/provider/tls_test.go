package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

// requestOver sends one request to srv and returns the client, how often it
// connected, and the error.
func requestOver(t *testing.T, srv *inMemoryTLSServer) (*OpenRouterClient, int32, error) {
	t.Helper()
	var dials atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL,
		APIKey:  "sk-secret-must-not-leak",
		RootCAs: srv.Pool,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return srv.DialContext(ctx, network, addr)
		},
		MaxRetries:  3,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var failure error
	for ev := range ch {
		if ev.Type == EventFailed {
			failure = ev.Err
		}
	}
	return client, dials.Load(), failure
}

// checkRefused checks that a request failed on its first connection, with an
// error that says what ace requires, and that no verified status was recorded.
func checkRefused(t *testing.T, client *OpenRouterClient, dials int32, err error) {
	t.Helper()
	const required = "TLS 1.3 with X25519MLKEM768 and TLS_AES_256_GCM_SHA384"
	if err == nil || !strings.Contains(err.Error(), required) {
		t.Errorf("error = %v, want one that names %q", err, required)
	}
	if dials != 1 {
		t.Errorf("connected %d times, want 1: retrying cannot help", dials)
	}
	if st := client.LastTLSStatus(); st != (TLSStatus{}) {
		t.Errorf("a refused connection was recorded as verified: %+v", st)
	}
}

func TestServersWithoutTheRequiredTLSAreRefused(t *testing.T) {
	for _, tc := range []struct {
		curve   tls.CurveID
		version uint16
	}{
		{tls.X25519, tls.VersionTLS13},
		{tls.SecP256r1MLKEM768, tls.VersionTLS13},
		{tls.SecP384r1MLKEM1024, tls.VersionTLS13},
		{tls.CurveP256, tls.VersionTLS13},
		{tls.CurveP384, tls.VersionTLS13},
		{tls.X25519, tls.VersionTLS12},
		{tls.CurveP256, tls.VersionTLS12},
	} {
		t.Run(tc.curve.String()+" "+tls.VersionName(tc.version), func(t *testing.T) {
			var requested atomic.Bool
			srv := newInMemoryTLSServer(t, []tls.CurveID{tc.curve}, tc.version, tc.version,
				http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requested.Store(true) }))
			client, dials, err := requestOver(t, srv)
			if requested.Load() {
				t.Error("the request, with its API key, was sent")
			}
			checkRefused(t, client, dials, err)
		})
	}
}

// If a Go release stopped using the overridden cipher suite lists, connections
// must fail before the request is sent, not use another cipher suite.
func TestAnotherCipherSuiteIsRefused(t *testing.T) {
	for _, suite := range []uint16{tls.TLS_AES_128_GCM_SHA256, tls.TLS_CHACHA20_POLY1305_SHA256} {
		t.Run(tls.CipherSuiteName(suite), func(t *testing.T) {
			withAES, withoutAES := goCipherSuitesTLS13, goCipherSuitesTLS13NoAES
			defer func() { goCipherSuitesTLS13, goCipherSuitesTLS13NoAES = withAES, withoutAES }()
			goCipherSuitesTLS13, goCipherSuitesTLS13NoAES = []uint16{suite}, []uint16{suite}

			var requested atomic.Bool
			srv := newInMemoryTLSServer(t, []tls.CurveID{requiredKeyExchange}, tls.VersionTLS13, tls.VersionTLS13,
				http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requested.Store(true) }))
			client, dials, err := requestOver(t, srv)
			if requested.Load() {
				t.Error("the request, with its API key, was sent")
			}
			if !errors.Is(err, errTLSPolicy) {
				t.Errorf("error = %v, want errTLSPolicy", err)
			}
			checkRefused(t, client, dials, err)
		})
	}
}

// The ClientHello offers the required parameters and nothing else.
func TestOnlyTheRequiredTLSIsOffered(t *testing.T) {
	hello := make(chan *tls.ClientHelloInfo, 1)
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		_ = tls.Server(serverConn, &tls.Config{
			GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
				hello <- info
				return nil, errors.New("only the ClientHello matters")
			},
		}).Handshake()
	}()
	cfg := (&tlsGuard{}).config(nil)
	cfg.ServerName = "openrouter.test"
	if err := tls.Client(clientConn, cfg).Handshake(); err == nil {
		t.Fatal("the handshake should have failed")
	}
	info := <-hello
	if want := []uint16{tls.VersionTLS13}; !slices.Equal(info.SupportedVersions, want) {
		t.Errorf("versions offered: %x, want %x", info.SupportedVersions, want)
	}
	if want := []tls.CurveID{tls.X25519MLKEM768}; !slices.Equal(info.SupportedCurves, want) {
		t.Errorf("key exchanges offered: %v, want %v", info.SupportedCurves, want)
	}
	if want := []uint16{tls.TLS_AES_256_GCM_SHA384}; !slices.Equal(info.CipherSuites, want) {
		t.Errorf("cipher suites offered: %x, want %x", info.CipherSuites, want)
	}
}

// verify is the last line of defense: it refuses anything but the exact
// combination, even one that crypto/tls should never negotiate.
func TestVerifyAcceptsOnlyTheExactCombination(t *testing.T) {
	good := tls.ConnectionState{
		Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768, CipherSuite: tls.TLS_AES_256_GCM_SHA384, ServerName: "openrouter.test",
	}
	for _, tc := range []struct {
		name   string
		change func(*tls.ConnectionState)
		ok     bool
	}{
		{"exact", func(*tls.ConnectionState) {}, true},
		{"TLS 1.2", func(cs *tls.ConnectionState) { cs.Version = tls.VersionTLS12 }, false},
		{"a later version", func(cs *tls.ConnectionState) { cs.Version = tls.VersionTLS13 + 1 }, false},
		{"X25519", func(cs *tls.ConnectionState) { cs.CurveID = tls.X25519 }, false},
		{"SecP256r1MLKEM768", func(cs *tls.ConnectionState) { cs.CurveID = tls.SecP256r1MLKEM768 }, false},
		{"no key exchange", func(cs *tls.ConnectionState) { cs.CurveID = 0 }, false},
		{"AES-128", func(cs *tls.ConnectionState) { cs.CipherSuite = tls.TLS_AES_128_GCM_SHA256 }, false},
		{"AES-256 of TLS 1.2", func(cs *tls.ConnectionState) { cs.CipherSuite = tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384 }, false},
	} {
		for _, host := range []string{"openrouter.test", "proxy.test"} {
			verified := 0
			g := &tlsGuard{targetHost: "openrouter.test", onVerified: func(TLSStatus) { verified++ }}
			cs := good
			cs.ServerName = host
			tc.change(&cs)
			if err := g.verify(cs); (err == nil) != tc.ok {
				t.Errorf("%s, %s: error = %v, want success %v", tc.name, host, err, tc.ok)
			}
			// A proxy is held to the same rule, but isn't the endpoint.
			if want := tc.ok && host == "openrouter.test"; (verified == 1) != want || (g.lastStatus() != TLSStatus{}) != want {
				t.Errorf("%s, %s: recorded as the endpoint's status: %v, want %v", tc.name, host, verified == 1, want)
			}
		}
	}
}
