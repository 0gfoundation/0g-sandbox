package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type ProviderGateway interface {
	Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error)
}

type GatewayClient struct {
	key           *ecdsa.PrivateKey
	appID         string
	pinned        bool
	client        *http.Client
	pinSource     func(ctx context.Context, appID string) ([]string, error)
	dialOverride  func(ctx context.Context, network, addr string) (net.Conn, error)
	mu            sync.Mutex
	pinnedConns   map[string]string
	pinnedClients map[string]*http.Client
}

func NewGateway(key *ecdsa.PrivateKey, appID string, pinned bool) *GatewayClient {
	return &GatewayClient{key: key, appID: appID, pinned: pinned,
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}}
}

func (g *GatewayClient) SetPinSource(fn func(ctx context.Context, appID string) ([]string, error)) {
	g.pinSource = fn
}

func (g *GatewayClient) pinnedClient(appID string, pins []string) *http.Client {
	key := strings.Join(pins, ",")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pinnedClients == nil {
		g.pinnedClients = map[string]*http.Client{}
		g.pinnedConns = map[string]string{}
	}
	if c, ok := g.pinnedClients[appID]; ok && g.pinnedConns[appID] == key {
		return c
	}
	if old, ok := g.pinnedClients[appID]; ok {
		old.Transport.(*http.Transport).CloseIdleConnections()
	}
	tr := pinnedTransport(pins)
	tr.IdleConnTimeout = 90 * time.Second
	if g.dialOverride != nil {
		tr.DialContext = g.dialOverride
	}
	c := &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: noRedirect}
	g.pinnedClients[appID] = c
	g.pinnedConns[appID] = key
	return c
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
		client = g.pinnedClient(listing.AppID, pins)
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
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, providerAnswerLimit+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(respBody)) > providerAnswerLimit {
		return resp.StatusCode, nil, errBodyTooLarge
	}
	return resp.StatusCode, respBody, nil
}
