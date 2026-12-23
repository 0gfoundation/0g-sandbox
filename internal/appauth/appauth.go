package appauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	TypeV1           = "0g-app-request-v1"
	AppIDHeader      = "X-App-Id"
	MessageHeader    = "X-App-Signed-Message"
	SignatureHeader  = "X-App-Signature"
	nonceHexLen      = 32
	maxFutureSeconds = 300
	// A caller signs for less than the callee accepts, so a clock that runs up
	// to three minutes ahead of the callee's still produces valid requests.
	signSeconds  = 120
	maxBodyBytes = 32 << 20
)

var (
	ErrMixedAuth      = errors.New("appauth: both app and wallet auth headers")
	ErrMissingHeaders = errors.New("appauth: missing auth headers")
	ErrBadEncoding    = errors.New("appauth: bad message encoding")
	ErrBadJSON        = errors.New("appauth: bad message json")
	ErrWrongType      = errors.New("appauth: wrong message type")
	ErrWrongAudience  = errors.New("appauth: wrong audience")
	ErrWrongAction    = errors.New("appauth: wrong action")
	ErrBodyMismatch   = errors.New("appauth: body sha mismatch")
	ErrBadNonce       = errors.New("appauth: bad nonce")
	ErrExpired        = errors.New("appauth: message expired")
	ErrTooFarFuture   = errors.New("appauth: expires_at too far in future")
	ErrUntrustedApp   = errors.New("appauth: app not trusted")
	ErrResolve        = errors.New("appauth: resolver failed")
	ErrBadSignature   = errors.New("appauth: bad signature")
	ErrSignerMismatch = errors.New("appauth: signer does not match resolver")
	ErrNonceSeen      = errors.New("appauth: nonce already used")
)

type Message struct {
	Action     string          `json:"action"`
	Audience   string          `json:"audience"`
	BodySHA256 string          `json:"body_sha256"`
	ExpiresAt  int64           `json:"expires_at"`
	Nonce      string          `json:"nonce"`
	Payload    json.RawMessage `json:"payload"`
	Type       string          `json:"type"`
}

type Resolver interface {
	Resolve(ctx context.Context, appID string) (signer common.Address, tlsPins []string, expiresAt time.Time, err error)
}

type NonceStore interface {
	Use(ctx context.Context, nonce string, until time.Time) (fresh bool, err error)
}

type HeaderInfo struct {
	AppID      string
	MessageB64 string
	Signature  string
}

func Marshal(m *Message) []byte {
	b, _ := json.Marshal(m)
	return b
}

func HashMessage(msg []byte) []byte {
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(msg))
	return crypto.Keccak256([]byte(prefix), msg)
}

func BodySum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func NewNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func SignWithNonce(key *ecdsa.PrivateKey, appID, audience, method, pathAndQuery string, body, payload []byte, now time.Time, nonce string) (map[string]string, error) {
	if payload == nil {
		payload = json.RawMessage("{}")
	}
	b := Marshal(&Message{
		Action:     method + ":" + pathAndQuery,
		Audience:   audience,
		BodySHA256: BodySum(body),
		ExpiresAt:  now.Add(signSeconds * time.Second).Unix(),
		Nonce:      nonce,
		Payload:    payload,
		Type:       TypeV1,
	})
	sig, err := crypto.Sign(HashMessage(b), key)
	if err != nil {
		return nil, err
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		AppIDHeader:     appID,
		MessageHeader:   base64.StdEncoding.EncodeToString(b),
		SignatureHeader: hex.EncodeToString(sig),
	}, nil
}

func Sign(key *ecdsa.PrivateKey, appID, audience, method, pathAndQuery string, body, payload []byte, now time.Time) (map[string]string, error) {
	nonce, err := NewNonce()
	if err != nil {
		return nil, err
	}
	return SignWithNonce(key, appID, audience, method, pathAndQuery, body, payload, now, nonce)
}

func Recover(msg, sig []byte) (common.Address, error) {
	if len(sig) != 65 {
		return common.Address{}, ErrBadSignature
	}
	c := make([]byte, 65)
	copy(c, sig)
	if c[64] >= 27 {
		c[64] -= 27
	}
	pub, err := crypto.SigToPub(HashMessage(msg), c)
	if err != nil {
		return common.Address{}, ErrBadSignature
	}
	return crypto.PubkeyToAddress(*pub), nil
}

