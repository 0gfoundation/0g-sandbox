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
)

func (f *userFixture) createSandboxAt(t *testing.T, provider string) (int, []byte) {
	t.Helper()
	return f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = provider
	}), nil)
}

func e5SeedProvider(t *testing.T, f *userFixture, app, url string, state ListingState) {
	t.Helper()
	l := &Listing{AppID: app, URL: url, Owner: strings.ToLower(f.ownerAddr.Hex()),
		BrokerAppID: "broker-1", Rate: b9Rate100(), FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1, Region: "eu-west",
		RunningCode: e2RunningGood(), Code: "provider 0.6.0", CodeApproved: true, CodeReadAt: 1}
	l.State = state
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if state == ListingListed {
		if _, err := f.store.AdmitListing(context.Background(), app, "0xadmin", strings.ToLower(f.ownerAddr.Hex()), 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.AdmitListing(context.Background(), app, "0xadmin", strings.ToLower(f.ownerAddr.Hex()), 1); err != nil {
		t.Fatal(err)
	}
	switch state {
	case ListingStopped:
		if _, err := f.store.StopListing(context.Background(), app, "0xadmin", "operator asked", 2); err != nil {
			t.Fatal(err)
		}
	case ListingSuspended:
		if _, err := f.store.WriteCheck(context.Background(), app, 1, CheckWrite{
			URL: url, Owner: l.Owner, Rate: b9Rate100(), BrokerAppID: "broker-1",
			State: ListingSuspended, Suspended: true, Note: noteUnreachable, CheckedAt: 3,
			Code: "provider 0.6.0", CodeApproved: true, RunningCode: e2RunningGood(), CodeReadAt: 3,
		}); err != nil {
			t.Fatal(err)
		}
	case ListingPending:
		if _, err := f.store.WriteCheck(context.Background(), app, 1, CheckWrite{
			URL: url, Owner: l.Owner, Rate: b9Rate100(), BrokerAppID: "broker-1",
			State: ListingPending, Admission: AdmissionPending, CheckedAt: 3,
			Code: "provider 0.6.0", CodeApproved: true, RunningCode: e2RunningGood(), CodeReadAt: 3,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func e5MoveProvider(t *testing.T, f *userFixture, app string, state ListingState, approved bool) {
	t.Helper()
	if approved {
		if state == ListingListed {
			return
		}
		e5SeedProvider(t, f, app, f.srv1.URL, state)
		return
	}
	note := noteCodeNotApproved
	if state != ListingSuspended {
		note = ""
	}
	current, err := f.store.GetListing(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.WriteCheck(context.Background(), app, current.Version, CheckWrite{
		URL: f.srv1.URL, Owner: strings.ToLower(f.ownerAddr.Hex()), Rate: b9Rate100(),
		BrokerAppID: "broker-1", State: state, Suspended: state == ListingSuspended,
		Note: note, CheckedAt: 4, Code: "", CodeNote: "a start of code that is not approved",
		CodeApproved: false, RunningCode: e3WrongRunning(), CodeReadAt: 4,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNoSandboxStartsOnCodeThatIsNotApproved(t *testing.T) {
	cases := []struct {
		state    ListingState
		approved bool
		refused  bool
	}{
		{ListingListed, true, false},
		{ListingPending, true, false},
		{ListingPending, false, true},
		{ListingSuspended, true, false},
		{ListingSuspended, false, true},
		{ListingStopped, true, false},
		{ListingStopped, false, true},
	}
	for _, c := range cases {
		name := string(c.state)
		if c.approved {
			name += "-approved"
		} else {
			name += "-unapproved"
		}
		t.Run(name, func(t *testing.T) {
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
			e5MoveProvider(t, f, "prov-1", c.state, c.approved)
			before := gw.callCount()
			startCode, startBody := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
			if c.refused {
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
				t.Fatalf("start in %s approved=%v: %d %s", c.state, c.approved, startCode, startBody)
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
	if _, shown := byApp["p-pend"]; shown {
		t.Fatal("a pending provider is on the price list")
	}
	if _, shown := byApp["p-stop"]; shown {
		t.Fatal("a stopped provider is on the price list")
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
	susp := byApp["p-susp"]
	if susp == nil {
		t.Fatal("a suspended provider is missing from the price list")
	}
	if sSnaps, _ := susp["snapshots"].([]any); len(sSnaps) != 0 {
		t.Fatalf("a suspended provider shows snapshots: %v", susp["snapshots"])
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
