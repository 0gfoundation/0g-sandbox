package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type ProviderGateway interface {
	Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error)
}

type GatewayClient struct {
	key          *ecdsa.PrivateKey
	appID        string
	pinned       bool
	client       *http.Client
	pinSource    func(ctx context.Context, appID string) ([]string, error)
	dialOverride func(ctx context.Context, network, addr string) (net.Conn, error)
}

func NewGateway(key *ecdsa.PrivateKey, appID string, pinned bool) *GatewayClient {
	return &GatewayClient{key: key, appID: appID, pinned: pinned,
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}}
}

func (g *GatewayClient) SetPinSource(fn func(ctx context.Context, appID string) ([]string, error)) {
	g.pinSource = fn
}

func (g *GatewayClient) Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	client := g.client
	if g.pinned {
		if err := validateProviderURL(listing.URL); err != nil {
			return 0, nil, err
		}
		if g.pinSource == nil {
			return 0, nil, errNoTLSPins
		}
		pins, err := g.pinSource(ctx, listing.AppID)
		if err != nil {
			return 0, nil, err
		}
		if len(pins) == 0 {
			return 0, nil, errNoTLSPins
		}
		tr := pinnedTransport(pins)
		if g.dialOverride != nil {
			tr.DialContext = g.dialOverride
		}
		client = &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: noRedirect}
	}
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
	resp, err := client.Do(req)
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
