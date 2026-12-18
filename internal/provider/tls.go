package provider

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strings"
	"sync"
)

// TLSStatus captures the verified transport security properties of an HTTPS
// connection to the provider endpoint.
type TLSStatus struct {
	Version           uint16      `json:"version"`
	VersionName       string      `json:"version_name"`
	CurveID           tls.CurveID `json:"curve_id"`
	CurveName         string      `json:"curve_name"`
	PQCVerified       bool        `json:"pqc_verified"`
	DowngradeApproved bool        `json:"downgrade_approved"`
}

// TLSDowngradePolicy controls whether the user has explicitly acknowledged and
// approved proceeding when the peer cannot negotiate TLS 1.3 + PQC.
type TLSDowngradePolicy struct {
	AllowNonPQC bool
	AllowTLS12  bool
}

// TLSDowngradeError is returned during the TLS handshake (before any HTTP
// headers, API keys, or prompt bytes are transmitted) when the peer fails to
// negotiate TLS 1.3 with a post-quantum hybrid key exchange.
type TLSDowngradeError struct {
	Observed TLSStatus
	Reason   string
}

func (e *TLSDowngradeError) Error() string {
	return fmt.Sprintf(
		"TLS security check blocked connection before sending request: %s (observed %s, key exchange %s)",
		e.Reason,
		e.Observed.VersionName,
		e.Observed.CurveName,
	)
}

// IsPQCCurve reports whether id is a recognized post-quantum hybrid key exchange.
func IsPQCCurve(id tls.CurveID) bool {
	switch id {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024:
		return true
	default:
		return false
	}
}

// TLSVersionName returns a human-readable TLS protocol version string.
func TLSVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS10:
		return "TLS 1.0"
	default:
		return fmt.Sprintf("TLS 0x%04x", v)
	}
}

// CurveName returns a clean display name for a negotiated key exchange group.
func CurveName(id tls.CurveID) string {
	switch id {
	case tls.X25519MLKEM768:
		return "X25519MLKEM768"
	case tls.SecP256r1MLKEM768:
		return "SecP256r1MLKEM768"
	case tls.SecP384r1MLKEM1024:
		return "SecP384r1MLKEM1024"
	case tls.X25519:
		return "X25519"
	case tls.CurveP256:
		return "P-256"
	case tls.CurveP384:
		return "P-384"
	case tls.CurveP521:
		return "P-521"
	case 0:
		return "none"
	default:
		return id.String()
	}
}

type tlsPolicyGuard struct {
	mu         sync.RWMutex
	policy     TLSDowngradePolicy
	lastStatus TLSStatus
	onVerified func(TLSStatus)
}

func (g *tlsPolicyGuard) setPolicy(p TLSDowngradePolicy) {
	g.mu.Lock()
	g.policy = p
	g.mu.Unlock()
}

func (g *tlsPolicyGuard) getPolicy() TLSDowngradePolicy {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.policy
}

func (g *tlsPolicyGuard) last() TLSStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.lastStatus
}

// buildTLSConfig constructs a tls.Config that prefers TLS 1.3 + PQC hybrid key
// exchanges and verifies the negotiated parameters inside VerifyConnection
// strictly before any HTTP request bytes are written on the wire.
func (g *tlsPolicyGuard) buildTLSConfig(rootCAs *x509.CertPool, targetHost string) *tls.Config {
	return &tls.Config{
		// Keep MinVersion at TLS 1.2 (while preferring TLS 1.3 + PQC) so
		// VerifyConnection can observe an exact TLS 1.2 downgrade and return
		// *TLSDowngradeError strictly before any HTTP bytes or API keys leave
		// the wire, rather than failing with an opaque handshake alert.
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
		// Restrict any explicitly user-approved TLS 1.2 fallback strictly to
		// forward-secret ECDHE + AEAD cipher suites.
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		},
		// Prefer post-quantum hybrids first, keeping classical TLS 1.3 groups in
		// the list so VerifyConnection can observe an exact downgrade instead of
		// failing with an opaque handshake alert.
		CurvePreferences: []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
			tls.X25519,
			tls.CurveP256,
			tls.CurveP384,
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			pol := g.getPolicy()
			pqc := IsPQCCurve(cs.CurveID)
			st := TLSStatus{
				Version:     cs.Version,
				VersionName: TLSVersionName(cs.Version),
				CurveID:     cs.CurveID,
				CurveName:   CurveName(cs.CurveID),
				PQCVerified: cs.Version >= tls.VersionTLS13 && pqc,
			}

			if cs.Version < tls.VersionTLS13 {
				if !pol.AllowTLS12 {
					return &TLSDowngradeError{
						Observed: st,
						Reason:   "peer negotiated below required TLS 1.3",
					}
				}
				st.DowngradeApproved = true
			} else if !pqc {
				if !pol.AllowNonPQC && !pol.AllowTLS12 {
					return &TLSDowngradeError{
						Observed: st,
						Reason:   "peer negotiated TLS 1.3 without post-quantum hybrid key exchange",
					}
				}
				st.DowngradeApproved = true
			}

			// Do not let an outer HTTPS proxy handshake overwrite the target
			// endpoint's recorded TLS status.
			if matchesTargetServerName(cs.ServerName, targetHost) {
				g.mu.Lock()
				g.lastStatus = st
				cb := g.onVerified
				g.mu.Unlock()
				if cb != nil {
					cb(st)
				}
			}
			return nil
		},
	}
}

// recordCompletedHandshake refreshes the recorded TLSStatus once the full
// handshake finishes. In Go's crypto/tls, TLS 1.2 invokes VerifyConnection
// during certificate verification before ServerKeyExchange populates CurveID;
// refreshing from resp.TLS captures the negotiated ECDHE curve on approved
// TLS 1.2 connections.
func (g *tlsPolicyGuard) recordCompletedHandshake(cs *tls.ConnectionState, targetHost string) {
	if cs == nil || cs.CurveID == 0 || !matchesTargetServerName(cs.ServerName, targetHost) {
		return
	}
	pqc := IsPQCCurve(cs.CurveID)
	g.mu.Lock()
	if g.lastStatus.Version == cs.Version && g.lastStatus.CurveID == cs.CurveID {
		g.mu.Unlock()
		return
	}
	st := TLSStatus{
		Version:           cs.Version,
		VersionName:       TLSVersionName(cs.Version),
		CurveID:           cs.CurveID,
		CurveName:         CurveName(cs.CurveID),
		PQCVerified:       cs.Version >= tls.VersionTLS13 && pqc,
		DowngradeApproved: cs.Version < tls.VersionTLS13 || !pqc,
	}
	g.lastStatus = st
	cb := g.onVerified
	g.mu.Unlock()
	if cb != nil {
		cb(st)
	}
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
