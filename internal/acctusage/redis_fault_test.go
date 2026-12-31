package acctusage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var errInjected = errors.New("injected redis failure")

type redisFault struct {
	match func(redis.Cmder) bool
	left  int
	hits  int
}

func (h *redisFault) fires(cmds ...redis.Cmder) bool {
	if h.left == 0 {
		return false
	}
	for _, c := range cmds {
		if !h.match(c) {
			continue
		}
		h.left--
		h.hits++
		for _, c := range cmds {
			c.SetErr(errInjected)
		}
		return true
	}
	return false
}

func (h *redisFault) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *redisFault) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.fires(cmd) {
			return errInjected
		}
		return next(ctx, cmd)
	}
}

func (h *redisFault) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.fires(cmds...) {
			return errInjected
		}
		return next(ctx, cmds)
	}
}

func names(c redis.Cmder, key string) bool {
	for _, a := range c.Args() {
		if s, ok := a.(string); ok && strings.HasPrefix(s, key) {
			return true
		}
	}
	return false
}

func reads(key string) func(redis.Cmder) bool {
	return func(c redis.Cmder) bool { return c.Name() == "get" && names(c, key) }
}

func writes(key string) func(redis.Cmder) bool {
	return func(c redis.Cmder) bool {
		switch c.Name() {
		case "set", "del", "zadd", "zrem", "eval", "evalsha":
			return names(c, key)
		}
		return false
	}
}

type sentMinute struct {
	Start   int64
	Sandbox string
	RunSecs int
	Closed  bool
}

type ageLimitBroker struct {
	mu   sync.Mutex
	now  func() int64
	down bool
	sent []sentMinute
}

func (b *ageLimitBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var body reportBody
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.WindowStart < b.now()-3600 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if b.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for _, it := range body.Items {
		b.sent = append(b.sent, sentMinute{body.WindowStart, it.SandboxID, it.RunSecs, it.Closed})
	}
	w.Write([]byte(`{"sandboxes":{}}`)) //nolint:errcheck
}

type sandboxLife struct {
	*fixture
	reporter *Reporter
	broker   *ageLimitBroker
}

func newSandboxLife(t *testing.T) *sandboxLife {
	t.Helper()
	l := &sandboxLife{fixture: newFixture(t)}
	l.sampler = NewSampler(l.ledger, l.lister, l.clock, zap.NewNop(), nil)
	l.sampler.Lookup = goneGetter
	l.sampler.QueueStop = func(context.Context, string, string) error { return nil }
	l.broker = &ageLimitBroker{now: func() int64 { return l.clock.t }}
	srv := httptest.NewServer(l.broker)
	t.Cleanup(srv.Close)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	l.reporter = NewReporter(ReporterDeps{
		Ledger: l.ledger, Lister: l.lister, SignKey: key,
		OwnAppID: "provider-app", BrokerAppID: "the-broker", BrokerURL: srv.URL,
		MaxStaleSecs: 600, Mock: true, Log: zap.NewNop(),
		QueueStop: func(context.Context, string, string) error { return nil },
		Now:       func() time.Time { return time.Unix(l.clock.t, 0) },
	})
	return l
}

func (l *sandboxLife) add(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := l.ledger.Create(context.Background(), seeded(id)); err != nil {
			t.Fatal(err)
		}
	}
}

func (l *sandboxLife) fail(times int, match func(redis.Cmder) bool) *redisFault {
	h := &redisFault{match: match, left: times}
	l.ledger.rdb.AddHook(h)
	return h
}

func (l *sandboxLife) tick(at int64, listed ...daytona.Sandbox) error {
	l.lister.frames = [][]daytona.Sandbox{listed}
	l.lister.calls = 0
	l.clock.t = at
	return l.sampler.Tick(context.Background())
}

func (l *sandboxLife) mustTick(t *testing.T, at int64, listed ...daytona.Sandbox) {
	t.Helper()
	if err := l.tick(at, listed...); err != nil {
		t.Fatalf("tick at +%d: %v", at-anchor, err)
	}
}

func (l *sandboxLife) report(at int64) {
	l.clock.t = at
	l.reporter.ReportOnce(context.Background()) //nolint:errcheck
}

func (l *sandboxLife) deleteAndClose(t *testing.T, at int64) {
	t.Helper()
	if err := l.ledger.MarkDeleteIntent(context.Background(), "sb-1"); err != nil {
		t.Fatal(err)
	}
	l.mustTick(t, at)
}

func (l *sandboxLife) minutesOf(sandbox string) []int64 {
	l.broker.mu.Lock()
	defer l.broker.mu.Unlock()
	var out []int64
	for _, m := range l.broker.sent {
		if m.Sandbox == sandbox {
			out = append(out, m.Start-anchor)
		}
	}
	return out
}

func (l *sandboxLife) closedMinutes() []sentMinute {
	l.broker.mu.Lock()
	defer l.broker.mu.Unlock()
	var out []sentMinute
	for _, m := range l.broker.sent {
		if m.Closed {
			out = append(out, m)
		}
	}
	return out
}

