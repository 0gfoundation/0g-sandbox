package acctbroker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

var (
	ErrUserAuth      = errors.New("acctbroker: user auth failed")
	ErrBodyUnbound   = errors.New("acctbroker: message lacks body_sha256")
	ErrWrongProvider = errors.New("acctbroker: message names another provider")
	errNonceStore    = errors.New("acctbroker: the nonce could not be stored")
)

type walletMessage struct {
	Action     string          `json:"action"`
	BodySHA256 string          `json:"body_sha256"`
	ExpiresAt  int64           `json:"expires_at"`
	Nonce      string          `json:"nonce"`
	Payload    json.RawMessage `json:"payload"`
	Provider   string          `json:"provider"`
	ResourceID string          `json:"resource_id"`
}

func (b *Broker) AuthenticateUser(req *http.Request, body []byte) (common.Address, []byte, error) {
	addr, m, err := b.verifyWallet(req)
	if err != nil {
		return common.Address{}, nil, err
	}
	if !walletBodyMatches(m, body) {
		return common.Address{}, nil, ErrUserAuth
	}
	return addr, m.Payload, nil
}

func walletBodyMatches(m walletMessage, body []byte) bool {
	return strings.EqualFold(strings.TrimPrefix(m.BodySHA256, "0x"), appauth.BodySum(body))
}

func (b *Broker) verifyWallet(req *http.Request) (common.Address, walletMessage, error) {
	addr, m, err := b.readWallet(req)
	if err == nil {
		err = b.useNonce(req.Context(), m)
	}
	if err != nil {
		return common.Address{}, walletMessage{}, err
	}
	return addr, m, nil
}

// readWallet checks a signed request in everything but whether it is new.
func (b *Broker) readWallet(req *http.Request) (common.Address, walletMessage, error) {
	var zero walletMessage
	if req.Header.Get(appauth.AppIDHeader) != "" && req.Header.Get("X-Wallet-Address") != "" {
		return common.Address{}, zero, appauth.ErrMixedAuth
	}
	wallet := strings.ToLower(req.Header.Get("X-Wallet-Address"))
	msgB64 := req.Header.Get("X-Signed-Message")
	sigHex := req.Header.Get("X-Wallet-Signature")
	if wallet == "" || msgB64 == "" || sigHex == "" {
		return common.Address{}, zero, ErrUserAuth
	}
	raw, err := base64.StdEncoding.DecodeString(msgB64)
	if err != nil {
		return common.Address{}, zero, ErrUserAuth
	}
	var m walletMessage
	if err := spelledOnce(raw, "action", "body_sha256", "expires_at", "nonce", "payload", "provider", "resource_id"); err != nil {
		return common.Address{}, zero, ErrUserAuth
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return common.Address{}, zero, ErrUserAuth
	}
	if m.BodySHA256 == "" {
		return common.Address{}, zero, ErrBodyUnbound
	}
	if m.Action != req.Method+":"+req.URL.RequestURI() {
		return common.Address{}, zero, ErrUserAuth
	}
	if strings.ToLower(m.Provider) != strings.ToLower(b.SignerAddress.Hex()) {
		return common.Address{}, zero, ErrWrongProvider
	}
	now := b.Now().Unix()
	if m.ExpiresAt <= now || m.ExpiresAt > now+300 {
		return common.Address{}, zero, ErrUserAuth
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(sigHex, "0x"))
	if err != nil {
		return common.Address{}, zero, ErrUserAuth
	}
	recovered, err := appauth.Recover(raw, sig)
	if err != nil {
		return common.Address{}, zero, ErrUserAuth
	}
	if strings.ToLower(recovered.Hex()) != wallet {
		return common.Address{}, zero, ErrUserAuth
	}
	return common.HexToAddress(wallet), m, nil
}

func (b *Broker) useNonce(ctx context.Context, m walletMessage) error {
	if b.userNonces == nil {
		return ErrUserAuth
	}
	fresh, err := b.userNonces.Use(ctx, m.Nonce, time.Unix(m.ExpiresAt, 0))
	if err != nil {
		zap.L().Error("could not store the nonce of a signed request", zap.Error(err))
		return errNonceStore
	}
	if !fresh {
		return ErrUserAuth
	}
	return nil
}

const (
	createBodyLimit = 256 << 10
	userBodyLimit   = 64 << 10
	usageBodyLimit  = 4 << 20
)

var (
	infoBodyLimit       = int64(64 << 10)
	snapshotBodyLimit   = int64(8 << 20)
	providerAnswerLimit = int64(1 << 20)
)

var errBodyTooLarge = errors.New("acctbroker: request body too large")

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errBodyTooLarge
	}
	return body, nil
}

func readAll(r *http.Request) ([]byte, error) {
	return readAllLimit(r, userBodyLimit)
}

func readAllLimit(r *http.Request, max int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errBodyTooLarge
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}
