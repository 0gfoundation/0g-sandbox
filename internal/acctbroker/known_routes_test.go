package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestDuringALookupOutageWhatRunsGoesOnAndWhatBeginsWaits(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()

	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report during the outage: %d, want 200", code)
	}
	code, _ := f.userCall(t, http.MethodGet, "/api/sandbox", nil)
	if code != http.StatusOK {
		t.Fatalf("list during the outage: %d, want 200", code)
	}
	if f.hit("GET /api/sandbox") == 0 {
		t.Fatal("the list did not reach the provider")
	}
	if code, _ := f.userCall(t, http.MethodGet, "/api/sandbox/sbx-1", nil); code != http.StatusOK {
		t.Fatalf("get during the outage: %d, want 200", code)
	}
	if f.hit("GET /api/sandbox/sbx-1") == 0 {
		t.Fatal("the get did not reach the provider")
	}
	f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/ssh-access", []byte(`{}`))
	if f.hit("POST /api/sandbox/sbx-1/ssh-access") == 0 {
		t.Fatal("the way into the sandbox did not reach the provider")
	}
	f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/stop", nil)
	if f.hit("POST /api/sandbox/sbx-1/stop") == 0 {
		t.Fatal("the stop did not reach the provider")
	}
	f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/start", nil)
	if starts := f.prov.starts.Load(); starts != 0 {
		t.Fatalf("a start reached the provider %d times during the outage", starts)
	}
	f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/archive", nil)
	if f.hit("POST /api/sandbox/sbx-1/archive") == 0 {
		t.Fatal("the archive did not reach the provider")
	}
	_, _ = f.userCall(t, http.MethodDelete, "/api/sandbox/sbx-1", nil)
	if f.hit("DELETE /api/sandbox/sbx-1") == 0 {
		t.Fatal("the delete did not reach the provider")
	}
}

func TestCreateStartAndCheckinAnswerUnavailableDuringAnOutage(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()

	create := map[string]any{"snapshot": "agentdna-base", "name": "agent-1", "provider_app_id": "prov-1"}
	rawCreate, _ := json.Marshal(create)
	code, _ := f.userCall(t, http.MethodPost, "/api/sandbox", rawCreate)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("create during the outage: %d, want 503", code)
	}
	code, _ = f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/start", nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("start during the outage: %d, want 503", code)
	}
	f.clk.Step(time.Minute)
	raw, _ := json.Marshal(map[string]any{"url": "https://prov-1.example"})
	headers, cerr := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/checkin", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeqAfter()))
	if cerr != nil {
		t.Fatal(cerr)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("check-in during the outage: %d, want 503", rec.Code)
	}
}

func TestAPathThatIsNotInTheTableNeedsACurrentIdentity(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	listing, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.br.ProviderGateway.Forward(context.Background(), listing, http.MethodPatch, "/api/sandbox/sbx-1/reboot", nil, nil); err == nil {
		t.Fatal("a path that is not in the table went by the known identity")
	}
}

func TestWhichCallsToAProviderGoByTheKnownIdentity(t *testing.T) {
	for _, c := range []struct {
		method, path string
		known        bool
	}{
		{http.MethodGet, "/api/sandbox", true},
		{http.MethodGet, "/api/sandbox?labels=a", true},
		{http.MethodGet, "/api/sandbox/sbx-1", true},
		{http.MethodDelete, "/api/sandbox/sbx-1", true},
		{http.MethodPost, "/api/sandbox/sbx-1/stop", true},
		{http.MethodPost, "/api/sandbox/sbx-1/archive", true},
		{http.MethodPost, "/api/sandbox/sbx-1/ssh-access", true},
		{http.MethodPost, "/api/toolbox/sbx-1/toolbox/process/execute", true},
		{http.MethodGet, "/api/toolbox/sbx-1/toolbox/files?path=/", true},
		{http.MethodPost, "/api/sandbox", false},
		{http.MethodPost, "/api/sandbox/sbx-1/start", false},
		{http.MethodPost, "/api/sandbox/sbx-1/start?then=/stop", false},
		{http.MethodPost, "/api/sandbox/sbx-1/resize", false},
		{http.MethodPut, "/api/sandbox/sbx-1/labels", false},
		{http.MethodGet, "/api/info", false},
		{http.MethodGet, "/api/snapshots", false},
	} {
		if got := routeGoesByKnown(c.method, c.path); got != c.known {
			t.Errorf("%s %s goes by the known identity: %v, want %v", c.method, c.path, got, c.known)
		}
	}
}

func TestTheReaperSendsNoCreateAndGoesOnAfterTheOutage(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	o := openOrder("ord-reap", "prov-1", "", "acc-1", "pr-1", f.userAddr)
	o.State = OrderPlacing
	o.CreatedAt = f.br.Now().Add(-time.Minute).Unix()
	o.UpdatedAt = o.CreatedAt
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-reap", "prov-1", []byte(`{"snapshot":"agentdna-base"}`), []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.clk.Step(reaperQuietAfter + time.Minute)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if creates := f.prov.creates.Load(); creates != 0 {
		t.Fatalf("the reaper sent %d creates during the outage", creates)
	}
	f.clk.Step(4 * time.Minute)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if creates := f.prov.creates.Load(); creates != 1 {
		t.Fatalf("the reaper sent %d creates after the outage, want 1", creates)
	}
	_ = json.Marshal
}
