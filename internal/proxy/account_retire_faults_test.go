package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var errStoreDown = errors.New("the store is down")

type storeFault struct {
	at   int
	kind string
	gone func()
	seen int
	name string
}

func (h *storeFault) hit(cmds ...redis.Cmder) bool {
	h.seen++
	if h.at == 0 || h.seen != h.at {
		return false
	}
	h.name = fmt.Sprint(cmds[0].Args())
	return true
}

func (h *storeFault) apply(ctx context.Context, run func() error, cmds ...redis.Cmder) error {
	if !h.hit(cmds...) {
		return run()
	}
	fail := func() error {
		for _, c := range cmds {
			c.SetErr(errStoreDown)
		}
		return errStoreDown
	}
	switch h.kind {
	case "refused":
		return fail()
	case "answer lost":
		_ = run()
		return fail()
	default:
		h.gone()
		return run()
	}
}

func (h *storeFault) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *storeFault) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return h.apply(ctx, func() error { return next(ctx, cmd) }, cmd)
	}
}

func (h *storeFault) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		return h.apply(ctx, func() error { return next(ctx, cmds) }, cmds...)
	}
}

type lookupOf struct {
	state string
	err   error
	gone  func()
}

func (l lookupOf) GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error) {
	if l.gone != nil {
		l.gone()
		return nil, ctx.Err()
	}
	if l.err != nil {
		return nil, l.err
	}
	if l.state == "" {
		return nil, daytona.ErrNotFound
	}
	return &daytona.Sandbox{ID: id, State: l.state}, nil
}

