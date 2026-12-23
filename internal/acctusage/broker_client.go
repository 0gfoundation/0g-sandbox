package acctusage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var (
	reportSilence = 15 * time.Second
	connectLimit  = 10 * time.Second
)

var errNoPin = errors.New("no certificate matching the broker's pinned TLS keys")

type clientCache struct {
	mu         sync.Mutex
	client     *http.Client
	clientPins string
	mockClient *http.Client
}

// A redirect leads to a machine that nobody has pinned.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func pinnedClient(ctx context.Context, limit time.Duration, mock bool, pins func(context.Context) ([]string, error), cache *clientCache) (*http.Client, error) {
	if mock {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.mockClient == nil {
			cache.mockClient = &http.Client{Timeout: limit, CheckRedirect: noRedirect}
		}
		return cache.mockClient, nil
	}
	if pins == nil {
		return nil, errNoPin
	}
	got, err := pins(ctx)
	if err != nil {
		return nil, err
	}
	if len(got) == 0 {
		return nil, errNoPin
	}
	key := strings.Join(sortedPins(got), ",")
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.client != nil && cache.clientPins == key {
		return cache.client, nil
	}
	tlsCfg, err := appauth.PinnedTLSConfig(got)
	if err != nil {
		return nil, err
	}
	if cache.client != nil {
		cache.client.CloseIdleConnections()
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: connectLimit}).DialContext,
		TLSHandshakeTimeout: connectLimit,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		HTTP2:               &http.HTTP2Config{SendPingTimeout: reportSilence, PingTimeout: reportSilence},
	}
	cache.client = &http.Client{Transport: transport, Timeout: limit, CheckRedirect: noRedirect}
	cache.clientPins = key
	return cache.client, nil
}

func sortedPins(pins []string) []string {
	out := append([]string(nil), pins...)
	sort.Strings(out)
	return out
}

func appSignedRequest(ctx context.Context, key *ecdsa.PrivateKey, ownAppID, audience, baseURL, method, path string, body, payload []byte, now time.Time) (*http.Request, error) {
	hdr, err := appauth.Sign(key, ownAppID, audience, method, path, body, json.RawMessage(payload), now)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(baseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req, nil
}
