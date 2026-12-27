package acctbroker

import (
	"context"
	"testing"
)

func TestV5AReportForAPayerWithoutAStoredVerdictAnswersStopUnreachable(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts`); err != nil {
		t.Fatal(err)
	}
	ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", now-60, 60)
	if ans.Verdict != "stop" || ans.Reason != "account_unreachable" {
		t.Fatalf("a report for a payer without any stored verdict: %+v, want stop account_unreachable", ans)
	}
	stale := f.br.accountStaleSecs()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now - stale}); err != nil {
		t.Fatal(err)
	}
	ans, _ = w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", now-120, 60)
	if ans.Verdict != "continue" {
		t.Fatalf("a verdict exactly as old as ACCOUNT_STALE_SECS is still believed: %+v", ans)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now - stale - 1}); err != nil {
		t.Fatal(err)
	}
	ans, _ = w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", now-180, 60)
	if ans.Verdict != "stop" || ans.Reason != "account_unreachable" {
		t.Fatalf("a verdict one second past ACCOUNT_STALE_SECS: %+v, want stop account_unreachable", ans)
	}
}

func TestV5APayerScopeWithoutAnIdNamesThePayerThenTheAccount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		payer  string
		waits  int64
		left   int64
		want   string
		wantOK bool
	}{
		{"the sponsor's waiting charges stop a payer scope without an id", "acc-boss", 1000, 1000, "no_funds", false},
		{"less waiting than left goes on", "acc-boss", 400, 1000, "", true},
		{"without a payer the account's own waiting counts", "", 1000, 1000, "no_funds", false},
		{"without a payer and less waiting it goes on", "", 300, 1000, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageFixture(t)
			if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
				AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, PayerID: tc.payer,
				Scopes: []Scope{{Kind: "payer", LeftMicros: left(tc.left)}}, RefreshedAt: f.br.Now().Unix()}); err != nil {
				t.Fatal(err)
			}
			v1WaitingRow2(t, f, "acc-2", "pr-2", "key-2", tc.waits)
			verdict := Verdict{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2", Serve: true, PayerID: tc.payer,
				Scopes: []Scope{{Kind: "payer", LeftMicros: left(tc.left)}}}
			cover := f.br.scopeCover(context.Background(), "acc-2", "ord-2", verdict, 100, true)
			if cover.Err != nil {
				t.Fatal(cover.Err)
			}
			if tc.wantOK && cover.Short {
				t.Fatalf("the check before a create: %+v, want it to fit", cover)
			}
			if !tc.wantOK && (!cover.Short || cover.Left != 0) {
				t.Fatalf("the check before a create: %+v, want a refusal with nothing left", cover)
			}
			ans, _ := w2Report(t, f.br, "sbx-2", "ord-2", "acc-2", "pr-2", "key-2", f.br.Now().Unix()-60, 60)
			if tc.wantOK && ans.Verdict != "continue" {
				t.Fatalf("the report's answer: %+v, want continue", ans)
			}
			if !tc.wantOK && (ans.Verdict != "stop" || ans.Reason != tc.want) {
				t.Fatalf("the report's answer: %+v, want stop %s", ans, tc.want)
			}
		})
	}
}

func v1WaitingRow2(t *testing.T, f *usageFixture, account, principal, key string, micros int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES ('prov-1','sbx-wait2',1800000000-60,?,?,?,?,'[]',1800000000)`, account, principal, key, micros); err != nil {
		t.Fatal(err)
	}
}
