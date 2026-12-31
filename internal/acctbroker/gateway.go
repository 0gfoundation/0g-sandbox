package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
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
	moveOnUntil       = 60 * time.Second
	slowRefusal       = 20 * time.Second // whoever takes longer to refuse a create is asked last for a while
	keyLookupLimit    = 5 * time.Second  // for the account service to name a key
	verdictLimit      = 10 * time.Second // for its verdict on a create or a start
	startTurnLimit    = 10 * time.Second // for a start to wait for the one of the same sandbox before it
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
	key          *ecdsa.PrivateKey
	appID        string
	pinned       bool
	client       *http.Client
	pinSource    func(ctx context.Context, appID, method, pathAndQuery string) ([]string, error)
	dialOverride func(ctx context.Context, network, addr string) (net.Conn, error)
}

func NewGateway(key *ecdsa.PrivateKey, appID string, pinned bool) *GatewayClient {
	return &GatewayClient{key: key, appID: appID, pinned: pinned,
		client: &http.Client{Transport: providerTransport(), CheckRedirect: noRedirect}}
}

func (g *GatewayClient) SetPinSource(fn func(ctx context.Context, appID, method, pathAndQuery string) ([]string, error)) {
	g.pinSource = fn
}

func (g *GatewayClient) pinnedClient(pins []string) (*http.Client, error) {
	tr, err := pinnedTransport(pins)
	if err != nil {
		return nil, err
	}
	if g.dialOverride != nil {
		tr.DialContext = g.dialOverride
	}
	return &http.Client{Transport: tr, CheckRedirect: noRedirect}, nil
}

func (g *GatewayClient) prepare(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (*http.Client, map[string]string, error) {
	client := g.client
	if g.pinned {
		if err := validateProviderURL(listing.URL); err != nil {
			return nil, nil, err
		}
		if g.pinSource == nil {
			return nil, nil, errNoTLSPins
		}
		pins, err := g.pinSource(ctx, listing.AppID, method, pathAndQuery)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errIdentityUnavailable, err)
		}
		if len(pins) == 0 {
			return nil, nil, errNoTLSPins
		}
		pinned, err := g.pinnedClient(pins)
		if err != nil {
			return nil, nil, err
		}
		client = pinned
	}
	headers, err := appauth.Sign(g.key, g.appID, listing.AppID, method, pathAndQuery, body, payload, time.Now())
	if err != nil {
		return nil, nil, err
	}
	return client, headers, nil
}

func (g *GatewayClient) newCall(ctx context.Context, client *http.Client, headers map[string]string, method, listingURL, pathAndQuery string, body []byte, span time.Duration) (*http.Response, func(), error) {
	var wrote atomic.Bool
	trace := httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }}
	callCtx, cancel := context.WithTimeout(httptrace.WithClientTrace(ctx, &trace), span)
	req, err := http.NewRequestWithContext(callCtx, method, listingURL+pathAndQuery, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		if !wrote.Load() {
			return nil, nil, fmt.Errorf("%w: %v", ErrRequestUnsent, err)
		}
		return nil, nil, fmt.Errorf("%w: %v", ErrRequestUnanswered, err)
	}
	// A 101 hands over the bare connection, which neither span nor cancel ends.
	if resp.StatusCode < 200 || resp.StatusCode > 599 {
		resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("%w: status %d", ErrRequestUnanswered, resp.StatusCode)
	}
	return resp, cancel, nil
}

func (g *GatewayClient) Forward(ctx context.Context, listing *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	client, headers, err := g.prepare(ctx, listing, method, pathAndQuery, body, payload)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
	}
	resp, cancel, err := g.newCall(ctx, client, headers, method, listing.URL, pathAndQuery, body, callLimitFor(method, pathAndQuery))
	if err != nil {
		return 0, nil, err
	}
	defer cancel()
	defer resp.Body.Close()
	respBody, err := readLimitedBody(resp.Body, providerAnswerLimit)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

func (g *GatewayClient) Stream(ctx context.Context, listing *Listing, method, pathAndQuery, contentType string, body, payload []byte, span time.Duration) (*http.Response, func(), error) {
	client, headers, err := g.prepare(ctx, listing, method, pathAndQuery, body, payload)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRequestUnsent, err)
	}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	return g.newCall(ctx, client, headers, method, listing.URL, pathAndQuery, body, span)
}
