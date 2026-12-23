package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func genAdminKey(t *testing.T) (*ecdsa.PrivateKey, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, crypto.PubkeyToAddress(key.PublicKey)
}

type e4StopGateway struct {
	mu    sync.Mutex
	calls []b9Call
	block map[string]chan struct{}
}

func (g *e4StopGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, b9Call{listing: l, method: method, path: pathAndQuery})
	block := g.block[l.AppID]
	g.mu.Unlock()
	if block != nil {
		<-block
	}
	if l.AppID == "prov-1" && method == http.MethodPost && pathAndQuery == "/api/sandbox" {
		return http.StatusOK, []byte(`{"id":"sbx-one","cpu":2,"memory":4,"disk":10}`), nil
	}
	return http.StatusOK, []byte(`{"id":"sbx-alt","cpu":2,"memory":4,"disk":10}`), nil
}

func (g *e4StopGateway) createsTo(appID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodPost && c.path == "/api/sandbox" && c.listing.AppID == appID {
			n++
		}
	}
	return n
}

func TestAdminStopEndsNewOrdersDuringACreate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	adminKey, adminAddr := genAdminKey(t)
	f.br.AdminAddresses = []common.Address{adminAddr}
	gw := &e4StopGateway{block: map[string]chan struct{}{}}
	release := make(chan struct{})
	gw.block["prov-1"] = release
	f.br.ProviderGateway = gw

	createDone := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
		createDone <- code
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gw.createsTo("prov-1") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gw.createsTo("prov-1") == 0 {
		t.Fatal("the create never reached the first provider")
	}

	stopHdr := f.signUserReq(t, http.MethodPost, "/v1/admin/providers/prov-1/stop", []byte(`{"reason":"hold on"}`), adminKey)
	code, body := f.call(t, http.MethodPost, "/v1/admin/providers/prov-1/stop", []byte(`{"reason":"hold on"}`), stopHdr)
	if code != http.StatusOK {
		t.Fatalf("the stop was answered %d %s", code, body)
	}

	close(release)
	select {
	case code := <-createDone:
		if code != http.StatusOK {
			t.Fatalf("the create ended %d instead of moving to the other provider", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the create never ended")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if len(orders) != 1 {
		t.Fatalf("%d open orders", len(orders))
	}
	if orders[0].ProviderAppID != "prov-2" {
		t.Fatalf("the order was placed at %s after the stop was answered", orders[0].ProviderAppID)
	}
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil || l.State != ListingStopped {
		t.Fatalf("prov-1 state after stop: %v %s", err, l.State)
	}
}
