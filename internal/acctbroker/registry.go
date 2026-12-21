package acctbroker

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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

func NewChainOwnerReader(rpcURL, registryAddress string) (*ChainOwnerReader, error) {
	client, err := ethclient.Dial(rpcURL)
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

func (c *ChainOwnerReader) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	info, err := c.tapp.GetAppInfo(&bind.CallOpts{Context: ctx}, appID)
	if err != nil {
		return common.Address{}, fmt.Errorf("tapp.GetAppInfo: %w", err)
	}
	return info.Owner, nil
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

func (h *HTTPInfoClient) transportClient(url string, pins []string) *http.Client {
	h.ensureMu()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pinnedClients == nil {
		h.pinnedClients = map[string]*http.Client{}
		h.pinnedMap = map[string]string{}
	}
	key := strings.Join(pins, ",")
	if c, ok := h.pinnedClients[url]; ok && h.pinnedMap[url] == key {
		return c
	}
	if old, ok := h.pinnedClients[url]; ok {
		if tr, ok := old.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, VerifyPeerCertificate: pinVerifier(pins),
	}}
	transport.IdleConnTimeout = 90 * time.Second
	if h.dialOverride != nil {
		transport.DialContext = h.dialOverride
	} else {
		transport.DialContext = guardedDialer().DialContext
	}
	if h.Timeout > 0 {
		transport.TLSHandshakeTimeout = h.Timeout
	}
	c := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: noRedirect}
	h.pinnedClients[url] = c
	h.pinnedMap[url] = key
	return c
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
	} `json:"account"`
}

func (h *HTTPInfoClient) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	var client *http.Client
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
		client = h.transportClient(url, pins)
	default:
		client = &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second, CheckRedirect: noRedirect}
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
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&body); err != nil {
		return nil, err
	}
	return &ProviderInfo{
		BrokerAppID: body.Account.BrokerAppID,
		Rate:        body.Account.Rate,
		SealedOnly:  body.SealedOnly,
	}, nil
}

func (h *HTTPInfoClient) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	var client *http.Client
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
		client = h.transportClient(url, pins)
	default:
		client = &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second, CheckRedirect: noRedirect}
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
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
		active = append(active, sn)
		if len(active) == 500 {
			break
		}
	}
	return active, nil
}

func pinVerifier(pins []string) func([][]byte, [][]*x509.Certificate) error {
	allowed := map[string]bool{}
	for _, p := range pins {
		allowed[strings.ToLower(p)] = true
	}
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("acctbroker: tls pin mismatch")
		}
		cert, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		if allowed[hex.EncodeToString(sum[:])] {
			return nil
		}
		return errors.New("acctbroker: tls pin mismatch")
	}
}
