package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

func (f *e4Fixture) admit(t *testing.T, app string, owner common.Address) (int, map[string]any) {
	t.Helper()
	rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/"+app+"/admit", []byte(`{"owner":`+quoteJSON(owner.Hex())+`}`))
	return rec.Code, decodeBody(t, rec)
}

func (f *e4Fixture) providers(t *testing.T) (map[string]any, map[string]map[string]any) {
	t.Helper()
	rec := f.adminReq(t, f.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	all, byApp := decodeBody(t, rec), map[string]map[string]any{}
	for _, p := range all["providers"].([]any) {
		entry := p.(map[string]any)
		byApp[entry["app_id"].(string)] = entry
	}
	return all, byApp
}

func newAdminWorld(t *testing.T) *e4Fixture {
	f := newE4Fixture(t)
	f.br.InfoClient = &e3Info{infos: map[string]*ProviderInfo{}, hang: map[string]chan struct{}{}}
	return f
}

func TestAnAdmissionOfTheNewOwnerHolds(t *testing.T) {
	f := newAdminWorld(t)
	f.br.ownerCacheTTL = 10 * time.Minute
	f.e4wired(t, "prov-1", true)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	f.br.checkNow(context.Background(), "prov-1", "")
	old := f.owners.owners["prov-1"]
	next := common.HexToAddress("0x" + strings.Repeat("99", 20))
	f.owners.owners["prov-1"] = next

	if code, body := f.admit(t, "prov-1", old); code != http.StatusConflict || body["error"] != "owner_changed" || body["owner"] != strings.ToLower(next.Hex()) {
		t.Fatalf("an admission for the owner of yesterday: %d %v", code, body)
	}
	waitFor(t, func() bool {
		l, err := f.store.GetListing(context.Background(), "prov-1")
		return err == nil && l.Admission == AdmissionPending && l.Owner == strings.ToLower(next.Hex())
	})
	if code, body := f.admit(t, "prov-1", next); code != http.StatusOK || body["state"] != "listed" || body["owner"] != strings.ToLower(next.Hex()) {
		t.Fatalf("%d %v", code, body)
	}
	f.br.checkNow(context.Background(), "prov-1", "")
	if l, _ := f.store.GetListing(context.Background(), "prov-1"); l.State != ListingListed {
		t.Fatalf("the check after the admission left it %s, note %q", l.State, l.ShownNote())
	}
}

func TestAnAdminSeesWhatHeDecidesAbout(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "waits", false, func(l *Listing) {
		l.Rate = appauth.Rate{CPUKSecMicros: 9000, MemGBKSecMicros: 1250, DiskGBKMinMicros: 60}
	})
	f.e4wired(t, "stopped", true)
	f.e4wired(t, "other-code", false, func(l *Listing) {
		l.CodeApproved, l.Code, l.CodeNote, l.RunningCode = false, "", "it matches no release", e3WrongRunning()
	})
	if rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/stopped/stop", []byte(`{"reason":"太慢了"}`)); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "waits", []SnapshotSize{{Name: "small", ImageHash: "sha256:" + strings.Repeat("a", 64), CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	all, byApp := f.providers(t)
	if len(all["admins"].([]any)) != 2 {
		t.Fatalf("admins %v", all["admins"])
	}
	if snaps := byApp["waits"]["snapshots"].([]any); len(snaps) != 1 || snaps[0].(map[string]any)["hourly_micros"] != float64(82860) {
		t.Fatalf("the admin has to see the price before anybody can order at it: %v", snaps)
	}
	if s := byApp["stopped"]; s["note"] != "太慢了" || s["state"] != "stopped" || len(s["decisions"].([]any)) != 2 {
		t.Fatalf("%v", s)
	}
	bad := byApp["other-code"]
	running := bad["running_code"].([]any)
	if bad["code_note"] != "it matches no release" || len(running) != 1 || running[0].(map[string]any)["release"] != "" || running[0].(map[string]any)["compose_hash"] == "" {
		t.Fatalf("the admin has to see what runs there: %v", bad)
	}
	if code, body := f.admit(t, "other-code", f.owners.owners["other-code"]); code != http.StatusConflict || body["error"] != "code_not_approved" || body["note"] != "it matches no release" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestAnAdminStopsAndLetsInAgain(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "prov-1", true)
	owner := f.owners.owners["prov-1"]
	stop := func(reason string) int {
		body, _ := json.Marshal(map[string]string{"reason": reason})
		return f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-1/stop", body).Code
	}
	for reason, want := range map[string]int{
		"": 400, "   ": 400, "a\u0000b": 400, "a\u0085b": 400, strings.Repeat("啊", 201): 400, strings.Repeat("啊", 200): 200,
	} {
		if got := stop(reason); got != want {
			t.Errorf("a reason of %d bytes: %d, want %d", len(reason), got, want)
		}
	}
	if l, _ := f.store.GetListing(context.Background(), "prov-1"); l.State != ListingStopped {
		t.Fatal(l.State)
	}
	f.owners.errs["prov-1"] = errors.New("the chain does not answer")
	if code, body := f.admit(t, "prov-1", owner); code != http.StatusServiceUnavailable || body["error"] != "registry_unavailable" {
		t.Fatalf("%d %v", code, body)
	}
	f.owners.errs["prov-1"] = fmt.Errorf("gone: %w", ErrAppNotVerified)
	if code, _ := f.admit(t, "prov-1", owner); code != http.StatusNotFound {
		t.Fatal(code)
	}
	delete(f.owners.errs, "prov-1")
	if code, body := f.admit(t, "prov-1", owner); code != http.StatusOK || body["state"] != "listed" || body["note"] != "" {
		t.Fatalf("%d %v", code, body)
	}
	if code, _ := f.admit(t, "nobody", owner); code != http.StatusNotFound {
		t.Fatal(code)
	}
}

func TestAnAdminRouteTakesOneKindOfSignature(t *testing.T) {
	f := newAdminWorld(t)
	req := f.signedAdminReq(t, f.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	req.Header.Set(appauth.AppIDHeader, "prov-1")
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestABrokerWithoutAChainSaysSo(t *testing.T) {
	f := newAdminWorld(t)
	f.br.OwnerReader = nil
	f.e4wired(t, "prov-1", false)
	if rec := f.adminReq(t, f.ownerKey, http.MethodGet, "/v1/admin/providers", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
	if code, _ := f.admit(t, "prov-1", f.owners.owners["prov-1"]); code != http.StatusServiceUnavailable {
		t.Fatal(code)
	}
	if all, _ := f.providers(t); len(all["admins"].([]any)) != 1 {
		t.Fatalf("%v", all["admins"])
	}
}

func TestAnAdmissionDoesNotEndAPause(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "prov-1", false)
	for range suspendAfterFails {
		f.br.checkNow(context.Background(), "prov-1", "")
	}
	if code, body := f.admit(t, "prov-1", f.owners.owners["prov-1"]); code != http.StatusOK || body["state"] != "suspended" || body["note"] != noteUnreachable {
		t.Fatalf("%d %v", code, body)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	f.br.checkNow(context.Background(), "prov-1", "")
	if l, _ = f.store.GetListing(context.Background(), "prov-1"); l.State != ListingListed {
		t.Fatalf("%s, %q", l.State, l.ShownNote())
	}
}
