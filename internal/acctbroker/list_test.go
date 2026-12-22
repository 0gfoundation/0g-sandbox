package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestTheListIsWhatTheProvidersSeeNow(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	setLimit(t, &listCallLimit, 100*time.Millisecond)
	rate := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	for _, o := range []Order{
		{ID: "o-1", ProviderAppID: "prov-1", SandboxID: "sbx-1", AccountID: "acc-1", State: OrderOpen, CreatedAt: 1},
		{ID: "o-2", ProviderAppID: "prov-1", SandboxID: "sbx-2", AccountID: "acc-1", State: OrderOpen, CreatedAt: 2},
		{ID: "o-3", ProviderAppID: "prov-1", SandboxID: "sbx-3", AccountID: "acc-1", State: OrderClosed, CreatedAt: 3},
		{ID: "o-4", ProviderAppID: "prov-2", SandboxID: "sbx-4", AccountID: "acc-1", State: OrderOpen, CreatedAt: 4},
		{ID: "o-5", ProviderAppID: "prov-1", SandboxID: "sbx-5", AccountID: "acc-2", State: OrderOpen, CreatedAt: 5},
	} {
		o.PrincipalID, o.KeyID, o.CPU, o.MemGB, o.DiskGB, o.Rate = "pr-1", f.addr, 2, 4, 10, rate
		if err := f.store.CreateOrder(context.Background(), &o); err != nil {
			t.Fatal(err)
		}
	}
	var asked atomic.Int64
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		asked.Add(1)
		if method != http.MethodGet || path != "/api/sandbox" || !strings.Contains(string(payload), `"account_id":"acc-1"`) {
			t.Errorf("asked %s for %s %s with %s", l.AppID, method, path, payload)
		}
		if l.AppID == "prov-2" {
			<-ctx.Done()
			return 0, nil, ErrRequestUnanswered
		}
		return http.StatusOK, []byte(`[{"id":"sbx-1","name":"mine","state":"stopped","cpu":99,"memory":99,"disk":99,"env":{"A":"secret"}},` +
			`{"id":"sbx-3","state":"started"},{"id":"sbx-5","state":"started"},{"id":"sbx-9","state":"started"}]`), nil
	})
	code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	var got []map[string]any
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
		t.Fatalf("list = %d %s, want a JSON array as on the wallet route", code, body)
	}
	want := []string{"sbx-1 stopped prov-1", "sbx-2 unknown prov-1", "sbx-4 unknown prov-2"}
	if len(got) != len(want) {
		t.Fatalf("list = %s, want %v", body, want)
	}
	for i, sb := range got {
		if line := sb["id"].(string) + " " + sb["state"].(string) + " " + sb["provider_app_id"].(string); line != want[i] {
			t.Errorf("item %d = %s, want %s", i, line, want[i])
		}
		if sb["cpu"] != 2.0 || sb["memory"] != 4.0 || sb["disk"] != 10.0 || sb["hourly_micros"] != float64(appauth.HourlyCost(2, 4, 10, &rate)) || sb["env"] != nil {
			t.Errorf("item %d = %v: size and price come from the order, env from nowhere", i, sb)
		}
	}
	if got[0]["name"] != "mine" {
		t.Errorf("the provider's name for the sandbox is missing: %v", got[0])
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("%d calls to providers, want one for each of the two", n)
	}
}

func TestAnAccountWithoutSandboxesGetsAnEmptyList(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = forwardFunc(func(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error) {
		t.Error("nothing to ask a provider about")
		return 0, nil, ErrRequestUnsent
	})
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("list = %d %s, want []", code, body)
	}
}
