package billing

import (
	"context"
	"sort"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedis(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	return rdb, mr
}

var testSession = Session{
	SandboxID:     "sb-test-001",
	Owner:         "0xABCDEF1234567890ABCDEF1234567890ABCDEF12",
	Provider:      "0x1111111111111111111111111111111111111111",
	NextVoucherAt: 1_700_003_600,
}

// ── CreateSession / GetSession ───────────────────────────────────────────────

func TestCreateSession_GetSession(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	if err := CreateSession(ctx, rdb, testSession); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	got, err := GetSession(ctx, rdb, testSession.SandboxID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got == nil {
		t.Fatal("expected session, got nil")
	}

	if got.SandboxID != testSession.SandboxID {
		t.Errorf("SandboxID: got %q want %q", got.SandboxID, testSession.SandboxID)
	}
	if got.Owner != testSession.Owner {
		t.Errorf("Owner: got %q want %q", got.Owner, testSession.Owner)
	}
	if got.Provider != testSession.Provider {
		t.Errorf("Provider: got %q want %q", got.Provider, testSession.Provider)
	}
	if got.NextVoucherAt != testSession.NextVoucherAt {
		t.Errorf("NextVoucherAt: got %d want %d", got.NextVoucherAt, testSession.NextVoucherAt)
	}
}

func TestGetSession_NotFound(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	got, err := GetSession(ctx, rdb, "sb-missing")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

// ── DeleteSession ─────────────────────────────────────────────────────────────

func TestDeleteSession(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	CreateSession(ctx, rdb, testSession) //nolint:errcheck

	if err := DeleteSession(ctx, rdb, testSession.SandboxID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	got, err := GetSession(ctx, rdb, testSession.SandboxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Fatal("expected nil after delete")
	}
}

func TestDeleteSession_Idempotent(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	// Deleting a non-existent session should not error
	if err := DeleteSession(ctx, rdb, "sb-nonexistent"); err != nil {
		t.Fatalf("DeleteSession on missing key: %v", err)
	}
}

// ── ScanAllSessions ───────────────────────────────────────────────────────────

func TestScanAllSessions_Empty(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	sessions, err := ScanAllSessions(ctx, rdb)
	if err != nil {
		t.Fatalf("ScanAllSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

func TestScanAllSessions_Multiple(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	sess := []Session{
		{SandboxID: "sb-001", Owner: "0xAAAA", Provider: "0xPPPP", NextVoucherAt: 1000},
		{SandboxID: "sb-002", Owner: "0xBBBB", Provider: "0xPPPP", NextVoucherAt: 2000},
		{SandboxID: "sb-003", Owner: "0xCCCC", Provider: "0xPPPP", NextVoucherAt: 3000},
	}
	for _, s := range sess {
		CreateSession(ctx, rdb, s) //nolint:errcheck
	}

	got, err := ScanAllSessions(ctx, rdb)
	if err != nil {
		t.Fatalf("ScanAllSessions: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 sessions, got %d", len(got))
	}

	// Sort both slices by SandboxID for stable comparison
	sort.Slice(got, func(i, j int) bool { return got[i].SandboxID < got[j].SandboxID })
	sort.Slice(sess, func(i, j int) bool { return sess[i].SandboxID < sess[j].SandboxID })

	for i := range sess {
		if got[i].SandboxID != sess[i].SandboxID {
			t.Errorf("[%d] SandboxID: got %q want %q", i, got[i].SandboxID, sess[i].SandboxID)
		}
		if got[i].Owner != sess[i].Owner {
			t.Errorf("[%d] Owner: got %q want %q", i, got[i].Owner, sess[i].Owner)
		}
		if got[i].NextVoucherAt != sess[i].NextVoucherAt {
			t.Errorf("[%d] NextVoucherAt: got %d want %d", i, got[i].NextVoucherAt, sess[i].NextVoucherAt)
		}
	}
}

func TestScanAllSessions_IgnoresUnrelatedKeys(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	// Write unrelated keys
	rdb.Set(ctx, "nonce:abc", 1, 0)                       //nolint:errcheck
	rdb.Set(ctx, "stop:sandbox:sb-x", "reason", 0)        //nolint:errcheck
	rdb.HSet(ctx, "voucher:queue:0xPROV", "field", "val") //nolint:errcheck

	// And one real session
	CreateSession(ctx, rdb, testSession) //nolint:errcheck

	got, err := ScanAllSessions(ctx, rdb)
	if err != nil {
		t.Fatalf("ScanAllSessions: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 session, got %d (unrelated keys leaked in)", len(got))
	}
	if got[0].SandboxID != testSession.SandboxID {
		t.Errorf("wrong session returned: %q", got[0].SandboxID)
	}
}

func TestScanAllSessions_AfterDelete(t *testing.T) {
	rdb, _ := newTestRedis(t)
	ctx := context.Background()

	CreateSession(ctx, rdb, Session{SandboxID: "sb-A", Owner: "0xA", Provider: "0xP", NextVoucherAt: 1}) //nolint:errcheck
	CreateSession(ctx, rdb, Session{SandboxID: "sb-B", Owner: "0xB", Provider: "0xP", NextVoucherAt: 2}) //nolint:errcheck

	DeleteSession(ctx, rdb, "sb-A") //nolint:errcheck

	got, err := ScanAllSessions(ctx, rdb)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SandboxID != "sb-B" {
		t.Fatalf("expected only sb-B, got %+v", got)
	}
}

// What lies before the given moment is not owed; what is paid already stays
// paid, and a session that was closed meanwhile stays closed.
func TestSkipUntil(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	ctx := context.Background()
	if err := CreateSession(ctx, rdb, Session{SandboxID: "sb-1", Owner: "0xAAA", Provider: "0xPROV", NextVoucherAt: 1000, PricePerSec: "7"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ to, want int64 }{{5000, 5000}, {4000, 5000}, {5000, 5000}} {
		if err := SkipUntil(ctx, rdb, "sb-1", step.to); err != nil {
			t.Fatal(err)
		}
		s, err := GetSession(ctx, rdb, "sb-1")
		if err != nil || s == nil || s.NextVoucherAt != step.want || s.Owner != "0xAAA" || s.PricePerSec != "7" {
			t.Fatalf("after SkipUntil(%d): %+v, %v; want the clock at %d", step.to, s, err, step.want)
		}
	}
	if err := SkipUntil(ctx, rdb, "sb-closed", 5000); err != nil {
		t.Fatal(err)
	}
	if s, err := GetSession(ctx, rdb, "sb-closed"); err != nil || s != nil {
		t.Errorf("a closed session came back: %+v, %v", s, err)
	}
}

func TestMoveClock(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	ctx := context.Background()
	if err := CreateSession(ctx, rdb, Session{SandboxID: "sb-1", Owner: "0xAAA", Provider: "0xPROV", NextVoucherAt: 1000, PricePerSec: "7"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		from, to int64
		moved    bool
		want     int64
	}{{1000, 1060, true, 1060}, {1000, 1060, false, 1060}, {1060, 1000, true, 1000}, {1001, 1060, false, 1000}} {
		moved, err := MoveClock(ctx, rdb, "sb-1", step.from, step.to)
		if err != nil || moved != step.moved {
			t.Fatalf("MoveClock(%d, %d) = %v, %v", step.from, step.to, moved, err)
		}
		s, err := GetSession(ctx, rdb, "sb-1")
		if err != nil || s == nil || s.NextVoucherAt != step.want || s.Owner != "0xAAA" || s.PricePerSec != "7" {
			t.Fatalf("after MoveClock(%d, %d): %+v, %v; want the clock at %d", step.from, step.to, s, err, step.want)
		}
	}
	if moved, err := MoveClock(ctx, rdb, "sb-closed", 1000, 1060); err != nil || moved {
		t.Errorf("a closed session was charged: %v, %v", moved, err)
	}
	if s, err := GetSession(ctx, rdb, "sb-closed"); err != nil || s != nil {
		t.Errorf("a closed session came back: %+v, %v", s, err)
	}
}
