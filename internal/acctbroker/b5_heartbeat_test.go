package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestB5EmptyHeartbeatBeforeTheFirstListingIs200(t *testing.T) {
	f := newHTTPUsageFixture(t)
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.FirstListedAt = time.Now().Unix()
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	window := alignedNow() - 60
	raw := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	code, body := b3ServeBody(f, f.provKey, "prov-1", 51, raw)
	if code != 200 {
		t.Fatalf("an empty heartbeat before the first listing answered %d, want 200", code)
	}
	if string(body) != `{"sandboxes":{}}` {
		t.Fatalf("heartbeat body = %s, want the empty sandbox map", body)
	}
}

func TestB5AReportWithItemsKeepsTheFirstListingRule(t *testing.T) {
	f := newHTTPUsageFixture(t)
	window := alignedNow() - 60
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.FirstListedAt = window + 60 + 121
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	raw := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	if code := b3Serve(f, f.provKey, "prov-1", 52, raw); code != 400 {
		t.Fatalf("a report with items before the first listing answered %d, want 400", code)
	}
}

func b3ServeBody(f *httpUsageFixture, key *ecdsa.PrivateKey, appID string, nonce int64, raw []byte) (int, []byte) {
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("b5%030x", nonce))
	if err != nil {
		return -1, nil
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}
