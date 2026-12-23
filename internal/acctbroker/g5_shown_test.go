package acctbroker

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestG5DesiredStateIsPassedOnEverywhere(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		if method == http.MethodGet && path == "/api/sandbox" {
			return http.StatusOK, []byte(`[{"id":"sbx-g5","state":"stopped","desiredState":"running","cpu":2,"memory":4,"disk":10}]`), nil
		}
		return http.StatusOK, []byte(`{"id":"sbx-g5","state":"stopped","desiredState":"running","cpu":2,"memory":4,"disk":10}`), nil
	})
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-g5", ProviderAppID: "prov-1", SandboxID: "sbx-g5", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, State: OrderOpen, CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox/sbx-g5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"desiredState":"running"`) {
		t.Fatalf("a get without desiredState hides a starting sandbox: %s", body)
	}
	code2, body2 := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code2 != http.StatusOK {
		t.Fatalf("list: %d %s", code2, body2)
	}
	if !strings.Contains(string(body2), `"desiredState":"running"`) {
		t.Fatalf("a list without desiredState hides a starting sandbox: %s", body2)
	}
}

func TestG5OrderedByNamesTheAppInTheAccountToo(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	var asked bool
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		asked = true
		return http.StatusOK, []byte(`[{"id":"` + sbx + `","state":"stopped","desiredState":"running"}]`), nil
	})
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account: %d %s", code, body)
	}
	if !asked {
		t.Fatal("the account view did not ask a provider")
	}
	if !strings.Contains(string(body), `"ordered_by":"attestor"`) || !strings.Contains(string(body), `"ordered_at":`) {
		t.Fatalf("the account view hides who ordered, or when: %s", body)
	}
}

func TestG5GranteeCreateAndStartWriteTheirLogLines(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	core, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	sbx := g4GranteeCreate(t, f, appKey)
	startPath := "/api/sandbox/" + sbx + "/start"
	hdrStart := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, startPath, nil, hdrStart)
	if code != http.StatusOK {
		t.Fatalf("grantee start: %d %s", code, body)
	}
	restore()
	found := map[string]bool{}
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		app, _ := fields["app"].(string)
		action, _ := fields["action"].(string)
		order, _ := fields["order"].(string)
		key, _ := fields["key"].(string)
		if app == "attestor" && order != "" && key == f.addr {
			found[action] = true
		}
		for _, v := range entry.ContextMap() {
			if s, ok := v.(string); ok && strings.HasPrefix(s, "0x") && len(s) == 130 {
				t.Fatalf("a signature reached a log")
			}
		}
	}
	if !found["create"] || !found["start"] {
		t.Fatalf("the grantee's create and start did not each write their line: %v", found)
	}
}
