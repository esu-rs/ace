package provider

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	_ "unsafe" // for go:linkname
)

// The only TLS parameters that ace's own connections use. There is no
// fallback: a server that lacks any of them cannot be used.
const (
	requiredTLSVersion  = tls.VersionTLS13
	requiredKeyExchange = tls.X25519MLKEM768 // post-quantum ML-KEM-768 combined with X25519
	requiredCipherSuite = tls.TLS_AES_256_GCM_SHA384
)

// crypto/tls has no setting for its TLS 1.3 cipher suites, so these name the
// two internal lists it offers them from (for CPUs with and without AES
// instructions). Go keeps both in place for such uses; see go.dev/issue/67401.
// Should a Go release stop using them, connections fail in verify instead of
// falling back to another cipher suite.

//go:linkname goCipherSuitesTLS13 crypto/tls.defaultCipherSuitesTLS13
var goCipherSuitesTLS13 []uint16

//go:linkname goCipherSuitesTLS13NoAES crypto/tls.defaultCipherSuitesTLS13NoAES
var goCipherSuitesTLS13NoAES []uint16

func init() {
	goCipherSuitesTLS13 = []uint16{requiredCipherSuite}
	goCipherSuitesTLS13NoAES = []uint16{requiredCipherSuite}
}

// TLSStatus describes a verified connection to the provider endpoint. It is
// zero until the first one.
type TLSStatus struct {
	VersionName string `json:"version_name"`
	CurveName   string `json:"curve_name"`
	CipherName  string `json:"cipher_name"`
}

// errTLSPolicy reports a connection that negotiated other TLS parameters than
// the required ones.
var errTLSPolicy = errors.New("blocked before sending the request")

// tlsPolicyFailures are the errors of a handshake with a server that lacks a
// required TLS parameter: the alerts such a server sends, and what crypto/tls
// reports when the server picks something that was not offered. crypto/tls
// exports no types for them.
var tlsPolicyFailures = []string{
	"remote error: tls: handshake failure",
	"remote error: tls: protocol version not supported",
	"remote error: tls: insufficient security level",
	"tls: server selected unsupported protocol version",
	"tls: server selected unsupported group",
	"tls: server chose an unconfigured cipher suite",
}

// isTLSPolicyFailure reports whether err means that the server (or an https
// proxy) does not support the required TLS parameters.
func isTLSPolicyFailure(err error) bool {
	if errors.Is(err, errTLSPolicy) {
		return true
	}
	msg := err.Error()
	for _, failure := range tlsPolicyFailures {
		if strings.Contains(msg, failure) {
			return true
		}
	}
	return false
}

// explainTLSPolicyFailure adds what ace requires to a TLS policy failure and
// returns any other error unchanged.
func explainTLSPolicyFailure(err error) error {
	if !isTLSPolicyFailure(err) {
		return err
	}
	return fmt.Errorf("could not connect with the encryption that ace requires (%s with %s and %s), which the server or a proxy may not support: %w",
		tls.VersionName(requiredTLSVersion), requiredKeyExchange, tls.CipherSuiteName(requiredCipherSuite), err)
}

// tlsGuard builds the TLS configuration of ace's connections and records what
// the last verified connection to the target host negotiated.
type tlsGuard struct {
	targetHost string
	onVerified func(TLSStatus)

	mu   sync.RWMutex
	last TLSStatus
}

func (g *tlsGuard) lastStatus() TLSStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.last
}

// config returns a TLS configuration that offers only the required parameters.
func (g *tlsGuard) config(rootCAs *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion:       requiredTLSVersion,
		MaxVersion:       requiredTLSVersion,
		CurvePreferences: []tls.CurveID{requiredKeyExchange},
		RootCAs:          rootCAs,
		VerifyConnection: g.verify,
	}
}

// verify checks what a handshake negotiated. crypto/tls calls it before any
// HTTP request bytes, and so the API key, can be written.
func (g *tlsGuard) verify(cs tls.ConnectionState) error {
	st := TLSStatus{
		VersionName: tls.VersionName(cs.Version),
		CurveName:   cs.CurveID.String(),
		CipherName:  tls.CipherSuiteName(cs.CipherSuite),
	}
	if cs.Version != requiredTLSVersion || cs.CurveID != requiredKeyExchange || cs.CipherSuite != requiredCipherSuite {
		return fmt.Errorf("%w: the connection negotiated %s with %s and %s", errTLSPolicy, st.VersionName, st.CurveName, st.CipherName)
	}
	// The handshake with an https proxy says nothing about the endpoint.
	if !matchesTargetServerName(cs.ServerName, g.targetHost) {
		return nil
	}
	g.mu.Lock()
	g.last = st
	g.mu.Unlock()
	if g.onVerified != nil {
		g.onVerified(st)
	}
	return nil
}

func matchesTargetServerName(serverName, targetHost string) bool {
	if targetHost == "" {
		return true
	}
	if serverName == "" {
		return net.ParseIP(targetHost) != nil
	}
	return strings.EqualFold(serverName, targetHost)
}
