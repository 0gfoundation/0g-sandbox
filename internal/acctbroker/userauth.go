package acctbroker

import (
	"bytes"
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
)

var (
	ErrUserAuth      = errors.New("acctbroker: user auth failed")
	ErrBodyUnbound   = errors.New("acctbroker: message lacks body_sha256")
	ErrWrongProvider = errors.New("acctbroker: message names another provider")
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
	if req.Header.Get(appauth.AppIDHeader) != "" && req.Header.Get("X-Wallet-Address") != "" {
		return common.Address{}, nil, appauth.ErrMixedAuth
	}
	wallet := strings.ToLower(req.Header.Get("X-Wallet-Address"))
	msgB64 := req.Header.Get("X-Signed-Message")
	sigHex := req.Header.Get("X-Wallet-Signature")
	if wallet == "" || msgB64 == "" || sigHex == "" {
		return common.Address{}, nil, ErrUserAuth
	}
	raw, err := base64.StdEncoding.DecodeString(msgB64)
	if err != nil {
		return common.Address{}, nil, ErrUserAuth
	}
	var m walletMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return common.Address{}, nil, ErrUserAuth
	}
	if m.BodySHA256 == "" {
		return common.Address{}, nil, ErrBodyUnbound
	}
	if m.Action != req.Method+":"+req.URL.RequestURI() {
		return common.Address{}, nil, ErrUserAuth
	}
	if strings.ToLower(m.Provider) != strings.ToLower(b.SignerAddress.Hex()) {
		return common.Address{}, nil, ErrWrongProvider
	}
	now := b.Now().Unix()
	if m.ExpiresAt <= now || m.ExpiresAt > now+300 {
		return common.Address{}, nil, ErrUserAuth
	}
	if !strings.EqualFold(strings.TrimPrefix(m.BodySHA256, "0x"), appauth.BodySum(body)) {
		return common.Address{}, nil, ErrUserAuth
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(sigHex, "0x"))
	if err != nil {
		return common.Address{}, nil, ErrUserAuth
	}
	recovered, err := appauth.Recover(raw, sig)
	if err != nil {
		return common.Address{}, nil, ErrUserAuth
	}
	if strings.ToLower(recovered.Hex()) != wallet {
		return common.Address{}, nil, ErrUserAuth
	}
	if b.userNonces == nil {
		return common.Address{}, nil, ErrUserAuth
	}
	fresh, err := b.userNonces.Use(req.Context(), m.Nonce, time.Unix(m.ExpiresAt, 0))
	if err != nil || !fresh {
		return common.Address{}, nil, ErrUserAuth
	}
	return common.HexToAddress(wallet), m.Payload, nil
}

const (
	createBodyLimit     = 256 << 10
	userBodyLimit       = 64 << 10
	usageBodyLimit      = 4 << 20
)

var (
	infoBodyLimit      = int64(64 << 10)
	snapshotBodyLimit  = int64(8 << 20)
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
