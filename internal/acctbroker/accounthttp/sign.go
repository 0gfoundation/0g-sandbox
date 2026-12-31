package accounthttp

import (
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	timestampHeader = "X-0G-Timestamp"
	signatureHeader = "X-0G-Signature"
)

var errMalformedSignature = fmt.Errorf("accounthttp: a signature is not 65 bytes in hex")

func signingString(method, uri string, ts int64, body []byte) string {
	return "0g-account|" + method + "|" + uri + "|" + strconv.FormatInt(ts, 10) + "|" + appauth.BodySum(body)
}

func signText(key *ecdsa.PrivateKey, text string) (string, error) {
	sig, err := crypto.Sign(appauth.HashMessage([]byte(text)), key)
	if err != nil {
		return "", fmt.Errorf("accounthttp: signing the call: %w", err)
	}
	sig[crypto.RecoveryIDOffset] += 27
	return "0x" + hex.EncodeToString(sig), nil
}

func signRequest(req *http.Request, key *ecdsa.PrivateKey, body []byte, now time.Time) error {
	stamp := strconv.FormatInt(now.Unix(), 10)
	sig, err := signText(key, signingString(req.Method, req.URL.RequestURI(), now.Unix(), body))
	if err != nil {
		return err
	}
	req.Header.Set(timestampHeader, stamp)
	req.Header.Set(signatureHeader, sig)
	return nil
}
