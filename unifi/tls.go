package unifi

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// TLSOptions say how to trust the controller's certificate. UniFi gateways
// serve a self-signed certificate by default, so either CAFile (a PEM bundle
// that signed it, or the certificate itself) or Fingerprint (the leaf's
// SHA-256, hex, colons and case ignored) is needed. There is no option to
// skip verification.
type TLSOptions struct {
	CAFile      string
	Fingerprint string
}

// TLS modes, logged at startup.
const (
	TLSModeSystem = "system roots"
	TLSModeCA     = "ca file"
	TLSModePin    = "sha256 pin"
	TLSModeCAPin  = "ca file + sha256 pin"
)

// ParseFingerprint normalises a SHA-256 fingerprint to 32 bytes.
func ParseFingerprint(s string) ([]byte, error) {
	h := strings.NewReplacer(":", "", " ", "", "-", "").Replace(strings.TrimSpace(s))
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != sha256.Size {
		return nil, errors.New("UNIFI_TLS_FINGERPRINT must be a SHA-256 fingerprint (64 hex digits, colons allowed)")
	}
	return b, nil
}

// VerifyPin checks that the leaf certificate (rawCerts[0]) has the pinned
// SHA-256.
func VerifyPin(pin []byte, rawCerts [][]byte) error {
	if len(rawCerts) == 0 {
		return errors.New("unifi: the controller sent no certificate")
	}
	sum := sha256.Sum256(rawCerts[0])
	if !bytes.Equal(sum[:], pin) {
		return fmt.Errorf("unifi: certificate sha256 %s does not match UNIFI_TLS_FINGERPRINT", hex.EncodeToString(sum[:]))
	}
	return nil
}

// TLSConfig builds the client TLS config and names its mode. nil config
// means the default (system roots).
//
// With only a pin, chain verification is replaced by the pin check: Go
// verifies a chain before VerifyPeerCertificate unless InsecureSkipVerify is
// set, and a self-signed leaf has no chain to verify. The pin is mandatory in
// that mode, so a connection is only ever accepted for that exact
// certificate; InsecureSkipVerify is never set without it.
func TLSConfig(o TLSOptions) (*tls.Config, string, error) {
	var pin []byte
	if o.Fingerprint != "" {
		p, err := ParseFingerprint(o.Fingerprint)
		if err != nil {
			return nil, "", err
		}
		pin = p
	}
	var roots *x509.CertPool
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, "", fmt.Errorf("UNIFI_CA_FILE: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, "", errors.New("UNIFI_CA_FILE has no PEM certificates")
		}
	}
	switch {
	case roots == nil && pin == nil:
		return nil, TLSModeSystem, nil
	case pin == nil:
		return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, TLSModeCA, nil
	case roots != nil:
		return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error { return VerifyPin(pin, raw) }}, TLSModeCAPin, nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS12,
		InsecureSkipVerify:    true, //nolint:gosec // replaced by the mandatory pin check below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error { return VerifyPin(pin, raw) }}, TLSModePin, nil
}
