package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"io"
	"net/http"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type ProviderGateway interface {
	Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error)
}

type GatewayClient struct {
	key    *ecdsa.PrivateKey
	appID  string
	client *http.Client
}

func NewGateway(key *ecdsa.PrivateKey, appID string, pinned bool) *GatewayClient {
	return &GatewayClient{key: key, appID: appID, client: &http.Client{Timeout: 15 * time.Second}}
}

func (g *GatewayClient) Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	headers, err := appauth.Sign(g.key, g.appID, listing.AppID, method, pathAndQuery, body, payload, time.Now())
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, listing.URL+pathAndQuery, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}
