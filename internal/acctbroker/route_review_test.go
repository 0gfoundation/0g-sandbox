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