func (l *sandboxLife) leftovers(t *testing.T, sandbox string) []string {
	t.Helper()
	ctx := context.Background()
	named, err := l.ledger.rdb.Keys(ctx, "*"+sandbox+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, k := range named {
		if !strings.HasPrefix(k, orderKeyPrefix) {
			keys = append(keys, k)
		}
	}
	for _, set := range []string{ledgerIndexKey, windowIndexKey, windowQueueKey} {
		members, err := l.ledger.rdb.ZRange(ctx, set, 0, -1).Result()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if strings.HasPrefix(m, sandbox) {
				keys = append(keys, set+" "+m)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func assertFired(t *testing.T, h *redisFault, want int) {
	t.Helper()
	if h.hits != want {
		t.Fatalf("the injected failure must hit %d times, got %d", want, h.hits)
	}
}

func TestAQueuedMinuteThatCannotBeReadIsSentOnTheNextReport(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.mustTick(t, anchor+60, acct("sb-1", "started"))
	l.mustTick(t, anchor+120, acct("sb-1", "started"))
	h := l.fail(1, reads(windowKey("sb-1", anchor)))

	for i := int64(0); i < 4; i++ {
		l.report(anchor + 125 + 60*i)
	}

	assertFired(t, h, 1)
	if got := l.minutesOf("sb-1"); !reflect.DeepEqual(got, []int64{0, 60, 120}) {
		t.Fatalf("one failed read must neither lose a minute nor change the order, the broker got %v", got)
	}
}

func TestTheClosedMinuteWaitsForAnOlderMinuteThatCannotBeRead(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.mustTick(t, anchor+60, acct("sb-1", "started"))
	l.deleteAndClose(t, anchor+75)
	h := l.fail(1, reads(windowKey("sb-1", anchor)))

	for i := int64(0); i < 4; i++ {
		l.report(anchor + 125 + 60*i)
		l.mustTick(t, anchor+130+60*i)
	}

	assertFired(t, h, 1)
	if got := l.minutesOf("sb-1"); !reflect.DeepEqual(got, []int64{0, 60}) {
		t.Fatalf("the full minute must reach the broker before the closed one, got %v", got)
	}
	if closed := l.closedMinutes(); len(closed) != 1 || closed[0].Start != anchor+60 {
		t.Fatalf("the last minute must carry the close, got %+v", closed)
	}
}

func TestAnAcknowledgedCloseWhoseCleanupFailsLeavesNothingBehind(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.deleteAndClose(t, anchor+15)
	h := l.fail(1, writes(windowQueueKey))

	for i := int64(0); i < 4; i++ {
		l.report(anchor + 75 + 60*i)
		l.mustTick(t, anchor+90+60*i)
	}
	l.mustTick(t, anchor+8*3600)

	assertFired(t, h, 1)
	if left := l.leftovers(t, "sb-1"); len(left) != 0 {
		t.Fatalf("a delivered close must leave nothing but the closed order key, got %v", left)
	}
}

func TestARefusedCloseWhoseMarkFailsStillEndsTheRecord(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.deleteAndClose(t, anchor+15)
	h := l.fail(1, writes(asideKeyPrefix))

	for i := int64(0); i < 20; i++ {
		l.report(anchor + 3700 + 60*i)
		l.mustTick(t, anchor+3715+60*i)
	}

	assertFired(t, h, 1)
	if _, err := l.ledger.Get(context.Background(), "sb-1"); !errors.Is(err, redis.Nil) {
		t.Fatalf("twenty minutes after the refused close its record must be gone, got %v and %v", err, l.leftovers(t, "sb-1"))
	}
}

func TestACloseTheBrokerFindsTooOldIsStatedAgain(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.broker.down = true
	l.deleteAndClose(t, anchor+15)
	for at := anchor + 60; at < anchor+3700; at += 60 {
		l.report(at)
		l.mustTick(t, at+15)
	}
	l.broker.down = false

	for i := int64(0); i < 10; i++ {
		l.report(anchor + 3700 + 60*i)
		l.mustTick(t, anchor+3715+60*i)
	}

	closed := l.closedMinutes()
	if len(closed) != 1 || closed[0].RunSecs != 0 {
		t.Fatalf("the broker must learn of the close once and without run time after an outage of over an hour, got %+v", closed)
	}
	l.mustTick(t, anchor+10*3600)
	if left := l.leftovers(t, "sb-1"); len(left) != 0 {
		t.Fatalf("nothing of the sandbox may be left after the six hour hold, got %v", left)
	}
}

func TestAClosedOrderStaysClosedWhenItsKeyCannotBeRead(t *testing.T) {
	l := newSandboxLife(t)
	closedOrderKey(t, l.fixture, "o-old", "sb-1", anchor-900)
	stopped := closedOrderSandbox("sb-1", "o-old", "stopped")
	l.mustTick(t, anchor, stopped)
	h := l.fail(1, reads(orderKeyPrefix))

	for i := int64(1); i <= 4; i++ {
		l.mustTick(t, anchor+15*i, stopped)
	}

	assertFired(t, h, 1)
	order, _, err := l.ledger.OrderState(context.Background(), "o-old")
	if err != nil || order.State != "closed" || l.ledger.rdb.Exists(context.Background(), ledgerKey("sb-1")).Val() != 0 {
		t.Fatalf("one failed read must not open a closed order again, got %+v %v and %v", order, err, l.leftovers(t, "sb-1"))
	}
}

func TestAClosedOrderStaysClosedForAsLongAsItsSandboxIsListed(t *testing.T) {
	l := newSandboxLife(t)
	ctx := context.Background()
	stopped := closedOrderSandbox("sb-1", "o-old", "stopped")
	if err := l.ledger.SetOrderClosed(ctx, "o-old", "sb-1", anchor); err != nil {
		t.Fatal(err)
	}
	if err := l.ledger.rdb.Expire(ctx, orderKeyPrefix+"o-old", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}

	l.mustTick(t, anchor+15, stopped)

	if ttl := l.ledger.rdb.TTL(ctx, orderKeyPrefix+"o-old").Val(); ttl < 29*24*time.Hour {
		t.Fatalf("the order key must be kept for another 30 days while the sandbox is listed, it expires in %v", ttl)
	}
}

func TestAGapMinuteThatCannotBeWrittenIsWrittenOnTheNextTick(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	h := l.fail(1, writes(windowKey("sb-1", anchor+120)))

	for i := int64(0); i < 8; i++ {
		l.tick(anchor+300+15*i, acct("sb-1", "started")) //nolint:errcheck
	}
	l.report(anchor + 425)

	assertFired(t, h, 1)
	if got := l.minutesOf("sb-1"); !reflect.DeepEqual(got, []int64{0, 60, 120, 180, 240, 300, 360}) {
		t.Fatalf("every minute of the gap must reach the broker once and in order, got %v", got)
	}
}

func TestTheClosedMinuteIsTheLastOneWritten(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1")
	l.mustTick(t, anchor, acct("sb-1", "started"))
	l.mustTick(t, anchor+45, acct("sb-1", "started"))
	h := l.fail(1, writes(ledgerKey("sb-1")))
	l.tick(anchor+75, acct("sb-1", "started")) //nolint:errcheck
	l.deleteAndClose(t, anchor+80)

	l.report(anchor + 125)

	assertFired(t, h, 1)
	sent := l.minutesOf("sb-1")
	closed := l.closedMinutes()
	if len(closed) != 1 || closed[0].Start-anchor != sent[len(sent)-1] {
		t.Fatalf("no minute may follow the closed one, the broker got %v with the close in %+v", sent, closed)
	}
}

func TestARecordThatCannotBeWrittenDoesNotHoldBackTheOthers(t *testing.T) {
	l := newSandboxLife(t)
	l.add(t, "sb-1", "sb-2", "sb-3")
	listed := []daytona.Sandbox{acct("sb-1", "started"), acct("sb-2", "started"), acct("sb-3", "started")}
	l.fail(-1, writes(ledgerKey("sb-1")))

	if err := l.tick(anchor, listed...); !errors.Is(err, errInjected) {
		t.Fatalf("the tick must report the failure, got %v", err)
	}

	l.report(anchor + 65)
	for _, id := range []string{"sb-2", "sb-3"} {
		if got := l.minutesOf(id); !reflect.DeepEqual(got, []int64{0}) {
			t.Fatalf("%s must be sampled although sb-1 cannot be written, got %v", id, got)
		}
	}
}

func TestARecordThatCannotBeWrittenDoesNotHoldBackThePurge(t *testing.T) {
	l := newSandboxLife(t)
	ctx := context.Background()
	l.add(t, "sb-1")
	if err := l.ledger.AddWindow(ctx, seededWindow("sb-old", anchor-7*3600, 60, false)); err != nil {
		t.Fatal(err)
	}
	l.fail(-1, writes(ledgerKey("sb-1")))

	if err := l.tick(anchor, acct("sb-1", "started")); !errors.Is(err, errInjected) {
		t.Fatalf("the tick must report the failure, got %v", err)
	}

	if left := l.leftovers(t, "sb-old"); len(left) != 0 {
		t.Fatalf("a minute past the six hour hold must be purged, got %v", left)
	}
}

func TestATickGivesUpAfterThreeRecordsInARowCannotBeWritten(t *testing.T) {
	l := newSandboxLife(t)
	var listed []daytona.Sandbox
	for _, id := range []string{"sb-1", "sb-2", "sb-3", "sb-4", "sb-5", "sb-6"} {
		l.add(t, id)
		listed = append(listed, acct(id, "started"))
	}
	h := l.fail(-1, writes(ledgerKeyPrefix))

	if err := l.tick(anchor, listed...); !errors.Is(err, errInjected) {
		t.Fatalf("the tick must report the failure, got %v", err)
	}

	assertFired(t, h, 3)
}
