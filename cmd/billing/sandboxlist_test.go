package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/gin-gonic/gin"
)

func TestSandboxListOmitsProtectedAccountLabels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"id":"sb-acct","state":"started","labels":{` +
			`"daytona-owner":"acct:acc-1","0g-billing":"account","0g-principal":"p1","0g-key":"0xk",` +
			`"0g-order":"o-1","0g-rate":"1:2:3","0g-image":"img"}},` +
			`{"id":"sb-other","state":"started","labels":{"daytona-owner":"0xOTHER","0g-order":"o-2"}}]`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	r := gin.New()
	r.GET("/api/sandbox_list", handleSandboxList(daytona.NewClient(srv.URL, "key")))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/sandbox_list?wallet=acct:acc-1", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	var out []daytona.Sandbox
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("want only the account's sandboxes, got %v", out)
	}
	labels := out[0].Labels
	for _, secret := range []string{"0g-principal", "0g-key", "0g-order"} {
		if _, ok := labels[secret]; ok {
			t.Errorf("the public sandbox list must omit %s, got %v", secret, labels)
		}
	}
	if labels["0g-rate"] != "1:2:3" || labels["0g-image"] != "img" {
		t.Errorf("other labels must stay, got %v", labels)
	}
}
