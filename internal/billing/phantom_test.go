package billing

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/voucher"
)

// countingSigner records what the generator tried to bill.
type countingSigner struct{ vouchers []voucher.SandboxVoucher }

func (c *countingSigner) Enqueue(_ context.Context, v *voucher.SandboxVoucher) error {
	c.vouchers = append(c.vouchers, *v)
	return nil
}

func (c *countingSigner) billed(sandboxID string) int {
	n := 0
	for _, v := range c.vouchers {
		if v.SandboxID == sandboxID {
			n++
		}
	}
	return n
}

type staticBillable struct {
	live map[string]bool
	err  error
	// gone is what the authoritative per-id lookup reports. Default false:
	// absent from the listing is not by itself proof of deletion.
	gone     map[string]bool
	confirms int
}

func (s staticBillable) BillableSandboxIDs(context.Context) (map[string]bool, error) {
	return s.live, s.err
}

func (s *staticBillable) ConfirmGone(_ context.Context, sandboxID string) bool {
	s.confirms++
	return s.gone[sandboxID]
}

func setClock(t *testing.T, rdb *redis.Client, sandboxID string, at int64) {
	t.Helper()
	if err := rdb.HSet(context.Background(), sessionKey(sandboxID), "next_voucher_at", at).Err(); err != nil {
		t.Fatal(err)
	}
}

// phantomFixture opens sessions for the given sandboxes, all due to be billed.
func phantomFixture(t *testing.T, sandboxes ...string) (*redis.Client, *EventHandler, *countingSigner) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	sig := &countingSigner{}
	h := NewEventHandler(rdb, "0xPROV",
		big.NewInt(1000), // flat compute price
		big.NewInt(0),    // create fee
		big.NewInt(0), big.NewInt(0),
		60, sig, zap.NewNop())

	past := time.Now().Unix() - 120 // overdue, so every session bills this tick
	for _, sb := range sandboxes {
		if err := CreateSession(context.Background(), rdb, Session{
			SandboxID: sb, Owner: "0xAAA", Provider: "0xPROV",
			NextVoucherAt: past, PricePerSec: "1000",
		}); err != nil {
			t.Fatal(err)
		}
	}
	return rdb, h, sig
}

// A session whose sandbox the runtime no longer has must not be billed. This
// is the shape found on dev: five sessions still emitting a voucher a minute
// for sandboxes deleted long before. Nothing was collected only because the
// account was empty — a deposit would have been drained at the full rate for
// compute that never ran.
func TestGenerator_SkipsSessionWithNoLiveSandbox(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-live", "sb-phantom")
	billable := &staticBillable{live: map[string]bool{"sb-live": true}}

	runGeneration(context.Background(), rdb, h, billable, nil, map[string]int{}, zap.NewNop())

	if got := sig.billed("sb-phantom"); got != 0 {
		t.Errorf("phantom sandbox billed %d times; the session outlived the sandbox "+
			"and the generator charged for compute that does not exist", got)
	}
	if got := sig.billed("sb-live"); got == 0 {
		t.Error("live sandbox was not billed; the gate must not block real usage")
	}
}

// An archived sandbox runs nothing, so a session pointed at one is as wrong as
// a session pointed at nothing.
func TestGenerator_ArchivedSandboxIsNotBillable(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-archived")
	// The adapter drops archived ids before they reach the generator, so an
	// archived sandbox is simply absent from the set.
	billable := &staticBillable{live: map[string]bool{}}

	runGeneration(context.Background(), rdb, h, billable, nil, map[string]int{}, zap.NewNop())

	if got := sig.billed("sb-archived"); got != 0 {
		t.Errorf("archived sandbox billed %d times", got)
	}
}

// A listing failure means "unknown", not "gone". Sandboxes run on the runners,
// so an unreachable control plane does not stop the compute the user is
// getting — declining to bill through an outage would give it away. This is
// the deliberate fail-open direction.
func TestGenerator_BillsWhenSandboxListUnavailable(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-live")
	billable := &staticBillable{err: errors.New("connection refused")}

	runGeneration(context.Background(), rdb, h, billable, nil, map[string]int{}, zap.NewNop())

	if got := sig.billed("sb-live"); got == 0 {
		t.Error("nothing billed while the sandbox list was unavailable — an outage " +
			"of the control plane would hand out free compute")
	}
}

