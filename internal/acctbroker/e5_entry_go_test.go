package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

func (f *userFixture) createSandboxAt(t *testing.T, provider string) (int, []byte) {
	t.Helper()
	return f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = provider
	}), nil)
}

func e5SeedProvider(t *testing.T, f *userFixture, app, url string, state ListingState) {
	t.Helper()
	owner := strings.ToLower(f.ownerAddr.Hex())
	l := &Listing{AppID: app,
		URL:           url,
		Owner:         owner,
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		Rate:          b9Rate100(),
		FirstListedAt: 1,
		CreatedAt:     1,
		UpdatedAt:     1,
		Region:        "eu-west",
		RunningCode:   e2RunningGood(),
		Code:          "provider 0.6.0",
		CodeApproved:  true,
		CodeReadAt:    1}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if seen, err := f.store.GetListing(context.Background(), app); err != nil || seen.Admission != AdmissionAdmitted {
		letIn(t, f.store, app, owner, 1)
	}
	switch state {
	case ListingStopped:
		e5MoveProvider(t, f, app, AdmissionStopped, false, true)
	case ListingSuspended:
		e5MoveProvider(t, f, app, AdmissionAdmitted, true, true)
	case ListingPending:
		e5MoveProvider(t, f, app, AdmissionPending, false, true)
	}
	if got, err := f.store.GetListing(context.Background(), app); err != nil || got.State != state {
		t.Fatalf("it is %+v, %v", got, err)
	}
}

// e5MoveProvider brings a provider into a state the way the broker does it.
func e5MoveProvider(t *testing.T, f *userFixture, app string, admission ListingAdmission, suspended, approved bool) {
	t.Helper()
	ctx := context.Background()
	if admission == AdmissionStopped {
		if ok, err := f.store.StopListing(ctx, app, "0xadmin", "operator asked", 2); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	l, err := f.store.GetListing(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	w := storedAs(*l)
	w.Admission, w.Suspended, w.CheckedAt = admission, suspended, 3
	if suspended {
		w.Note = noteUnreachable
	}
	w.takeCode(&codeReading{running: e2RunningGood(), at: 3, name: "provider 0.6.0", approved: true})
	if !approved {
		w.Note = noteCodeNotApproved
		w.takeCode(&codeReading{running: e3WrongRunning(), at: 3, why: "a start of code that is not approved"})
	}
	w.State = StateOf(w.Admission, w.Suspended)
	if ok, err := f.store.WriteCheck(ctx, app, l.Version, w); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestNoSandboxStartsOnCodeThatIsNotApproved(t *testing.T) {
	cases := []struct {
		admission           ListingAdmission
		suspended, approved bool
	}{
		{AdmissionAdmitted, false, true},
		{AdmissionAdmitted, true, true},
		{AdmissionAdmitted, true, false},
		{AdmissionPending, false, true},
		{AdmissionPending, true, false},
		{AdmissionStopped, false, true},
		{AdmissionStopped, true, false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s, suspended %v, approved %v", c.admission, c.suspended, c.approved), func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := &b9Gateway{}
			f.br.ProviderGateway = gw
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, ListingListed)
			code, body := f.createSandboxAt(t, "prov-1")
			if code != http.StatusOK {
				t.Fatalf("create: %d %s", code, body)
			}
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
			if len(orders) != 1 {
				t.Fatalf("%d open orders", len(orders))
			}
			sbx := orders[0].SandboxID
			e5MoveProvider(t, f, "prov-1", c.admission, c.suspended, c.approved)
			before := gw.callCount()
			startCode, startBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			if !c.approved {
				if startCode != http.StatusForbidden {
					t.Fatalf("start: %d %s, want 403", startCode, startBody)
				}
				var parsed map[string]any
				json.Unmarshal(startBody, &parsed)
				if parsed["error"] != "provider_code_not_approved" {
					t.Fatalf("start error %v", parsed)
				}
				if gw.callCount() != before {
					t.Fatal("something was sent to the provider")
				}
				return
			}
			if startCode != http.StatusOK {
				t.Fatalf("start: %d %s", startCode, startBody)
			}
		})
	}
}

func TestPriceListForEachState(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	e5SeedProvider(t, f, "p-listed", f.srv1.URL, ListingListed)
	e5SeedProvider(t, f, "p-susp", f.srv2.URL, ListingSuspended)
	e5SeedProvider(t, f, "p-pend", f.srv1.URL, ListingPending)
	e5SeedProvider(t, f, "p-stop", f.srv2.URL, ListingStopped)
	for app, admission := range map[string]ListingAdmission{"p-new": AdmissionPending, "p-refused": AdmissionStopped} {
		if err := f.store.UpsertListing(context.Background(), &Listing{AppID: app,
			URL:           f.srv1.URL,
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         StateOf(admission, false),
			Admission:     admission,
			BrokerAppID:   "broker-1",
			FirstListedAt: 1,
			CreatedAt:     1,
			UpdatedAt:     1}); err != nil {
			t.Fatal(err)
		}
	}
	signer := common.HexToAddress("0x" + strings.Repeat("a7", 20))
	f.br.resolverMu.Lock()
	f.br.resolverCache["p-stop"] = resolvedApp{signer: signer, expiresAt: time.Unix(1, 0)}
	f.br.resolverMu.Unlock()
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-stop", []SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-listed",
		[]SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10, ImageHash: "sha256:" + strings.Repeat("c", 64)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-susp", []SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []map[string]any `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	byApp := map[string]map[string]any{}
	for _, l := range parsed.Listings {
		byApp[l["app_id"].(string)] = l
	}
	for _, app := range []string{"p-new", "p-refused"} {
		if _, shown := byApp[app]; shown {
			t.Fatalf("%s was never let in and is on the price list", app)
		}
	}
	for app, state := range map[string]string{"p-pend": "pending", "p-stop": "stopped", "p-susp": "suspended"} {
		entry := byApp[app]
		if entry == nil || entry["state"] != state {
			t.Fatalf("%s was let in once and stands in the list as %v", app, entry)
		}
		if snaps, _ := entry["snapshots"].([]any); len(snaps) != 0 {
			t.Fatalf("%s shows snapshots: %v", app, snaps)
		}
	}
	if raw := string(resp); strings.Contains(raw, "operator asked") {
		t.Fatalf("the list tells everybody why an admin stopped a provider: %s", raw)
	}
	listed := byApp["p-listed"]
	if listed == nil {
		t.Fatal("a listed provider is missing from the price list")
	}
	if listed["owner"] != strings.ToLower(f.ownerAddr.Hex()) || listed["region"] != "eu-west" || listed["code"] != "provider 0.6.0" {
		t.Fatalf("listed entry %v", listed)
	}
	snaps, _ := listed["snapshots"].([]any)
	if len(snaps) != 1 {
		t.Fatalf("listed snapshots %v", listed["snapshots"])
	}
	sn, _ := snaps[0].(map[string]any)
	if sn["image_hash"] != "sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("snapshot %v", sn)
	}
	if got := byApp["p-stop"]["signer"]; got != strings.ToLower(signer.Hex()) {
		t.Fatalf("the signer of a provider is %v", got)
	}
	if got := byApp["p-listed"]["signer"]; got != "" {
		t.Fatalf("a provider nobody has looked up yet has the signer %v", got)
	}
}

