package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type b3Resolver struct {
	mu       sync.Mutex
	calls    int64
	delay    time.Duration
	hangFor  map[string]bool
	signers  map[string]common.Address
	lifetime time.Duration
}

func (r *b3Resolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	if r.hangFor[appID] {
		<-ctx.Done()
		return common.Address{}, nil, time.Time{}, ctx.Err()
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	r.mu.Lock()
	signer, ok := r.signers[appID]
	r.mu.Unlock()
	if !ok {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("no identity for %s", appID)
	}
	lifetime := r.lifetime
	if lifetime == 0 {
		lifetime = time.Hour
	}
	return signer, nil, time.Now().Add(lifetime), nil
}

func b3Raw(f *httpUsageFixture, report map[string]any) []byte {
	raw, _ := json.Marshal(report)
	return raw
}

func b3Serve(f *httpUsageFixture, key *ecdsa.PrivateKey, appID string, nonce int64, raw []byte) int {
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("b3%030x", nonce))
	if err != nil {
		return -1
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestB3FiftyConcurrentExpiredReportsShareOneLookup(t *testing.T) {
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	res := &b3Resolver{delay: 400 * time.Millisecond, signers: map[string]common.Address{"prov-1": provSigner}}
	f.br.Resolver = res
	window := alignedNow() - 60
	raw := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var nonOK int
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int64) {
			defer wg.Done()
			code := b3Serve(f, f.provKey, "prov-1", n, raw)
			if code != http.StatusOK {
				mu.Lock()
				nonOK++
				mu.Unlock()
			}
		}(int64(i) + 1)
	}
	wg.Wait()
	if nonOK != 0 {
		t.Fatalf("%d of 50 concurrent reports failed", nonOK)
	}
	if got := res.calls; got != 1 {
		t.Fatalf("50 concurrent reports caused %d identity lookups, want 1", got)
	}
}

func TestB3NoLookupInsideARequestAfterTheFirst(t *testing.T) {
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	res := &b3Resolver{delay: 400 * time.Millisecond, signers: map[string]common.Address{"prov-1": provSigner}, lifetime: 300 * time.Second}
	f.br.Resolver = res

	window := alignedNow() - 60
	first := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	if code := b3Serve(f, f.provKey, "prov-1", 1, first); code != http.StatusOK {
		t.Fatalf("first report: %d", code)
	}
	for i := 0; i < 15; i++ {
		raw := b3Raw(f, map[string]any{
			"window_start": window - int64(60*(i+1)), "window_end": window - int64(60*i),
			"items": []map[string]any{
				{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
					"run_secs": 45, "present": true, "closed": false},
			},
		})
		start := time.Now()
		code := b3Serve(f, f.provKey, "prov-1", int64(i+2), raw)
		elapsed := time.Since(start)
		if code != http.StatusOK {
			t.Fatalf("report %d: %d", i, code)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("report %d waited in the request for a lookup: %s", i, elapsed)
		}
	}
}

func TestB3HangingLookupAnswers503AndLeavesOtherProvidersAlone(t *testing.T) {
	setLimit(t, &resolveWaitLimit, 400*time.Millisecond)
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	prov2Key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	prov2Signer := crypto.PubkeyToAddress(prov2Key.PublicKey)
	res := &b3Resolver{hangFor: map[string]bool{"prov-1": true},
		signers: map[string]common.Address{"prov-1": provSigner, "prov-2": prov2Signer}}
	f.br.Resolver = res
	now := f.br.Now().Unix()
	at := now - 7200
	if err := f.store.UpsertListing(context.Background(), &Listing{AppID: "prov-2", URL: "https://prov-2.example",
		Registry: f.br.Registry, ChainID: f.br.ChainID, Owner: "0xowner2", Nonce: "n2", ExpiresAt: now + 3600,
		State: ListingListed, BrokerAppID: "broker-1", FirstListedAt: at, CreatedAt: at, UpdatedAt: at,
		Rate: appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}}); err != nil {
		t.Fatal(err)
	}
	f.br.SetTrustedApp("prov-2")

	window := alignedNow() - 60
	hung := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	answ := make(chan int, 1)
	go func() { answ <- b3Serve(f, f.provKey, "prov-1", 1, hung) }()
	other := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	if code := b3Serve(f, prov2Key, "prov-2", 2, other); code != http.StatusOK {
		t.Fatalf("prov-2 heartbeat while prov-1's lookup hung: %d, want 200", code)
	}
	select {
	case code := <-answ:
		if code != http.StatusServiceUnavailable {
			t.Fatalf("the report of the provider whose lookup hangs answered %d, want 503", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the report of the provider whose lookup hangs never answered 503")
	}
}

func TestB3CreateAgainstAHangingLookupAnswers503InTime(t *testing.T) {
	setLimit(t, &resolveWaitLimit, 400*time.Millisecond)
	f := newUserFixture(t)
	f.addListings()
	setLimit(t, &createCallLimit, 30*time.Second)
	res := &b3Resolver{hangFor: map[string]bool{"prov-1": true}}
	f.br.Resolver = res
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.URL = "https://prov-1.example"
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	gw := NewGateway(f.br.Key, f.br.AppID, true)
	gw.SetPinSource(f.br.PinsFor)
	f.br.ProviderGateway = gw
	code := make(chan int, 1)
	go func() {
		body := createBody(f, func(b map[string]any) {
			b["provider_app_id"] = "prov-1"
		})
		path := "/api/sandbox"
		req, _ := http.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		for k, v := range f.signUserReq(t, http.MethodPost, path, body, f.key) {
			req.Header.Set(k, v)
		}
		rec := httptestRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		code <- rec.Code
	}()
	select {
	case c := <-code:
		if c != http.StatusServiceUnavailable {
			t.Fatalf("create against a hanging lookup answered %d, want 503", c)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the create against a hanging lookup never answered 503")
	}
}