// A sandbox that exists but does not run is charged for nothing, also not
// afterwards: whoever brings it back, the owner with a start or the operator at
// the runtime, only the time from then on is owed.
func TestGenerator_TimeASandboxDoesNotRunIsNeverOwed(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-error")
	ctx := context.Background()
	clock := func() int64 {
		t.Helper()
		s, err := GetSession(ctx, rdb, "sb-error")
		if err != nil || s == nil {
			t.Fatalf("session: %v, %v", s, err)
		}
		return s.NextVoucherAt
	}
	setClock(t, rdb, "sb-error", time.Now().Unix()-3600)

	broken := &staticBillable{live: map[string]bool{"sb-error": false}, gone: map[string]bool{"sb-error": true}}
	skips := map[string]int{}
	for i := 0; i < phantomSkipsBeforeConfirm+2; i++ {
		runGeneration(ctx, rdb, h, broken, nil, skips, zap.NewNop())
	}
	if n := sig.billed("sb-error"); n != 0 {
		t.Fatalf("%d vouchers for a sandbox that did not run", n)
	}
	if broken.confirms != 0 || len(skips) != 0 {
		t.Errorf("a sandbox that is in the list was looked for as if it were gone (%d lookups, %d counted)", broken.confirms, len(skips))
	}
	if behind := time.Now().Unix() - clock(); behind > 5 {
		t.Errorf("the clock stands %d s back: a sandbox that runs again would owe them at once", behind)
	}

	runGeneration(ctx, rdb, h, &staticBillable{live: map[string]bool{"sb-error": true}}, nil, skips, zap.NewNop())
	if n := sig.billed("sb-error"); n != 1 {
		t.Errorf("%d vouchers in the first tick after it runs again, want one period", n)
	}
}

// What is paid ahead stays paid when the sandbox stops running in the middle of
// a period.
func TestGenerator_APaidPeriodIsNotPaidAgainAfterAnError(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-error")
	ctx := context.Background()
	paid := time.Now().Unix() + 40
	setClock(t, rdb, "sb-error", paid)
	for _, runs := range []bool{false, true} {
		runGeneration(ctx, rdb, h, &staticBillable{live: map[string]bool{"sb-error": runs}}, nil, map[string]int{}, zap.NewNop())
		if s, err := GetSession(ctx, rdb, "sb-error"); err != nil || s == nil || s.NextVoucherAt != paid || sig.billed("sb-error") != 0 {
			t.Errorf("running %v: %+v, %v, %d vouchers; the period is paid until %d", runs, s, err, sig.billed("sb-error"), paid)
		}
	}
}

// After a restart the first listing often fails, and every session is behind by
// the time the machine was down. Until the runtime says what ran, one period a
// tick is charged, not that whole time.
func TestGenerator_BacklogWaitsForTheSandboxList(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-ran", "sb-archived")
	ctx := context.Background()
	behind := time.Now().Unix() - 3600
	clock := func(id string) int64 {
		t.Helper()
		s, err := GetSession(ctx, rdb, id)
		if err != nil || s == nil {
			t.Fatalf("session of %s: %v, %v", id, s, err)
		}
		return s.NextVoucherAt
	}
	for _, id := range []string{"sb-ran", "sb-archived"} {
		setClock(t, rdb, id, behind)
	}

	skips := map[string]int{}
	runGeneration(ctx, rdb, h, &staticBillable{err: errors.New("connection refused")}, nil, skips, zap.NewNop())
	for _, id := range []string{"sb-ran", "sb-archived"} {
		if got := clock(id) - behind; got != 60 || sig.billed(id) != 1 {
			t.Errorf("%s: %d s charged in %d vouchers while nobody knew whether it ran, want one period", id, got, sig.billed(id))
		}
	}

	runGeneration(ctx, rdb, h, &staticBillable{live: map[string]bool{"sb-ran": true}}, nil, skips, zap.NewNop())
	if got := clock("sb-archived") - behind; got != 60 {
		t.Errorf("sb-archived: %d s charged; it did not run", got)
	}
	if got := clock("sb-ran"); got <= time.Now().Unix() {
		t.Errorf("sb-ran: the rest is not charged once the list shows it running (clock %d s behind)", time.Now().Unix()-got)
	}
}

// No gate configured keeps the previous behaviour exactly.
func TestGenerator_NilGateBillsEverySession(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-one", "sb-two")

	runGeneration(context.Background(), rdb, h, nil, nil, map[string]int{}, zap.NewNop())

	for _, sb := range []string{"sb-one", "sb-two"} {
		if sig.billed(sb) == 0 {
			t.Errorf("%s not billed with the gate disabled", sb)
		}
	}
}

// Skipping must not advance the billing clock: if the session is later found
// to be legitimate, the periods it covers are still owed. Leaving
// NextVoucherAt in the past keeps the catch-up path able to collect them.
func TestGenerator_SkippedSessionKeepsItsClock(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-phantom")
	ctx := context.Background()

	before, err := GetSession(ctx, rdb, "sb-phantom")
	if err != nil || before == nil {
		t.Fatalf("setup: %v", err)
	}

	runGeneration(ctx, rdb, h, &staticBillable{live: map[string]bool{}}, nil, map[string]int{}, zap.NewNop())

	after, err := GetSession(ctx, rdb, "sb-phantom")
	if err != nil || after == nil {
		t.Fatalf("session should survive a skip: %v", err)
	}
	if after.NextVoucherAt != before.NextVoucherAt {
		t.Errorf("skipped session's clock moved from %d to %d; the unbilled periods "+
			"would be silently forgiven", before.NextVoucherAt, after.NextVoucherAt)
	}
}

