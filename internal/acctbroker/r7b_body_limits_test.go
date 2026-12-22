package acctbroker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func r7bCreatePaddedTo(base map[string]any, total int64) []byte {
	mutated := map[string]any{}
	for k, v := range base {
		mutated[k] = v
	}
	env := map[string]any{"PAD": strings.Repeat("p", 1)}
	mutated["env"] = env
	padLen := total
	for i := 0; i < 8; i++ {
		env["PAD"] = strings.Repeat("p", int(padLen))
		raw, _ := json.Marshal(mutated)
		delta := total - int64(len(raw))
		if delta == 0 {
			return raw
		}
		padLen += delta
		if padLen < 0 {
			padLen = 0
		}
	}
	panic("create padding did not converge")
}

func TestR7bCreateBodyLimitIs256KiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	atLimit := r7bCreatePaddedTo(map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"}, 256*1024)
	if len(atLimit) != 256*1024 {
		t.Fatalf("create body length = %d, want 262144", len(atLimit))
	}
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", atLimit, nil)
	if code != http.StatusOK {
		t.Fatalf("create at 256 KiB: code %d body %s", code, resp)
	}
	over := r7bCreatePaddedTo(map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"}, 256*1024+1)
	if len(over) != 256*1024+1 {
		t.Fatalf("create body length = %d, want 262145", len(over))
	}
	code, resp = f.call(t, http.MethodPost, "/api/sandbox", over, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("create over 256 KiB: code %d, want 413", code)
	}
}

func TestR7bOtherUserBodyLimitIs64KiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to start")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	path := "/api/sandbox/" + orders[0].SandboxID + "/start"
	atLimit := []byte(`{"pad":"` + strings.Repeat("p", 64*1024-len(`{"pad":""}`)) + `"}`)
	if len(atLimit) != 64*1024 {
		t.Fatalf("start body length = %d, want 65536", len(atLimit))
	}
	code, resp := f.call(t, http.MethodPost, path, atLimit, nil)
	if code != http.StatusOK {
		t.Fatalf("start at 64 KiB: code %d body %s", code, resp)
	}
	over := append(atLimit, 'p')
	if len(over) != 64*1024+1 {
		t.Fatalf("start body over length = %d", len(over))
	}
	code, resp = f.call(t, http.MethodPost, path, over, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("start over 64 KiB: code %d, want 413", code)
	}
}

func TestR7bProviderAnswerLimitIs1MiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerExtra = (1 << 20) - 600
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create with a provider answer at 1 MiB: code %d", code)
	}
	f2 := newUserFixture(t)
	f2.addListings()
	f2.br.ProviderGateway = NewGateway(f2.br.Key, f2.br.AppID, false)
	f2.prov1.answerExtra = 1 << 20
	code2, resp2 := f2.call(t, http.MethodPost, "/api/sandbox", createBody(f2, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code2 != http.StatusServiceUnavailable {
		t.Fatalf("create with a provider answer over 1 MiB: code %d body %s, want 503 create_failed (no answer)", code2, resp2)
	}
	orders, _ := f2.store.ListOrdersByAccount(t.Context(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing {
		t.Fatalf("orders after an oversized provider answer = %+v, want placing for the reaper", orders)
	}
}

func (f *httpUsageFixture) postRaw(raw []byte) int {
	f.t.Helper()
	f.nonceSeq++
	headers, err := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestR7bUsageReportLimitIs4MiB(t *testing.T) {
	f := newHTTPUsageFixture(t)
	mkReport := func(size int64) []byte {
		report := map[string]any{"window_start": alignedNow() - 60, "window_end": alignedNow(),
			"items": []map[string]any{{"sandbox_id": "sbx-lim", "order_id": "pad", "account_id": "acc-sbx-1"}}}
		padLen := size
		for i := 0; i < 8; i++ {
			report["items"].([]map[string]any)[0]["order_id"] = "pad" + strings.Repeat("p", int(padLen))
			raw, _ := json.Marshal(report)
			delta := size - int64(len(raw))
			if delta == 0 {
				return raw
			}
			padLen += delta
			if padLen < 0 {
				padLen = 0
			}
		}
		panic("usage report padding did not converge")
	}
	if code := f.postRaw(mkReport(4 << 20)); code != http.StatusOK {
		t.Fatalf("report at 4 MiB: code %d, want 200", code)
	}
	if code := f.postRaw(mkReport(4<<20 + 1)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("report over 4 MiB: code %d, want 413", code)
	}
}
