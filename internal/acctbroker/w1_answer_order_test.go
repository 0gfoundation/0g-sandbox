package acctbroker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func w1Verdict(t *testing.T, f *usageFixture, serve bool, reason string, refreshedAt int64) {
	t.Helper()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: serve, Reason: reason, RefreshedAt: refreshedAt}); err != nil {
		t.Fatal(err)
	}
}

func w1Key(t *testing.T, f *usageFixture, key KeyState) {
	t.Helper()
	if err := f.store.SetKeyState(context.Background(), key); err != nil {
		t.Fatal(err)
	}
}

func w1Mark(t *testing.T, f *usageFixture, at int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`UPDATE key_states SET marked_at=?`, at); err != nil {
		t.Fatal(err)
	}
}

func w1Answer(t *testing.T, f *usageFixture, ws int64) ItemAnswer {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"window_start": ws, "window_end": ws + 60, "items": []map[string]any{
		{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 0, "present": true, "closed": false}}})
	code, _, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("usage %d %v", code, err)
	}
	return answers["sbx-1"]
}

func TestW1TheKeyComesFirstInTheAnswer(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	stale := now - int64(AccountStaleSecsDefault)
	for _, tc := range []struct {
		name     string
		noKey    bool
		key      KeyState
		markedA  int64
		serve    bool
		reason   string
		verdictA int64
		at       int64
		want     string
	}{
		{name: "an unusable key beside a stale verdict",
			key:      KeyState{KeyID: "key-1", Usable: false, BegunAt: stale - 2000, WrittenAt: stale - 2000},
			verdictA: stale - 2000, at: now, want: "key_unusable"},
		{name: "an expired key beside a stale verdict",
			key:      KeyState{KeyID: "key-1", Usable: true, ExpiresAt: now - 60, BegunAt: stale - 2000, WrittenAt: stale - 2000},
			verdictA: stale - 2000, at: now, want: "key_unusable"},
		{name: "an unusable key beside a stop verdict",
			key:   KeyState{KeyID: "key-1", Usable: false, BegunAt: now - 60, WrittenAt: now - 60},
			serve: false, reason: "no_funds", verdictA: now - 60, at: now, want: "key_unusable"},
		{name: "an expired key beside a stop verdict",
			key:   KeyState{KeyID: "key-1", Usable: true, ExpiresAt: now - 1, BegunAt: now - 60, WrittenAt: now - 60},
			serve: false, reason: "no_funds", verdictA: now - 60, at: now, want: "key_unusable"},
		{name: "a key marked for too long beside a stop verdict",
			key:     KeyState{KeyID: "key-1", Usable: true, BegunAt: now - 60, WrittenAt: now - 60},
			markedA: stale - 60, serve: false, reason: "no_funds", verdictA: now - 60, at: now, want: "account_unreachable"},
		{name: "a key marked for too long beside a fresh verdict",
			key:     KeyState{KeyID: "key-1", Usable: true, BegunAt: now - 60, WrittenAt: now - 60},
			serve:   true,
			markedA: stale - 60, verdictA: now - 60, at: now, want: "account_unreachable"},
		{name: "a key marked briefly beside a fresh verdict",
			key:   KeyState{KeyID: "key-1", Usable: true, BegunAt: now - 60, WrittenAt: now - 60},
			serve: true, markedA: stale + 60, verdictA: now - 60, at: now, want: "continue"},
		{name: "a stop verdict with nothing wrong with the key",
			key:   KeyState{KeyID: "key-1", Usable: true, BegunAt: now - 60, WrittenAt: now - 60},
			serve: false, reason: "no_funds", verdictA: now - 60, at: now, want: "no_funds"},
		{name: "nothing stored about the key",
			noKey: true, serve: true, verdictA: now - 60, at: now, want: "continue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noKey {
				if _, err := f.store.db.Exec(`DELETE FROM key_states`); err != nil {
					t.Fatal(err)
				}
			} else {
				w1Key(t, f, tc.key)
				if tc.markedA != 0 {
					w1Mark(t, f, tc.markedA)
				}
			}
			w1Verdict(t, f, tc.serve, tc.reason, tc.verdictA)
			f.br.Now = func() time.Time { return time.Unix(tc.at, 0) }
			got := w1Answer(t, f, tc.at-120)
			want := ItemAnswer{Verdict: "stop", Reason: tc.want}
			if tc.want == "continue" {
				want = ItemAnswer{Verdict: "continue"}
			}
			if got != want {
				t.Fatalf("answer = %+v, want %+v", got, want)
			}
		})
	}
}

func TestW1AKeyThatEndsBetweenTwoReportsIsStoppedWithoutALookup(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	w1Key(t, f, KeyState{KeyID: "key-1", Usable: true, ExpiresAt: now + 90, BegunAt: now - 60, WrittenAt: now - 60})
	w1Verdict(t, f, true, "", now-60)
	if a := w1Answer(t, f, now-180); a.Verdict != "continue" {
		t.Fatalf("before its end: %+v", a)
	}
	f.br.Now = func() time.Time { return time.Unix(now+120, 0) }
	a := w1Answer(t, f, now-60)
	if a.Verdict != "stop" || a.Reason != "key_unusable" {
		t.Fatalf("after its end: %+v, want stop key_unusable", a)
	}
	if _, err := f.store.db.Exec(`UPDATE key_states SET usable=1, expires_at=0`); err != nil {
		t.Fatal(err)
	}
	f.br.Now = func() time.Time { return time.Unix(now+240, 0) }
	if a := w1Answer(t, f, now); a.Verdict != "continue" {
		t.Fatalf("the verdict is fresh and the key never ends: %+v", a)
	}
}