// A sandbox deleted straight through Daytona fires no billing hook and leaves
// no stop marker, so nothing downstream would ever close its session — it
// would be skipped every tick for the life of the process. After enough
// consecutive absences to rule out a listing that raced a create, the session
// is confirmed against the authoritative per-id lookup and closed.
func TestGenerator_ClosesSessionOnceRuntimeConfirmsItIsGone(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-deleted")
	ctx := context.Background()
	billable := &staticBillable{
		live: map[string]bool{},
		gone: map[string]bool{"sb-deleted": true},
	}
	skips := map[string]int{}

	// Below the threshold the session survives: one absent listing is not
	// proof, and the authoritative lookup is not worth a call per tick.
	for i := 0; i < phantomSkipsBeforeConfirm-1; i++ {
		runGeneration(ctx, rdb, h, billable, nil, skips, zap.NewNop())
	}
	if s, _ := GetSession(ctx, rdb, "sb-deleted"); s == nil {
		t.Fatalf("session closed after %d skips; the threshold is %d",
			phantomSkipsBeforeConfirm-1, phantomSkipsBeforeConfirm)
	}
	if billable.confirms != 0 {
		t.Errorf("authoritative lookup called %d times below the threshold", billable.confirms)
	}

	runGeneration(ctx, rdb, h, billable, nil, skips, zap.NewNop())

	if s, _ := GetSession(ctx, rdb, "sb-deleted"); s != nil {
		t.Error("session survived a confirmed deletion; it would be skipped forever")
	}
	if exists, _ := rdb.Exists(ctx, "stop:sandbox:sb-deleted").Result(); exists != 0 {
		t.Error("stop marker left behind for a sandbox that no longer exists")
	}
}

// Absence from the listing is not deletion. If the authoritative lookup cannot
// prove the sandbox is gone — it errored, or the sandbox is merely unlistable
// — the session stays. Deleting it would strand a live sandbox with no billing
// session, which is the failure the stop handler's preserve-on-error path
// exists to avoid.
func TestGenerator_KeepsSessionWhenDeletionIsUnconfirmed(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-unlisted")
	ctx := context.Background()
	billable := &staticBillable{live: map[string]bool{}, gone: map[string]bool{}}
	skips := map[string]int{}

	for i := 0; i < phantomSkipsBeforeConfirm+5; i++ {
		runGeneration(ctx, rdb, h, billable, nil, skips, zap.NewNop())
	}

	if s, _ := GetSession(ctx, rdb, "sb-unlisted"); s == nil {
		t.Error("session deleted without the runtime confirming the sandbox is gone")
	}
	if billable.confirms == 0 {
		t.Error("authoritative lookup never consulted past the threshold")
	}
}

// A sandbox that reappears — a listing that raced a create, a transient gap —
// resets the count, so an intermittently-absent sandbox never accumulates its
// way to deletion.
func TestGenerator_ReappearingSandboxResetsTheSkipCount(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-flaky")
	ctx := context.Background()
	absent := &staticBillable{live: map[string]bool{}, gone: map[string]bool{"sb-flaky": true}}
	present := &staticBillable{live: map[string]bool{"sb-flaky": true}}
	skips := map[string]int{}

	for i := 0; i < phantomSkipsBeforeConfirm-1; i++ {
		runGeneration(ctx, rdb, h, absent, nil, skips, zap.NewNop())
	}
	// One sighting clears the streak.
	runGeneration(ctx, rdb, h, present, nil, skips, zap.NewNop())
	if got := skips["sb-flaky"]; got != 0 {
		t.Fatalf("skip count %d after the sandbox reappeared; want 0", got)
	}
	// Another near-threshold run must still not reach it.
	for i := 0; i < phantomSkipsBeforeConfirm-1; i++ {
		runGeneration(ctx, rdb, h, absent, nil, skips, zap.NewNop())
	}

	if s, _ := GetSession(ctx, rdb, "sb-flaky"); s == nil {
		t.Error("session deleted even though the sandbox was seen in between; " +
			"the streak must be consecutive, not cumulative")
	}
}

