package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type ProviderGateway interface {
	Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error)
}

var (
	createCallLimit   = 120 * time.Second
	actionCallLimit   = 60 * time.Second
	otherCallLimit    = 15 * time.Second
	connectCallLimit  = 10 * time.Second
	providerReadLimit = 10 * time.Second
	reaperQuietAfter  = 180 * time.Second
	orderClaimSpan    = 150 * time.Second
)

var (
	ErrRequestUnsent     = errors.New("acctbroker: the provider request could not be sent")
	ErrRequestUnanswered = errors.New("acctbroker: the provider request was sent and not answered")
)

func callLimitFor(method, pathAndQuery string) time.Duration {
	p := pathAndQuery
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if method == http.MethodPost && p == "/api/sandbox" {
		return createCallLimit
	}
	if strings.HasPrefix(p, "/api/sandbox/") {
		switch {
		case method == http.MethodDelete:
			return actionCallLimit
		case method == http.MethodPost && strings.HasSuffix(p, "/start"),
			method == http.MethodPost && strings.HasSuffix(p, "/stop"),
			method == http.MethodPost && strings.HasSuffix(p, "/archive"):
			return actionCallLimit
		}
	}
	return otherCallLimit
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
	tr := &http.Transport{TLSHandshakeTimeout: connectCallLimit}
	return &GatewayClient{key: key, appID: appID, pinned: pinned,
		client: &http.Client{Transport: tr, CheckRedirect: noRedirect}}
}

func (g *GatewayClient) SetPinSource(fn func(ctx context.Context, appID string) ([]string, error)) {
	g.pinSource = fn
}

func (g *GatewayClient) pinnedClient(appID string, pins []string) (*http.Client, error) {
	key := strings.Join(pins, ",")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pinnedClients == nil {
		g.pinnedClients = map[string]*http.Client{}
		g.pinnedConns = map[string]string{}
	}
	if c, ok := g.pinnedClients[appID]; ok && g.pinnedConns[appID] == key {
		return c, nil
	}
	if old, ok := g.pinnedClients[appID]; ok {
		old.Transport.(*http.Transport).CloseIdleConnections()
	}
	tr, err := pinnedTransport(pins)
	if err != nil {
		return nil, err
	}
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = connectCallLimit
	if g.dialOverride != nil {
		tr.DialContext = g.dialOverride
	}
	c := &http.Client{Transport: tr, CheckRedirect: noRedirect}
	g.pinnedClients[appID] = c
	g.pinnedConns[appID] = key
	return c, nil
}

func (g *GatewayClient) Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	client := g.client
	if g.pinned {
		if err := validateProviderURL(listing.URL); err != nil {
			return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
		}
		if g.pinSource == nil {
			return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, errNoTLSPins)
		}
		pins, err := g.pinSource(ctx, listing.AppID)
		if err != nil {
			return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
		}
		if len(pins) == 0 {
			return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, errNoTLSPins)
		}
		pinned, err := g.pinnedClient(listing.AppID, pins)
		if err != nil {
			return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
		}
		client = pinned
	}
	headers, err := appauth.Sign(g.key, g.appID, listing.AppID, method, pathAndQuery, body, payload, time.Now())
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
	}
	var wrote atomic.Bool
	trace := httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }}
	callCtx, cancel := context.WithTimeout(httptrace.WithClientTrace(ctx, &trace), callLimitFor(method, pathAndQuery))
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, method, listing.URL+pathAndQuery, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if !wrote.Load() {
			return 0, nil, fmt.Errorf("%w: %v", ErrRequestUnsent, err)
		}
		return 0, nil, fmt.Errorf("%w: %v", ErrRequestUnanswered, err)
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