func action(method string, req *http.Request) string {
	return method + ":" + req.URL.RequestURI()
}

func Verify(req *http.Request, ownAppID string, trust func(appID string) bool, resolver Resolver, nonces NonceStore, now time.Time) (string, json.RawMessage, error) {
	appID := req.Header.Get(AppIDHeader)
	if appID != "" && req.Header.Get("X-Wallet-Address") != "" {
		return "", nil, ErrMixedAuth
	}
	msgB64 := req.Header.Get(MessageHeader)
	sigHex := req.Header.Get(SignatureHeader)
	if appID == "" || msgB64 == "" || sigHex == "" {
		return "", nil, ErrMissingHeaders
	}
	raw, err := base64.StdEncoding.DecodeString(msgB64)
	if err != nil {
		return "", nil, ErrBadEncoding
	}
	var m Message
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return "", nil, ErrBadJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", nil, ErrBadJSON
	}
	if m.Type != TypeV1 {
		return "", nil, ErrWrongType
	}
	if m.Audience != ownAppID {
		return "", nil, ErrWrongAudience
	}
	if m.Action != action(req.Method, req) {
		return "", nil, ErrWrongAction
	}
	if m.ExpiresAt <= now.Unix() {
		return "", nil, ErrExpired
	}
	if m.ExpiresAt > now.Unix()+maxFutureSeconds {
		return "", nil, ErrTooFarFuture
	}
	if len(m.Nonce) != nonceHexLen || !isHex(m.Nonce) {
		return "", nil, ErrBadNonce
	}
	if trust != nil && !trust(appID) {
		return "", nil, ErrUntrustedApp
	}
	if resolver == nil {
		return "", nil, ErrResolve
	}
	signer, _, expiresAt, err := resolver.Resolve(req.Context(), appID)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrResolve, err)
	}
	if expiresAt.Before(now) {
		return "", nil, ErrResolve
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(sigHex, "0x"))
	if err != nil {
		return "", nil, ErrBadSignature
	}
	recovered, err := Recover(raw, sig)
	if err != nil {
		return "", nil, err
	}
	if recovered != signer {
		return "", nil, ErrSignerMismatch
	}
	// Only now: whoever cannot sign shall not make the callee hold a body.
	var body []byte
	if req.Body != nil {
		body, err = io.ReadAll(io.LimitReader(req.Body, maxBodyBytes))
		if err != nil {
			return "", nil, fmt.Errorf("%w: read body", ErrBodyMismatch)
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	if m.BodySHA256 != BodySum(body) {
		return "", nil, ErrBodyMismatch
	}
	if nonces == nil {
		return "", nil, ErrNonceSeen
	}
	fresh, err := nonces.Use(req.Context(), m.Nonce, time.Unix(m.ExpiresAt, 0))
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrNonceSeen, err)
	}
	if !fresh {
		return "", nil, ErrNonceSeen
	}
	return appID, m.Payload, nil
}

func isHex(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

type staticResolver struct {
	signers map[string]common.Address
	lease   time.Duration
}

func NewStaticResolver(appSigners string) (Resolver, error) {
	return newStaticResolver(appSigners, 10*time.Minute)
}

func newStaticResolver(appSigners string, lease time.Duration) (Resolver, error) {
	signers := map[string]common.Address{}
	if appSigners != "" {
		for _, pair := range strings.Split(appSigners, ",") {
			parts := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("appauth: bad APP_SIGNERS pair %q", pair)
			}
			if !common.IsHexAddress(parts[1]) {
				return nil, fmt.Errorf("appauth: bad signer address %q", parts[1])
			}
			signers[parts[0]] = common.HexToAddress(parts[1])
		}
	}
	return &staticResolver{signers: signers, lease: lease}, nil
}

func (s *staticResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	addr, ok := s.signers[appID]
	if !ok {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("appauth: unknown app %q", appID)
	}
	return addr, nil, time.Now().Add(s.lease), nil
}

func AppSignersFromEnv(appSigners, mockTee string) (Resolver, error) {
	if mockTee != "true" {
		return nil, nil
	}
	return NewStaticResolver(appSigners)
}
