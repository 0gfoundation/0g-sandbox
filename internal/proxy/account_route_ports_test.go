package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type portsUpstream struct {
	srv     *httptest.Server
	cma     *[][]byte
	mu      sync.Mutex
	deletes int
	failDel bool
}

func (u *portsUpstream) deletionCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.deletes
}

func portsAnswer(answerPorts bool) string {
	if answerPorts {
		return `{"id":"sb-new","state":"started","publicPorts":[8080]}`
	}
	return `{"id":"sb-new","state":"started"}`
}

func newPortsFixture(t *testing.T, answerPorts, failFirstDelete bool) (*accountRouteFixture, *portsUpstream) {
	t.Helper()
	up := &portsUpstream{cma: &[][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sandbox", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode([]daytona.Sandbox{}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/snapshots/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/snapshots/")
		json.NewEncoder(w).Encode(map[string]any{"id": name, "name": name, "cpu": 1, "mem": 1, "state": "active"}) //nolint:errcheck
	})
	mux.HandleFunc("POST /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		*up.cma = append(*up.cma, buf)
		up.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, portsAnswer(answerPorts)) //nolint:errcheck
	})
	mux.HandleFunc("DELETE /api/sandbox/", func(w http.ResponseWriter, _ *http.Request) {
		up.mu.Lock()
		up.deletes++
		fail := up.failDel && up.deletes == 1
		up.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	up.srv = httptest.NewServer(mux)
	t.Cleanup(up.srv.Close)
	f := newAccountRouteFixtureRaw(t, up.srv, up.cma)
	up.failDel = failFirstDelete
	return f, up
}

func lastOrderLedger(t *testing.T, f *accountRouteFixture, orderID string) orderLedger {
	t.Helper()
	v, err := f.rdb.Get(context.Background(), "acctorder:"+orderID).Result()
	if err != nil {
		t.Fatalf("order key %s: %v", orderID, err)
	}
	var led orderLedger
	if json.Unmarshal([]byte(v), &led) != nil {
		t.Fatalf("order key %s holds %q", orderID, v)
	}
	return led
}

func usageWindows(t *testing.T, f *accountRouteFixture) int {
	t.Helper()
	n := 0
	for _, k := range f.mr.Keys() {
		if strings.HasPrefix(k, "acct:win:") {
			n++
		}
	}
	return n
}

func newSealedAccountFixture(t *testing.T) *accountRouteFixture {
	t.Helper()
	images := map[string][2][]byte{
		"": fixtureImage(testSealEntrypoint, "sha256:"+strings.Repeat("1", 64)),
	}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		image := images[""]
		manifest, config := image[0], image[1]
		body := manifest
		if strings.Contains(r.URL.Path, "/blobs/") {
			body = config
		} else {
			w.Header().Set("Docker-Content-Digest", fmt.Sprintf("sha256:%x", sha256.Sum256(manifest)))
		}
		io.WriteString(w, string(body)) //nolint:errcheck
	}))
	t.Cleanup(registry.Close)
	image := strings.TrimPrefix(strings.Replace(registry.URL, "127.0.0.1", "localhost", 1), "http://") + "/sealed:test"
	records := []map[string]any{{
		"id": testSealSnapshotID, "name": "sealed", "cpu": 1, "mem": 1, "state": "active",
		"imageName": image, "ref": runnerRef(image, "runner"),
	}}
	up := &portsUpstream{cma: &[][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/snapshots", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"items": records, "totalPages": 1}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/snapshots/", func(w http.ResponseWriter, r *http.Request) {
		ref := strings.TrimPrefix(r.URL.Path, "/api/snapshots/")
		for _, rec := range records {
			if rec["id"] == ref || rec["name"] == ref {
				json.NewEncoder(w).Encode(rec) //nolint:errcheck
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("POST /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		*up.cma = append(*up.cma, buf)
		up.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, portsAnswer(false)) //nolint:errcheck
	})
	mux.HandleFunc("DELETE /api/sandbox/", func(w http.ResponseWriter, _ *http.Request) {
		up.mu.Lock()
		up.deletes++
		up.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	up.srv = httptest.NewServer(mux)
	t.Cleanup(up.srv.Close)
	f := newAccountRouteFixtureRaw(t, up.srv, up.cma)
	appKey := f.key
	f.h.sealKey = appKey
	f.h.SealIssuer = func(context.Context) (SealIssuer, error) { return testSealIssuer(), nil }
	return f
}

func TestAccountCreateWithPublicPortsDroppedByTheBackendStopsTheOrder(t *testing.T) {
	f, up := newPortsFixture(t, false, false)
	body := []byte(`{"snapshot":"snap-x","publicPorts":[8080]}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-p1"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("a backend that drops publicPorts must answer 502, got %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "publicPorts is not supported by this provider's Daytona backend") {
		t.Errorf("the 502 must carry the wallet route's error text, got %s", w.Body.String())
	}
	if up.deletionCount() != 1 {
		t.Errorf("the sandbox must be deleted once, got %d", up.deletionCount())
	}
	if led := lastOrderLedger(t, f, "o-p1"); led.State != orderStateClosed {
		t.Errorf("the order must end closed, got %+v", led)
	}
	if n := usageWindows(t, f); n != 0 {
		t.Errorf("nothing may be billed, found %d usage window keys", n)
	}
}

func TestAccountCreateWithPublicPortsDroppedAndFailingFirstDeleteStillClosesTheOrder(t *testing.T) {
	f, _ := newPortsFixture(t, false, true)
	body := []byte(`{"snapshot":"snap-x","publicPorts":[8080]}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-p2"))
	if w.Code != http.StatusBadGateway {
		t.Fatal("the create must answer 502")
	}
	if led := lastOrderLedger(t, f, "o-p2"); led.State != orderStateClosed {
		t.Errorf("the order must end closed even when the first delete fails, got %+v", led)
	}
	closeOrderThroughSampler(t, f)
	rec, err := f.h.Account.Ledger.Get(context.Background(), "sb-new")
	if err != nil || !rec.Closed {
		t.Errorf("the resumable close must finish the record, got %+v %v", rec, err)
	}
	if n, _ := f.rdb.Exists(context.Background(), "acct:delint:sb-new").Result(); n != 0 {
		t.Error("the delete intent must be cleared once the close finishes")
	}
}

func TestAccountSealedCreateDroppedByTheBackendStopsTheOrder(t *testing.T) {
	f := newSealedAccountFixture(t)
	body := []byte(`{"snapshot":"sealed","sealed":true}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-p3"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("a sealed create whose publicPorts default is dropped must answer 502, got %d %s", w.Code, w.Body.String())
	}
	if led := lastOrderLedger(t, f, "o-p3"); led.State != orderStateClosed {
		t.Errorf("the order must end closed, got %+v", led)
	}
}

func TestAccountCreateWithPublicPortsKeptByTheBackendReturnsPreviewURLs(t *testing.T) {
	t.Setenv("PROXY_DOMAIN", "proxy.example")
	t.Setenv("PROXY_PROTOCOL", "https")
	f, _ := newPortsFixture(t, true, false)
	body := []byte(`{"snapshot":"snap-x","publicPorts":[8080]}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-p4"))
	if w.Code != http.StatusCreated {
		t.Fatalf("a supported backend must answer 201, got %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "preview_urls") {
		t.Errorf("the answer must carry preview_urls, got %s", w.Body.String())
	}
}

func TestAccountCreateWithoutPublicPortsIsNotChecked(t *testing.T) {
	f, up := newPortsFixture(t, false, false)
	body := []byte(`{"snapshot":"snap-x"}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-p5"))
	if w.Code != http.StatusCreated {
		t.Fatalf("a create without ports must succeed, got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "preview_urls") {
		t.Errorf("no preview_urls without ports, got %s", w.Body.String())
	}
	if up.deletionCount() != 0 {
		t.Errorf("a create without ports must not be checked, %d deletes", up.deletionCount())
	}
}
