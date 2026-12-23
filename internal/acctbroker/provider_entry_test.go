package acctbroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func registryAnswering(t *testing.T, answer func() (any, string)) *ChainOwnerReader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		json.NewDecoder(r.Body).Decode(&call)
		out := map[string]any{"jsonrpc": "2.0", "id": call.ID}
		result, failure := answer()
		if failure != "" {
			out["error"] = map[string]any{"code": -32000, "message": failure}
		} else {
			out["result"] = result
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	reader, err := NewChainOwnerReader(context.Background(), srv.URL, "0x2Ce80374318B1d7Fb3345724457a182E0ad165c9")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	return reader
}

func TestWhatTheRegistrySaysAboutAnApp(t *testing.T) {
	parsed, err := chain.TappRegistryMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	owner := common.HexToAddress("0x" + strings.Repeat("22", 20))
	entry := func(owner common.Address) string {
		raw, err := parsed.Methods["getAppInfo"].Outputs.Pack(chain.TappRegistryAppInfo{Owner: owner, RegisteredAt: common.Big1})
		if err != nil {
			t.Fatal(err)
		}
		return hexutil.Encode(raw)
	}
	for _, tc := range []struct {
		name, result, failure string
		want                  common.Address
		refused               bool
	}{
		{name: "a registered app", result: entry(owner), want: owner},
		{name: "an app nobody registered: the registry answers with an empty entry", result: entry(common.Address{}), refused: true},
		{name: "a registry that reverts", failure: "execution reverted", refused: true},
		{name: "a node that lags behind", failure: "header not found"},
		{name: "a node that is busy", failure: "too many requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := registryAnswering(t, func() (any, string) { return tc.result, tc.failure }).AppOwner(context.Background(), "app-1")
			if got != tc.want || isRefusal(err) != tc.refused || (err == nil) != (tc.want != common.Address{}) {
				t.Fatalf("%s, %v", got, err)
			}
		})
	}
}

func TestWhatAProviderSaysAboutItselfIsReadStrictly(t *testing.T) {
	good := "0x" + strings.Repeat("Ab", 20)
	for _, tc := range []struct{ payout, region, wantPayout, wantRegion string }{
		{good, "eu-west", strings.ToLower(good), "eu-west"},
		{"", "", "", ""},
		{strings.Repeat("ab", 20), "Mars", "", ""},
		{"0x" + strings.Repeat("0", 40), "us-east", "", "us-east"},
		{good + "00", "eu-west ", "", ""},
		{"<b>0x</b>", "", "", ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"sealed_only": true, "account": map[string]any{
				"broker_app_id": "broker-1", "payout": tc.payout, "region": tc.region}})
		}))
		info, err := (&HTTPInfoClient{Timeout: time.Second}).FetchInfo(context.Background(), srv.URL, nil)
		srv.Close()
		if err != nil || info.Payout != tc.wantPayout || info.Region != tc.wantRegion {
			t.Errorf("payout %q region %q: %+v, %v", tc.payout, tc.region, info, err)
		}
	}
}

func TestEveryProviderThatHasCheckedInMaySayThatItIsAlive(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "listed", AdmissionAdmitted)
	w.provider(t, "stopped", AdmissionStopped)
	w.stranger(t, "waiting", w.now.Load())
	w.app(t, "unknown", common.HexToAddress("0x"+strings.Repeat("44", 20)))
	window := w.now.Load()/60*60 - 120
	empty := fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[]}`, window, window+60)
	full := fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[{"sandbox_id":"sbx-1","order_id":"ord-1","account_id":"acc-1","cpu":1,"mem_gb":1,"disk_gb":3,"run_secs":60,"present":true,"closed":false}]}`, window, window+60)
	for _, tc := range []struct {
		app        string
		empty, all int
	}{
		{"listed", 200, 200}, {"stopped", 200, 401}, {"waiting", 200, 401}, {"unknown", 401, 401},
	} {
		if status, body := w.report(t, tc.app, empty); status != tc.empty || status == 200 && body != `{"sandboxes":{}}` {
			t.Errorf("%s, no items: %d %s", tc.app, status, body)
		}
		if status, _ := w.report(t, tc.app, full); status != tc.all {
			t.Errorf("%s, with an item: %d, want %d", tc.app, status, tc.all)
		}
	}
	if l := w.row(t, "waiting"); l.LastReportAt != w.now.Load() {
		t.Fatalf("the time of the last report is %d", l.LastReportAt)
	}
}

func (w *checkWorld) report(t *testing.T, app, body string) (int, string) {
	t.Helper()
	w.nonN++
	headers, err := appauth.SignWithNonce(w.keys[app], app, "broker-1", http.MethodPost, "/v1/usage", []byte(body), nil, time.Now(), fmt.Sprintf("%032x", w.nonN))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	w.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestTheStepToAdmissionHappensWhollyOrNotAtAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broker.db")
	open := func() *SQLiteStore {
		s, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	for _, m := range entryListingColumns {
		if name, ok := strings.CutPrefix(m, "ALTER TABLE listings ADD COLUMN "); ok {
			dropColumn(t, s.db, "listings", strings.Fields(name)[0])
		}
	}
	dropColumn(t, s.db, "provider_snapshots", "image_hash")
	if _, err := s.db.Exec(`INSERT INTO listings (app_id,url,registry,chain_id,owner,nonce,expires_at,state,created_at,updated_at)
		VALUES ('old','https://old.example','0x',1,'0x1','n',1,'listed',1,1)`); err != nil {
		t.Fatal(err)
	}
	// Something that is in the way of the last step: the start fails there.
	if _, err := s.db.Exec(`CREATE TRIGGER cut BEFORE UPDATE ON listings BEGIN SELECT RAISE(ABORT, 'power cut'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err == nil {
		t.Fatal("the cut did not happen")
	}
	if _, err := s.db.Exec(`DROP TRIGGER cut`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	for range 2 {
		if err := s.Migrate(); err != nil {
			t.Fatal(err)
		}
	}
	l, err := s.GetListing(context.Background(), "old")
	if err != nil || l.State != ListingPending || !l.neverAdmitted() {
		t.Fatalf("a listing from before the admission: %+v, %v", l, err)
	}
}

func dropColumn(t *testing.T, db *sql.DB, table, column string) {
	t.Helper()
	if _, err := db.Exec(`DROP INDEX IF EXISTS listings_never_admitted`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE ` + table + ` DROP COLUMN ` + column); err != nil {
		t.Fatal(err)
	}
}
