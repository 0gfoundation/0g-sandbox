package main

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"go.uber.org/zap"
)

// The stand-in for tapp verifies nobody, so all this broker has is what the one
// before it left in the table.
func TestWhatRunsGoesByTheLastIdentityAfterAStart(t *testing.T) {
	_, sock := startFakeTapp(t)
	path := filepath.Join(t.TempDir(), "db.sqlite")
	env := prodEnv(sock, path, accountFakeFile(t))
	env["APPROVED_CODE_FILE"] = approvedCodeFile(t)
	getenv := withEnv(t, env)
	first, err := startupBroker(context.Background(), zap.NewNop(), getenv)
	if err != nil {
		t.Fatal(err)
	}
	first.listener.Close()
	if err := first.CloseStores(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_identities (app_id, signer, tls_pins, verified_at) VALUES (?,?,?,?)`,
		"prov-1", "0x00000000000000000000000000000000000000a1", `["`+strings.Repeat("ab", 32)+`"]`, time.Now().Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	app, err := startupBroker(context.Background(), zap.NewNop(), getenv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.listener.Close(); app.CloseStores() })
	listing := &acctbroker.Listing{AppID: "prov-1", URL: "https://provider.invalid"}
	for _, c := range []struct {
		method, path string
		goesOn       bool
	}{
		{http.MethodGet, "/api/sandbox/sbx-1", true},
		{http.MethodPost, "/api/sandbox/sbx-1/stop", true},
		{http.MethodPost, "/api/sandbox/sbx-1/start", false},
		{http.MethodPost, "/api/sandbox", false},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err := app.broker.ProviderGateway.Forward(ctx, listing, c.method, c.path, nil, nil)
		cancel()
		if err == nil {
			t.Fatalf("%s %s reached a provider that is not there", c.method, c.path)
		}
		if refused := strings.Contains(err.Error(), "no identity of the provider"); refused == c.goesOn {
			t.Errorf("%s %s while nobody can verify the provider: %v; may it go by the last identity: %v", c.method, c.path, err, c.goesOn)
		}
	}
}
