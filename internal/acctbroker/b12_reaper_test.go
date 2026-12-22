package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const b12TriedAgain = "tried-again"
const b12Abandoned = "abandoned"
const b12AbandonedWithDelete = "abandoned-with-delete"

func b12Row(t *testing.T, status int, body string, err error, want string) {
	t.Helper()
	dir := t.TempDir()
	store, err0 := OpenSQLite(dir + "/test.db")
	if err0 != nil {
		t.Fatal(err0)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		if err != nil {
			return 0, nil, err
		}
		return status, []byte(body), nil
	}
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry:        "0x1234567890123456789012345678901234567890",
		ProviderGateway: gw, Now: cl.Now}
	now := cl.Now()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1", URL: "http://prov1.invalid",
		Registry: br.Registry, ChainID: br.ChainID, Owner: "0xowner", Nonce: "n", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: b9Rate100(), BrokerAppID: "broker-1", CreatedAt: now.Unix(), UpdatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	o := &Order{ID: "ord-t", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-1", CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now.Add(-10 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlacingForward(context.Background(), "ord-t", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	listing, lerr := store.GetListing(context.Background(), "prov-1")
	if lerr != nil {
		t.Fatal(lerr)
	}
	pf := PlacingForward{OrderID: "ord-t", ProviderAppID: "prov-1", ForwardBody: []byte(`{}`), Payload: []byte(`{}`), UpdatedAt: now.Add(-4 * time.Minute).Unix()}
	br.reapOnePlacing(context.Background(), listing, pf, now)

	fresh, err := store.GetOrder(context.Background(), "ord-t")
	if err != nil {
		t.Fatal(err)
	}
	var claims int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("status %d: the claim was not released", status)
	}
	rows, err := store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	switch want {
	case b12AbandonedWithDelete:
		if fresh.State != OrderAbandoned {
			t.Fatalf("status %d body %q: order %s, want abandoned", status, body, fresh.State)
		}
		if len(rows) != 1 || rows[0].SandboxID != "sbx-table" {
			t.Fatalf("status %d body %q: deletes %+v, want the named sandbox queued", status, body, rows)
		}
	case b12Abandoned:
		if fresh.State != OrderAbandoned {
			t.Fatalf("status %d body %q: order %s, want abandoned", status, body, fresh.State)
		}
		if len(rows) != 0 {
			t.Fatalf("status %d body %q: deletes %+v, want none", status, body, rows)
		}
	case b12TriedAgain:
		if fresh.State != OrderPlacing {
			t.Fatalf("status %d body %q: order %s, want placing to try again", status, body, fresh.State)
		}
		if len(rows) != 0 {
			t.Fatalf("status %d body %q: deletes %+v, want none", status, body, rows)
		}
	}
}

func TestB12WhatARepeatedCreatesAnswerMeans(t *testing.T) {
	idBody := `{"id":"sbx-table","cpu":2,"memory":4,"disk":10}`
	type row struct {
		name   string
		status int
		body   string
		err    error
		want   string
	}
	for _, r := range []row{
		{"200 with id", 200, idBody, nil, b12AbandonedWithDelete},
		{"201 with id", 201, idBody, nil, b12AbandonedWithDelete},
		{"202 with id", 202, idBody, nil, b12AbandonedWithDelete},
		{"200 without id", 200, `{"cpu":2}`, nil, b12TriedAgain},
		{"no answer", 0, "", fmt.Errorf("broken pipe"), b12TriedAgain},
		{"401", 401, `{}`, nil, b12TriedAgain},
		{"403", 403, `{}`, nil, b12TriedAgain},
		{"408", 408, `{}`, nil, b12TriedAgain},
		{"429", 429, `{}`, nil, b12TriedAgain},
		{"500", 500, `{}`, nil, b12TriedAgain},
		{"503", 503, `{}`, nil, b12TriedAgain},
		{"order_in_progress", 409, `{"error":"order_in_progress"}`, nil, b12TriedAgain},
		{"order_closed", 409, `{"error":"order_closed"}`, nil, b12Abandoned},
		{"rate_mismatch", 409, `{"error":"rate_mismatch","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":100,"disk_gb_kmin_micros":100}}`, nil, b12Abandoned},
		{"404", 404, `{"error":"not_found"}`, nil, b12Abandoned},
		{"a refusal 400", 400, `{"error":"boom"}`, nil, b12Abandoned},
		{"a refusal 413", 413, `{"error":"too_large"}`, nil, b12Abandoned},
		{"a refusal 422", 422, `{"error":"invalid"}`, nil, b12Abandoned},
	} {
		r := r
		t.Run(strings.ToLower(r.name), func(t *testing.T) {
			b12Row(t, r.status, r.body, r.err, r.want)
		})
	}
}
