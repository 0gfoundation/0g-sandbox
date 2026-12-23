package acctbroker

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTheAccountsOwnPageIsJSON(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	req := httptest.NewRequest(http.MethodGet, "/v1/account", nil)
	for name, value := range f.signUserReq(t, http.MethodGet, "/v1/account", []byte{}, f.key) {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Type"); rec.Code != http.StatusOK || got != "application/json" {
		t.Fatalf("%d %q", rec.Code, got)
	}
}

func TestTheSmallestRemainderIsWhatIsLeft(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	left := func(micros int64) *int64 { return &micros }
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "account", ID: "acc-1", LeftMicros: left(900)},
		{Kind: "key", ID: "key-1", LeftMicros: left(300)},
		{Kind: "principal", ID: "pr-1", LeftMicros: left(500)},
	}}
	if code, page := ar4Get(t, f); code != http.StatusOK || page["left_micros"] != float64(300) {
		t.Fatalf("%d left %v, want 300", code, page["left_micros"])
	}
}
