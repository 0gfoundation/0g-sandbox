package alert

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
)

func newMemWebhook(t *testing.T, window time.Duration) *Webhook {
	t.Helper()
	return NewWebhook("", "0xPROV", nil, window, zap.NewNop())
}

func TestDedup_MemoryHoldsTheSameSubjectAndLetsOthersThrough(t *testing.T) {
	w := newMemWebhook(t, time.Hour)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
			map[string]any{"user": "0xAAA", "provider": "0xPROV"})
	}
	w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
		map[string]any{"user": "0xBBB", "provider": "0xPROV"})
	w.memDedupMu.Lock()
	defer w.memDedupMu.Unlock()
	if len(w.memDedupKeys) != 2 {
		t.Fatalf("memory dedup kept %d keys, want one per subject", len(w.memDedupKeys))
	}
}

func TestDedup_MemoryKeyExpiresAfterTheWindow(t *testing.T) {
	w := newMemWebhook(t, 30*time.Millisecond)
	ctx := context.Background()
	w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
		map[string]any{"user": "0xAAA", "provider": "0xPROV"})
	time.Sleep(60 * time.Millisecond)
	w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
		map[string]any{"user": "0xAAA", "provider": "0xPROV"})
	w.memDedupMu.Lock()
	defer w.memDedupMu.Unlock()
	if len(w.memDedupKeys) != 1 {
		t.Fatalf("the expired key was not dropped: %d keys", len(w.memDedupKeys))
	}
}

func TestDedup_MemoryKeepsAtMostTenThousandKeys(t *testing.T) {
	w := newMemWebhook(t, time.Hour)
	old := memDedupMaxKeys
	memDedupMaxKeys = 50
	t.Cleanup(func() { memDedupMaxKeys = old })
	ctx := context.Background()
	for i := 0; i < 80; i++ {
		w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
			map[string]any{"user": userN(i), "provider": "0xPROV"})
	}
	w.memDedupMu.Lock()
	defer w.memDedupMu.Unlock()
	if len(w.memDedupKeys) > 50 {
		t.Fatalf("memory dedup kept %d keys, want at most %d", len(w.memDedupKeys), memDedupMaxKeys)
	}
}

func userN(i int) string {
	const digits = "0123456789abcdef"
	out := []byte("0x")
	for shift := 40; shift >= 0; shift -= 4 {
		out = append(out, digits[(i>>uint(shift))&0xf])
	}
	return string(out)
}
