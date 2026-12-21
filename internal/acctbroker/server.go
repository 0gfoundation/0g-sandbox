package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

type ProviderInfo struct {
	BrokerAppID string
	Rate        appauth.Rate
	SealedOnly  bool
}

type InfoClient interface {
	FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error)
}

type OwnerReader interface {
	AppOwner(ctx context.Context, appID string) (common.Address, error)
}

func (b *Broker) serveUsageReport(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotImplemented)
}

type resolvedApp struct {
	signer    common.Address
	tlsPins   []string
	expiresAt time.Time
}

type ownerEntry struct {
	owner common.Address
	at    time.Time
}

type Broker struct {
	Store           Store
	AppID           string
	ChainID         int64
	Registry        string
	Resolver        appauth.Resolver
	OwnerReader     OwnerReader
	InfoClient      InfoClient
	Accounts        AccountClient
	MaxItemAge      int64
	Now             func() time.Time
	Key             *ecdsa.PrivateKey
	SignerAddress   common.Address
	ProviderGateway ProviderGateway
	userNonces      appauth.NonceStore
	orderIDs        func() string

	resolverMu    sync.Mutex
	resolverCache map[string]resolvedApp
	ownerMu       sync.Mutex
	ownerCache    map[string]ownerEntry
	ownerCacheTTL time.Duration
	resolverLease time.Duration
}

func NewBroker(store Store, appID string, chainID int64, registry string, resolver appauth.Resolver, owners OwnerReader, info InfoClient, accounts AccountClient, now func() time.Time) *Broker {
	return &Broker{
		Store: store, AppID: appID, ChainID: chainID, Registry: registry,
		Resolver:      resolver,
		OwnerReader:   owners,
		InfoClient:    info,
		Accounts:      accounts,
		MaxItemAge:    3600,
		Now:           now,
		resolverCache: map[string]resolvedApp{},
		ownerCache:    map[string]ownerEntry{},
		ownerCacheTTL: 10 * time.Minute,
		resolverLease: 10 * time.Minute,
	}
}

func writeJSON(status int, v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func statusBody(status int) []byte {
	return writeJSON(status, map[string]any{"status": status})
}

func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return BadRequestJSON{}
	}
	return nil
}

type BadRequestJSON struct{}

func (BadRequestJSON) Error() string { return "bad json" }
