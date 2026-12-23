package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

type ChainOwnerReader struct {
	client *ethclient.Client
	tapp   *chain.TappRegistry
}

func NewChainOwnerReader(ctx context.Context, rpcURL, registryAddress string) (*ChainOwnerReader, error) {
	client, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return nil, err
	}
	tapp, err := chain.NewTappRegistry(common.HexToAddress(registryAddress), client)
	if err != nil {
		client.Close()
		return nil, err
	}
	return &ChainOwnerReader{client: client, tapp: tapp}, nil
}

var ErrAppNotVerified = errors.New("acctbroker: the app is not verified")

func (c *ChainOwnerReader) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	info, err := c.tapp.GetAppInfo(&bind.CallOpts{Context: ctx}, appID)
	if err != nil {
		if isChainNotFound(err) {
			return common.Address{}, fmt.Errorf("%w: %v", ErrAppNotVerified, err)
		}
		return common.Address{}, fmt.Errorf("tapp.GetAppInfo: %w", err)
	}
	if info.Owner == (common.Address{}) {
		return common.Address{}, fmt.Errorf("%w: the registry names no owner", ErrAppNotVerified)
	}
	return info.Owner, nil
}

// isChainNotFound: the registry reverts for an app it does not know. "not found"
// is what a node says that lags behind ("header not found"), so it is no answer.
func isChainNotFound(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "revert")
}

func (c *ChainOwnerReader) Close() error {
	c.client.Close()
	return nil
}

type HTTPInfoClient struct {
	Pinned        bool
	Timeout       time.Duration
	Client        *http.Client
	dialOverride  func(ctx context.Context, network, addr string) (net.Conn, error)
	mu            *sync.Mutex
	pinnedMap     map[string]string
	pinnedClients map[string]*http.Client
}

func (h *HTTPInfoClient) transportClient(url string, pins []string) (*http.Client, error) {
	h.ensureMu()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pinnedClients == nil {
		h.pinnedClients = map[string]*http.Client{}
		h.pinnedMap = map[string]string{}
	}
	key := strings.Join(pins, ",")
	if c, ok := h.pinnedClients[url]; ok && h.pinnedMap[url] == key {
		return c, nil
	}
	if old, ok := h.pinnedClients[url]; ok {
		if tr, ok := old.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	pinCfg, err := appauth.PinnedTLSConfig(pins)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{TLSClientConfig: pinCfg}
	transport.IdleConnTimeout = 90 * time.Second
	if h.dialOverride != nil {
		transport.DialContext = h.dialOverride
	} else {
		transport.DialContext = guardedDialer().DialContext
	}
	if h.Timeout > 0 {
		transport.TLSHandshakeTimeout = h.Timeout
	}
	c := &http.Client{Transport: transport, Timeout: providerReadLimit, CheckRedirect: noRedirect}
	h.pinnedClients[url] = c
	h.pinnedMap[url] = key
	return c, nil
}

func (h *HTTPInfoClient) ensureMu() {
	if h.mu == nil {
		h.mu = &sync.Mutex{}
	}
}

type providerInfoBody struct {
	SealedOnly bool `json:"sealed_only"`
	Account    struct {
		BrokerAppID string       `json:"broker_app_id"`
		Rate        appauth.Rate `json:"rate"`
		Payout      string       `json:"payout"`
		Region      string       `json:"region"`
	} `json:"account"`
}

var (
	providerImageHash = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	providerPayout    = regexp.MustCompile(`^0x[0-9a-f]{40}$`)
)

func (h *HTTPInfoClient) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	var client *http.Client
	var err error
	switch {
	case h.Client != nil:
		client = h.Client
	case h.Pinned:
		if err := validateProviderURL(url); err != nil {
			return nil, err
		}
		if len(pins) == 0 {
			return nil, errNoTLSPins
		}
		client, err = h.transportClient(url, pins)
		if err != nil {
			return nil, err
		}
	default:
		client = &http.Client{Transport: &http.Transport{}, Timeout: providerReadLimit, CheckRedirect: noRedirect}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/info", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("acctbroker: /api/info status %d", resp.StatusCode)
	}
	var body providerInfoBody
	raw, err := readLimitedBody(resp.Body, infoBodyLimit)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	region := body.Account.Region
	if !appauth.KnownRegion(region) {
		region = ""
	}
	payout := strings.ToLower(body.Account.Payout)
	if !providerPayout.MatchString(payout) || common.HexToAddress(payout) == (common.Address{}) {
		payout = ""
	}
	return &ProviderInfo{
		BrokerAppID: body.Account.BrokerAppID,
		Rate:        body.Account.Rate,
		SealedOnly:  body.SealedOnly,
		Payout:      payout,
		Region:      region,
	}, nil
}

func (h *HTTPInfoClient) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	var client *http.Client
	var err error
	switch {
	case h.Client != nil:
		client = h.Client
	case h.Pinned:
		if err := validateProviderURL(url); err != nil {
			return nil, err
		}
		if len(pins) == 0 {
			return nil, errNoTLSPins
		}
		client, err = h.transportClient(url, pins)
		if err != nil {
			return nil, err
		}
	default:
		client = &http.Client{Transport: &http.Transport{}, Timeout: providerReadLimit, CheckRedirect: noRedirect}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/snapshots", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("acctbroker: /api/snapshots status %d", resp.StatusCode)
	}
	body, err := readLimitedBody(resp.Body, snapshotBodyLimit)
	if err != nil {
		return nil, err
	}
	list := []SnapshotSize{}
	if err := json.Unmarshal(body, &list); err != nil {
		var wrapped struct {
			Items []SnapshotSize `json:"items"`
		}
		if err := json.Unmarshal(body, &wrapped); err != nil {
			return nil, err
		}
		list = wrapped.Items
	}
	active := []SnapshotSize{}
	for _, sn := range list {
		if sn.State != "active" {
			continue
		}
		if !providerImageHash.MatchString(sn.ImageHash) {
			sn.ImageHash = ""
		}
		active = append(active, sn)
	}
	return active, nil
}