// Closing a phantom must also remove state held outside this package. The
// stop handler's gone-branch deregisters the broker-side session entry, which
// is written with no TTL — for a sandbox deleted straight through Daytona,
// this callback is that entry's only removal path. Without it the broker
// monitor scans a dead sandbox forever and reports it as an active session.
func TestGenerator_PhantomCloseFiresTheDeregisterCallback(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-deleted")
	ctx := context.Background()
	billable := &staticBillable{
		live: map[string]bool{},
		gone: map[string]bool{"sb-deleted": true},
	}
	skips := map[string]int{}
	var deregistered []string
	cb := func(_ context.Context, id string) { deregistered = append(deregistered, id) }

	for i := 0; i < phantomSkipsBeforeConfirm; i++ {
		runGeneration(ctx, rdb, h, billable, cb, skips, zap.NewNop())
	}

	if len(deregistered) != 1 || deregistered[0] != "sb-deleted" {
		t.Errorf("broker deregister callback got %v, want exactly [sb-deleted]; "+
			"the broker-side entry has no other removal path and would be "+
			"reported as an active session forever", deregistered)
	}
}

// The callback must not fire for sessions that are merely skipped or whose
// deletion is unconfirmed — it removes broker state, so it rides the same
// definitive-404 authorisation as the deletion itself.
func TestGenerator_NoDeregisterWithoutConfirmedDeletion(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-unlisted")
	ctx := context.Background()
	billable := &staticBillable{live: map[string]bool{}, gone: map[string]bool{}}
	skips := map[string]int{}
	fired := 0
	cb := func(context.Context, string) { fired++ }

	for i := 0; i < phantomSkipsBeforeConfirm+5; i++ {
		runGeneration(ctx, rdb, h, billable, cb, skips, zap.NewNop())
	}

	if fired != 0 {
		t.Errorf("deregister fired %d times without a confirmed deletion", fired)
	}
}

// midTick is a runtime whose list is asked for while something else happens.
type midTick struct {
	staticBillable
	during func()
}

func (m *midTick) BillableSandboxIDs(ctx context.Context) (map[string]bool, error) {
	m.during()
	return m.staticBillable.BillableSandboxIDs(ctx)
}

// A sandbox lay still for an hour with its session open. Its owner starts it
// while a tick is under way: the tick has read the old clock and the list
// already shows it running.
func TestGenerator_AStartDuringTheTickOwesNoBacklog(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-1")
	ctx := context.Background()
	setClock(t, rdb, "sb-1", time.Now().Unix()-3600)
	now := time.Now().Unix()
	runtime := &midTick{staticBillable: staticBillable{live: map[string]bool{"sb-1": true}}, during: func() {
		if err := SkipUntil(ctx, rdb, "sb-1", now); err != nil {
			t.Error(err)
		}
	}}
	runGeneration(ctx, rdb, h, runtime, nil, map[string]int{}, zap.NewNop())
	total := new(big.Int)
	for _, v := range sig.vouchers {
		total.Add(total, v.TotalFee)
	}
	if total.Cmp(big.NewInt(1000*60)) > 0 {
		t.Errorf("%s charged, want one period at most: the hour before the start was charged", total)
	}
	if s, err := GetSession(ctx, rdb, "sb-1"); err != nil || s == nil || s.NextVoucherAt < now {
		t.Errorf("the clock went back: %+v, %v", s, err)
	}
}

// The owner's stop closes the session while a tick is under way that still has
// it in hand.
func TestGenerator_AStopDuringTheTickIsNotUndone(t *testing.T) {
	rdb, h, sig := phantomFixture(t, "sb-1")
	ctx := context.Background()
	runtime := &midTick{staticBillable: staticBillable{live: map[string]bool{"sb-1": true}}, during: func() {
		h.OnStop(ctx, "sb-1")
	}}
	runGeneration(ctx, rdb, h, runtime, nil, map[string]int{}, zap.NewNop())
	if n := sig.billed("sb-1"); n != 0 {
		t.Errorf("%d vouchers after the stop", n)
	}
	if n, err := rdb.Exists(ctx, sessionKey("sb-1")).Result(); err != nil || n != 0 {
		t.Errorf("the closed session came back (%d, %v)", n, err)
	}
}

type refusingSigner struct{ countingSigner }

func (refusingSigner) Enqueue(context.Context, *voucher.SandboxVoucher) error {
	return errors.New("the queue does not answer")
}

func TestGenerator_AVoucherThatCannotBeQueuedStaysDue(t *testing.T) {
	rdb, h, _ := phantomFixture(t, "sb-1")
	ctx := context.Background()
	before, err := GetSession(ctx, rdb, "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	h.signer = &refusingSigner{}
	runGeneration(ctx, rdb, h, &staticBillable{live: map[string]bool{"sb-1": true}}, nil, map[string]int{}, zap.NewNop())
	after, err := GetSession(ctx, rdb, "sb-1")
	if err != nil || after == nil || after.NextVoucherAt != before.NextVoucherAt {
		t.Errorf("the clock stands at %+v (%v), want %d: that time would never be charged", after, err, before.NextVoucherAt)
	}
}