func TestStopAndDeleteGoOnInEachState(t *testing.T) {
	for _, state := range []ListingState{ListingPending, ListingSuspended, ListingStopped} {
		t.Run(string(state), func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := &b9Gateway{}
			f.br.ProviderGateway = gw
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, ListingListed)
			code, body := f.createSandboxAt(t, "prov-1")
			if code != http.StatusOK {
				t.Fatalf("create before the state change: %d %s", code, body)
			}
			e5SeedProvider(t, f, "prov-1", f.srv1.URL, state)
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
			if len(orders) != 1 {
				t.Fatalf("%d open orders", len(orders))
			}
			sbx := orders[0].SandboxID
			stopCode, stopBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
			if stopCode != http.StatusOK {
				t.Fatalf("stop with the provider %s: %d %s", state, stopCode, stopBody)
			}
			startCode, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			if startCode != http.StatusOK {
				t.Fatalf("start again with the provider %s: %d", state, startCode)
			}
			delCode, delBody := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
			if delCode != http.StatusOK && delCode != http.StatusAccepted {
				t.Fatalf("delete with the provider %s: %d %s", state, delCode, delBody)
			}
		})
	}
}

func TestReportRefusalCountsOnlyWithOpenOrders(t *testing.T) {
	for _, state := range []ListingState{ListingStopped, ListingPending} {
		t.Run(string(state), func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-x", false)
			e3Insert(t, f, "prov-x")
			if state == ListingStopped {
				if _, err := f.store.StopListing(context.Background(), "prov-x", "0xadmin", "operator asked", 2); err != nil {
					t.Fatal(err)
				}
			}
			rec := &e3Alerter{}
			f.br.SetAlerter(rec)
			for i := 0; i < 3; i++ {
				raw := []byte(`not json`)
				hdrs, err := appauth.SignWithNonce(f.keys["prov-x"], "prov-x", "broker-1",
					http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("%032x", i+1))
				if err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
				for k, v := range hdrs {
					req.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				f.br.reportRefusalLogged = nil
				f.br.Handler().ServeHTTP(w, req)
				if w.Code == http.StatusOK {
					t.Fatal("a bad report was accepted")
				}
			}
			if len(rec.kindsSoFar()) != 0 {
				t.Fatalf("refusals of a %s provider without open orders alerted: %v", state, rec.kindsSoFar())
			}
			f.openOrderOn("prov-x")
			for i := 0; i < 3; i++ {
				raw := []byte(`not json`)
				hdrs, err := appauth.SignWithNonce(f.keys["prov-x"], "prov-x", "broker-1",
					http.MethodPost, "/v1/usage", raw, nil, time.Now(), fmt.Sprintf("%032x", i+10))
				if err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
				for k, v := range hdrs {
					req.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				f.br.reportRefusalLogged = nil
				f.br.Handler().ServeHTTP(w, req)
			}
			found := false
			for _, k := range rec.kindsSoFar() {
				if k == string(alert.KindProviderReportsRefused) {
					found = true
				}
			}
			if !found {
				t.Fatalf("refusals of a %s provider with open orders never alerted: %v", state, rec.kindsSoFar())
			}
		})
	}
}

func TestNoFileNamesTheSignedListing(t *testing.T) {
	banned := []string{"X-Owner-" + "Signature", "0g-sandbox-" + "listing-v1", "0g-sandbox-" + "delisting-v1"}
	hits := []string{}
	filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".md") && !strings.HasSuffix(path, ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				hits = append(hits, fmt.Sprintf("%s names %s", path, b))
			}
		}
		return nil
	})
	if len(hits) > 0 {
		t.Fatalf("the signed listing is still named: %v", hits)
	}
}
