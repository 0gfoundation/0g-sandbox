package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

type b4LoopOwner struct {
	addr common.Address
}

func (o *b4LoopOwner) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	return o.addr, nil
}

type loopCode struct{}

func (loopCode) RunningCode(ctx context.Context, appID string) (appcode.Running, error) {
	return appcode.Running{Nodes: []appcode.Node{{Signer: "node-1",
		Starts: []appcode.Start{{At: 1, Result: "success", Proven: true,
			ComposeHash: strings.Repeat("a", 96),
			Images:      map[string]string{"sandbox": "sha256:" + strings.Repeat("b", 64)}}}}}}, nil
}

func approvedList(t *testing.T) *appcode.List {
	t.Helper()
	raw := "{\"releases\":[{\"name\":\"provider 0.6.0\",\"compose_hash\":\"" + strings.Repeat("a", 96) +
		"\",\"images\":{\"sandbox\":\"sha256:" + strings.Repeat("b", 64) + "\"}}]}"
	list, err := appcode.ParseList([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestB4RefreshLoopRetriesAFailingListingEveryMinute(t *testing.T) {
	prevRetry, prevRefresh := listingRetryEvery, listingRefreshEvery
	listingRetryEvery, listingRefreshEvery = 40*time.Millisecond, time.Hour
	defer func() { listingRetryEvery, listingRefreshEvery = prevRetry, prevRefresh }()

	var failInfo atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			if failInfo.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write([]byte(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":150,"mem_gb_ksec_micros":1,"disk_gb_kmin_micros":1}}}`))
		case "/api/snapshots":
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	store, err := acctbroker.OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	owner := common.HexToAddress("0x7777")
	resolver, err := appauth.NewStaticResolver("prov-1=0x0000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	br := &acctbroker.Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Resolver: resolver, MaxItemAge: 3600,
		InfoClient:  &acctbroker.HTTPInfoClient{Client: srv.Client()},
		OwnerReader: &b4LoopOwner{addr: owner},
		Now:         func() time.Time { return time.Now() },
	}
	br.Approved = approvedList(t)
	br.CodeReader = &loopCode{}
	l := &acctbroker.Listing{AppID: "prov-1", URL: srv.URL, Registry: br.Registry, ChainID: br.ChainID,
		Owner: strings.ToLower(owner.Hex()), Nonce: "prov-1", ExpiresAt: time.Now().Add(time.Hour).Unix(),
		State: acctbroker.ListingListed, BrokerAppID: "broker-1",
		Rate:          appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1},
		FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1}
	if err := store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if applied, err := store.AdmitListing(context.Background(), "prov-1", "0xadmin", strings.ToLower(owner.Hex()), 1); err != nil || !applied {
		t.Fatal(applied, err)
	}

	failInfo.Store(true)
	if err := br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	live, err := store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if live.State != acctbroker.ListingListed {
		t.Fatalf("state after the first failure = %s", live.State)
	}
	failInfo.Store(false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go refreshLoop(ctx, br, zap.NewNop(), &passTracker{})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		live, err := store.GetListing(context.Background(), "prov-1")
		if err != nil {
			t.Fatal(err)
		}
		if live.RefreshNote == "" && live.Rate.CPUKSecMicros == 150 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the retry pass did not recover the failing listing within its minute: state %s note %q rate %d",
		live.State, live.RefreshNote, live.Rate.CPUKSecMicros)
}