func (f *adminFixture) retireWith(t *testing.T, ctx context.Context, order string, force bool, reason string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/account/orders/" + order + "/retire"
	body := []byte(fmt.Sprintf(`{"reason":%q,"force":%v}`, reason, force))
	sum := sha256.Sum256(body)
	msg, err := json.Marshal(auth.SignedRequest{
		Action: "POST:" + path, ExpiresAt: time.Now().Add(2 * time.Minute).Unix(),
		Nonce: nonceFor(t), Payload: json.RawMessage("{}"), ResourceID: order,
		Provider: adminFixtureProvider, BodySHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(auth.HashMessage(msg), f.adminKey)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	req := httptest.NewRequest("POST", path, bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("X-Wallet-Address", crypto.PubkeyToAddress(f.adminKey.PublicKey).Hex())
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msg))
	req.Header.Set("X-Wallet-Signature", "0x"+hex.EncodeToString(sig))
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

type retireSituation struct {
	name    string
	lookup  lookupOf
	force   bool
	allowed bool
	stops   bool
}

var retireSituations = []retireSituation{
	{name: "running", lookup: lookupOf{state: "started"}},
	{name: "stopped", lookup: lookupOf{state: "stopped"}},
	{name: "lookup fails", lookup: lookupOf{err: errors.New("daytona answers 500")}},
	{name: "gone", allowed: true},
	{name: "destroyed", lookup: lookupOf{state: "destroyed"}, allowed: true},
	{name: "gone, forced", force: true, allowed: true},
	{name: "running, forced", lookup: lookupOf{state: "started"}, force: true, allowed: true, stops: true},
	{name: "lookup fails, forced", lookup: lookupOf{err: errors.New("daytona answers 500")}, force: true, allowed: true, stops: true},
}

func (s retireSituation) listed() []daytona.Sandbox {
	if !s.stops && s.allowed {
		return nil
	}
	state := s.lookup.state
	if state == "" {
		state = "started"
	}
	return []daytona.Sandbox{{ID: "sb-1", State: state, CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
		"daytona-owner": "acct:acc-1", "0g-billing": "account", "0g-order": "o-1", "0g-rate": "1000:2000:3000"}}}
}

type retireRun struct {
	*adminFixture
	situation retireSituation
	stops     *retireStopRecorder
}

func newRetireRun(t *testing.T, s retireSituation) *retireRun {
	t.Helper()
	f := newAdminFixture(t, nil)
	r := &retireRun{adminFixture: f, situation: s, stops: &retireStopRecorder{}}
	r.restart()
	seedAccountRecord(t, f, "o-1", "sb-1")
	return r
}

func (r *retireRun) restart() {
	r.sampler = acctusage.NewSampler(r.ledger, &frameLister{frames: [][]daytona.Sandbox{r.situation.listed()}}, wallClockNow{}, zap.NewNop(), nil)
	r.sampler.Lookup = r.situation.lookup
	r.sampler.QueueStop = r.stops.queueStop
	r.h.Account.Retire = r.sampler.RetireOrder
}

func (r *retireRun) ticksAfterRestart(t *testing.T) {
	t.Helper()
	r.restart()
	r.sampler.Lookup = lookupOf{err: errors.New("daytona answers 500")}
	defer func() { r.sampler.Lookup = r.situation.lookup }()
	for i := 0; i < 3; i++ {
		if err := r.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

type retireOutcome struct {
	Closed  bool
	Order   string
	Stops   int
	Audits  []string
	Intent  bool
	Closing int
}

func (r *retireRun) outcome(t *testing.T) retireOutcome {
	t.Helper()
	bg := context.Background()
	rec, err := r.ledger.Get(bg, "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	order, _, err := r.ledger.OrderState(bg, "o-1")
	if err != nil {
		t.Fatal(err)
	}
	out := retireOutcome{Closed: rec.Closed, Order: order.State, Stops: len(r.stops.snapshot())}
	for _, e := range auditEntries(r.adminFixture) {
		if e.Type == events.TypeOrderRetired {
			out.Audits = append(out.Audits, e.Message+"|"+e.User+"|"+e.OrderID+"|"+e.SandboxID)
		}
	}
	n, err := r.rdb.Exists(bg, "acct:retint:o-1").Result()
	if err != nil {
		t.Fatal(err)
	}
	out.Intent = n != 0
	ws, err := r.ledger.QueuedWindows(bg, 0, time.Now().Unix()+7200)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.Closed {
			out.Closing++
		}
	}
	return out
}

func (o retireOutcome) untouched() bool {
	return !o.Closed && o.Order == "created" && o.Stops == 0 && len(o.Audits) == 0 && !o.Intent && o.Closing == 0
}

func (r *retireRun) finished(o retireOutcome, reason string) error {
	wallet := crypto.PubkeyToAddress(r.adminKey.PublicKey).Hex()
	switch {
	case !o.Closed || o.Order != "closed" || o.Closing != 1:
		return errors.New("the order is not closed exactly once")
	case o.Intent:
		return errors.New("the intent is left behind")
	case len(o.Audits) != 1:
		return errors.New("the audit log must hold exactly one entry")
	case !strings.HasPrefix(o.Audits[0], reason) || !strings.Contains(strings.ToLower(o.Audits[0]), strings.ToLower("|"+wallet+"|o-1|sb-1")):
		return errors.New("the audit entry must carry the first request's reason and wallet")
	case r.situation.stops != strings.Contains(o.Audits[0], "a stop was queued"):
		return errors.New("the audit entry must say whether a stop was queued")
	case r.situation.stops != (o.Stops > 0):
		return errors.New("a stop is queued for a sandbox that may exist, and for no other")
	}
	return nil
}

func TestARetireWithOneFaultAnywhereClosesTheOrderOnceOrNotAtAll(t *testing.T) {
	for _, s := range retireSituations {
		steps := 0
		for _, kind := range []string{"none", "refused", "answer lost", "client gone"} {
			for step := min(steps, 1); step <= steps; step++ {
				r := newRetireRun(t, s)
				ctx, cancel := context.WithCancel(context.Background())
				fault := &storeFault{at: step, kind: kind, gone: cancel}
				r.rdb.AddHook(fault)
				w := r.retireWith(t, ctx, "o-1", s.force, "first reason")
				cancel()
				if kind == "none" {
					steps = fault.seen
					step = steps
				}
				fault.at = 0
				at := fmt.Sprintf("%s, %s at step %d %s, answered %d %s", s.name, kind, step, fault.name, w.Code, strings.TrimSpace(w.Body.String()))
				r.ticksAfterRestart(t)
				o := r.outcome(t)
				if !s.allowed {
					if !o.untouched() || w.Code == 200 {
						t.Errorf("%s: a refused retire must change nothing, got %+v", at, o)
					}
					continue
				}
				if o.untouched() {
					if w.Code == 200 || kind == "none" {
						t.Errorf("%s: nothing happened", at)
						continue
					}
					if again := r.retireWith(t, context.Background(), "o-1", s.force, "first reason"); again.Code != 200 {
						t.Errorf("%s: the repeat answers %d %s", at, again.Code, again.Body.String())
						continue
					}
					r.ticksAfterRestart(t)
					o = r.outcome(t)
				}
				if err := r.finished(o, "first reason"); err != nil {
					t.Errorf("%s: %v, got %+v", at, err, o)
				}
			}
		}
	}
}

func TestARetireWhoseClientLeavesDuringTheLookupChangesNothing(t *testing.T) {
	for _, force := range []bool{false, true} {
		r := newRetireRun(t, retireSituation{lookup: lookupOf{state: "started"}})
		ctx, cancel := context.WithCancel(context.Background())
		r.sampler.Lookup = lookupOf{gone: cancel}
		r.retireWith(t, ctx, "o-1", force, "wrong order typed")
		r.ticksAfterRestart(t)
		if o := r.outcome(t); !o.untouched() {
			t.Errorf("force %v: got %+v", force, o)
		}
	}
}

type heldLister struct {
	sandboxes        []daytona.Sandbox
	entered, release chan struct{}
	once             bool
}

func (l *heldLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	if !l.once {
		l.once = true
		close(l.entered)
		<-l.release
	}
	return l.sandboxes, nil
}

func TestAnUnforcedRetireDuringATickLeavesARunningSandboxAlone(t *testing.T) {
	for _, busy := range []bool{false, true} {
		r := newRetireRun(t, retireSituation{lookup: lookupOf{state: "started"}})
		lister := &heldLister{sandboxes: r.situation.listed(), entered: make(chan struct{}), release: make(chan struct{})}
		r.sampler = acctusage.NewSampler(r.ledger, lister, wallClockNow{}, zap.NewNop(), nil)
		r.sampler.Lookup = r.situation.lookup
		r.sampler.QueueStop = r.stops.queueStop
		r.h.Account.Retire = r.sampler.RetireOrder
		tick := make(chan error, 1)
		go func() { tick <- r.sampler.Tick(context.Background()) }()
		<-lister.entered
		want := 409
		if busy {
			r.sampler.RetireLockWait = 20 * time.Millisecond
			want = 503
		} else {
			time.AfterFunc(50*time.Millisecond, func() { close(lister.release) })
		}
		w := r.retireWith(t, context.Background(), "o-1", false, "wrong order typed")
		if w.Code != want {
			t.Errorf("busy %v: answered %d %s", busy, w.Code, w.Body.String())
		}
		if busy {
			close(lister.release)
		}
		if err := <-tick; err != nil {
			t.Fatal(err)
		}
		r.ticksAfterRestart(t)
		if o := r.outcome(t); !o.untouched() {
			t.Errorf("busy %v: got %+v", busy, o)
		}
	}
}
