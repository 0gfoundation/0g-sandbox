package appauth

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var (
	ErrNoTLSPins      = errors.New("appauth: no tls pins")
	ErrBadTLSPin      = errors.New("appauth: tls pin is not a sha-256 hash")
	ErrTLSPinMismatch = errors.New("appauth: the server's tls key is not pinned")
)

// PinnedTLSConfig accepts exactly the servers whose own certificate, the first
// one of the handshake, has a public key with one of the given SHA-256 hashes
// (hex, with or without 0x). The issuer, the name and the validity period are
// not consulted: tapp issues its app certificates self-signed, and the
// attested key is the identity. Certificates after the first are ignored,
// because the handshake proves possession of the first one's key only and
// anyone can append a public certificate.
func PinnedTLSConfig(pins []string) (*tls.Config, error) {
	allowed := make(map[string]bool, len(pins))
	for _, pin := range pins {
		pin = strings.TrimPrefix(strings.ToLower(pin), "0x")
		if raw, err := hex.DecodeString(pin); err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("%w: %q", ErrBadTLSPin, pin)
		}
		allowed[pin] = true
	}
	if len(allowed) == 0 {
		return nil, ErrNoTLSPins
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		// Unlike VerifyPeerCertificate, this also runs on resumed connections.
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return ErrTLSPinMismatch
			}
			sum := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if !allowed[hex.EncodeToString(sum[:])] {
				return ErrTLSPinMismatch
			}
			return nil
		},
	}, nil
}
