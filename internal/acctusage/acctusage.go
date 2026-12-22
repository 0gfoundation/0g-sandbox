package acctusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
)

const (
	TickIntervalSeconds = 15

	ledgerKeyPrefix = "acct:ledger:"
	ledgerIndexKey  = "acct:ledger:idx"
	windowKeyPrefix = "acct:win:"
	windowIndexKey  = "acct:win:idx"
	windowQueueKey  = "acct:win:q"

	orderKeyPrefix = "acctorder:"

	deleteIntentKeyPrefix = "acct:delint:"
	handoverKeyPrefix     = "acct:hand:"
	asideKeyPrefix        = "acct:aside:"
	retireIntentKeyPrefix = "acct:retint:"

	orderLabel     = "0g-order"
	principalLabel = "0g-principal"
	keyLabel       = "0g-key"
	rateLabel      = "0g-rate"

	WindowHold = 6 * time.Hour

	TickInterval = 15 * time.Second

	WindowSeconds = 60

	closedOrderStopRetickSecs int64 = 300

	confirmationLookupBudget = 10

	missingConfirmAlertSecs int64 = 600

	missingRepeatAlertSecs int64 = 6 * 3600

	reappearanceGapSecs int64 = 5 * WindowSeconds
)

var (
	ErrOrderNotFound  = errors.New("acctusage: order not found")
	ErrOrderClosed    = errors.New("acctusage: order already closed")
	ErrWindowHandOver = errors.New("acctusage: the window was already handed to a report")
)

var addWindowScript = redis.NewScript(`
local mark = tonumber(redis.call('GET', KEYS[1]) or '0')
if tonumber(ARGV[1]) <= mark then return 0 end
redis.call('SET', KEYS[2], ARGV[2])
redis.call('ZADD', KEYS[3], ARGV[1], ARGV[3])
redis.call('ZADD', KEYS[4], ARGV[1], ARGV[3])
return 1`)

var handoverScript = redis.NewScript(`
local mark = tonumber(redis.call('GET', KEYS[1]) or '0')
local start = tonumber(ARGV[1])
if start < mark then return '' end
if start > mark then redis.call('SET', KEYS[1], ARGV[1]) end
return redis.call('GET', KEYS[2]) or ''`)

var asideRaiseScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v or tonumber(v) < tonumber(ARGV[1]) then
	redis.call('SET', KEYS[1], ARGV[1])
end
return redis.call('GET', KEYS[1])`)

var confirmationLookupTimeout = 3 * time.Second

type Clock interface {
	Now() time.Time
}

type SandboxLister interface {
	ListSandboxes(ctx context.Context) ([]daytona.Sandbox, error)
}

type SandboxGetter interface {
	GetSandbox(ctx context.Context, id string) (*daytona.Sandbox, error)
}

type Record struct {
	SandboxID string `json:"sandbox_id"`
	OrderID   string `json:"order_id"`
	AccountID string `json:"account_id"`
	Principal string `json:"principal_id"`
	KeyID     string `json:"key_id"`
	Rate      string `json:"rate"`
	CPU       int    `json:"cpu"`
	MemGB     int    `json:"mem_gb"`
	DiskGB    int    `json:"disk_gb"`
	CreatedAt int64  `json:"created_at"`

	LastSampleAt   int64 `json:"last_sample_at"`
	LastWindow     int64 `json:"last_window"`
	LastWindowOpen bool  `json:"last_window_open"`
	AckedWindow    int64 `json:"acked_window"`
	DeleteIntent   bool  `json:"delete_intent"`
	Closed         bool  `json:"closed"`
	MissingSince   int64 `json:"missing_since"`
	AbsentLast     int64 `json:"absent_last"`
	ClosedWindow   int64 `json:"closed_window"`
}

type Window struct {
	SandboxID string `json:"sandbox_id"`
	OrderID   string `json:"order_id"`
	AccountID string `json:"account_id"`
	CPU       int    `json:"cpu"`
	MemGB     int    `json:"mem_gb"`
	DiskGB    int    `json:"disk_gb"`
	Start     int64  `json:"start"`
	RunSecs   int    `json:"run_secs"`
	Present   bool   `json:"present"`
	Closed    bool   `json:"closed"`
}

type Ledger struct {
	rdb *redis.Client
}

func NewLedger(rdb *redis.Client) *Ledger { return &Ledger{rdb: rdb} }

func ledgerKey(sid string) string { return ledgerKeyPrefix + sid }

func (l *Ledger) HasRecord(ctx context.Context, sandboxID string) bool {
	n, err := l.rdb.Exists(ctx, ledgerKey(sandboxID)).Result()
	return err == nil && n == 1
}

func (l *Ledger) Create(ctx context.Context, rec Record) error {
	if rec.SandboxID == "" {
		return fmt.Errorf("sandbox id required")
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	pipe := l.rdb.Pipeline()
	pipe.SetNX(ctx, ledgerKey(rec.SandboxID), b, 0)
	pipe.ZAdd(ctx, ledgerIndexKey, redis.Z{Score: float64(rec.CreatedAt), Member: rec.SandboxID})
	_, err = pipe.Exec(ctx)
	return err
}

func (l *Ledger) CreateWithRetry(ctx context.Context, rec Record, attempts int, backoff time.Duration) error {
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err = l.Create(ctx, rec); err == nil {
			return nil
		}
	}
	return err
}

func (l *Ledger) Get(ctx context.Context, sandboxID string) (*Record, error) {
	b, err := l.rdb.Get(ctx, ledgerKey(sandboxID)).Bytes()
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, err
	}
	if acked, aerr := l.rdb.Get(ctx, ackedKeyPrefix+sandboxID).Int64(); aerr == nil && acked > rec.AckedWindow {
		rec.AckedWindow = acked
	}
	return &rec, nil
}

func (l *Ledger) Save(ctx context.Context, rec *Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return l.rdb.Set(ctx, ledgerKey(rec.SandboxID), b, 0).Err()
}

func (l *Ledger) Records(ctx context.Context) ([]*Record, error) {
	ids, err := l.rdb.ZRange(ctx, ledgerIndexKey, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	recs := make([]*Record, 0, len(ids))
	for _, id := range ids {
		rec, err := l.Get(ctx, id)
		if err != nil {
			continue
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

type orderKeyRecord struct {
	OrderID   string `json:"order_id"`
	SandboxID string `json:"sandbox_id"`
	State     string `json:"state"`
	ClosedAt  int64  `json:"closed_at"`
}

func (l *Ledger) GetOrderState(ctx context.Context, orderID string) (orderKeyRecord, bool) {
	rec, ok, _ := l.OrderState(ctx, orderID)
	return rec, ok
}

func (l *Ledger) OrderState(ctx context.Context, orderID string) (orderKeyRecord, bool, error) {
	b, err := l.rdb.Get(ctx, orderKeyPrefix+orderID).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return orderKeyRecord{}, false, nil
		}
		return orderKeyRecord{}, false, err
	}
	var rec orderKeyRecord
	if json.Unmarshal(b, &rec) != nil {
		return orderKeyRecord{State: string(b)}, true, nil
	}
	return rec, true, nil
}

func (l *Ledger) MarkDeleteIntent(ctx context.Context, sandboxID string) error {
	return l.rdb.Set(ctx, deleteIntentKeyPrefix+sandboxID, "1", 0).Err()
}

func (l *Ledger) HasDeleteIntent(ctx context.Context, sandboxID string) bool {
	n, err := l.rdb.Exists(ctx, deleteIntentKeyPrefix+sandboxID).Result()
	return err == nil && n == 1
}

func (l *Ledger) ClearDeleteIntent(ctx context.Context, sandboxID string) error {
	return l.rdb.Del(ctx, deleteIntentKeyPrefix+sandboxID).Err()
}

func (l *Ledger) SetOrderCreated(ctx context.Context, orderID, sandboxID string) error {
	b, err := json.Marshal(orderKeyRecord{OrderID: orderID, SandboxID: sandboxID, State: "created"})
	if err != nil {
		return err
	}
	return l.rdb.Set(ctx, orderKeyPrefix+orderID, b, 0).Err()
}

func (l *Ledger) SetOrderClosed(ctx context.Context, orderID, sandboxID string, closedAt int64) error {
	b, err := json.Marshal(orderKeyRecord{OrderID: orderID, SandboxID: sandboxID, State: "closed", ClosedAt: closedAt})
	if err != nil {
		return err
	}
	return l.rdb.Set(ctx, orderKeyPrefix+orderID, b, 30*24*time.Hour).Err()
}

func windowKey(sid string, start int64) string {
	return fmt.Sprintf("%s%s:%d", windowKeyPrefix, sid, start)
}

func (l *Ledger) AddWindow(ctx context.Context, w Window) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	member := fmt.Sprintf("%s:%d", w.SandboxID, w.Start)
	res, err := addWindowScript.Run(ctx, l.rdb,
		[]string{handoverKeyPrefix + w.SandboxID, windowKey(w.SandboxID, w.Start), windowIndexKey, windowQueueKey},
		w.Start, string(b), member).Int()
	if err != nil {
		return err
	}
	if res == 0 {
		return ErrWindowHandOver
	}
	return nil
}

func (l *Ledger) HandOverWindow(ctx context.Context, sandboxID string, start int64) ([]byte, bool, error) {
	res, err := handoverScript.Run(ctx, l.rdb, []string{handoverKeyPrefix + sandboxID, windowKey(sandboxID, start)}, start).Result()
	if err != nil {
		return nil, false, err
	}
	b, _ := res.(string)
	if b == "" {
		return nil, false, nil
	}
	return []byte(b), true, nil
}

func (l *Ledger) AsideWindow(ctx context.Context, sandboxID string, start int64) error {
	return asideRaiseScript.Run(ctx, l.rdb, []string{asideKeyPrefix + sandboxID}, start).Err()
}

func (l *Ledger) AsideMark(ctx context.Context, sandboxID string) (int64, error) {
	v, err := l.rdb.Get(ctx, asideKeyPrefix+sandboxID).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	return v, nil
}

func (l *Ledger) WindowQueued(ctx context.Context, sandboxID string, start int64) (bool, error) {
	member := fmt.Sprintf("%s:%d", sandboxID, start)
	if _, err := l.rdb.ZScore(ctx, windowQueueKey, member).Result(); err != nil {
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (l *Ledger) AckedMark(ctx context.Context, sandboxID string) (int64, error) {
	v, err := l.rdb.Get(ctx, ackedKeyPrefix+sandboxID).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	return v, nil
}

func (l *Ledger) Window(ctx context.Context, sandboxID string, start int64) (*Window, error) {
	b, err := l.rdb.Get(ctx, windowKey(sandboxID, start)).Bytes()
	if err != nil {
		return nil, err
	}
	var w Window
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, err
	}
	return &w, nil
}

func (l *Ledger) QueuedWindows(ctx context.Context, from, to int64) ([]Window, error) {
	members, err := l.rdb.ZRangeByScore(ctx, windowQueueKey, &redis.ZRangeBy{Min: fmt.Sprintf("%d", from), Max: fmt.Sprintf("%d", to)}).Result()
	if err != nil {
		return nil, err
	}
	windows := make([]Window, 0, len(members))
	for _, m := range members {
		parts := strings.Split(m, ":")
		if len(parts) != 2 {
			continue
		}
		var start int64
		fmt.Sscanf(parts[1], "%d", &start) //nolint:errcheck
		w, err := l.Window(ctx, parts[0], start)
		if err != nil {
			continue
		}
		windows = append(windows, *w)
	}
	return windows, nil
}

type Sampler struct {
	ledger         *Ledger
	lister         SandboxLister
	RetireLockWait time.Duration
	clock          Clock
	log            *zap.Logger
	alerter        alert.Alerter

	QueueStop func(ctx context.Context, sandboxID, reason string) error

	Lookup SandboxGetter

	OnWindowWritten func()

	closedOrderStops  map[string]int64
	closedOrderAlerts map[string]int64
	adoptionAlerts    map[string]int64

	lockCh         chan struct{}
	lockWaited     func()
	missingAlertAt map[string]int64
	lookupCursor   int
}

func NewSampler(ledger *Ledger, lister SandboxLister, clock Clock, log *zap.Logger, alerter alert.Alerter) *Sampler {
	if alerter == nil {
		alerter = alert.Nop{}
	}
	lockCh := make(chan struct{}, 1)
	lockCh <- struct{}{}
	return &Sampler{
		ledger: ledger, lister: lister, clock: clock, log: log, alerter: alerter,
		RetireLockWait:   DefaultRetireLockWait,
		closedOrderStops: map[string]int64{}, closedOrderAlerts: map[string]int64{},
		adoptionAlerts: map[string]int64{},
		missingAlertAt: map[string]int64{},
		lockCh:         lockCh,
	}
}

func (s *Sampler) Run(ctx context.Context) {
	ticker := time.NewTicker(TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Tick(ctx); err != nil {
				s.log.Error("acctusage: sample tick failed", zap.Error(err))
			}
		}
	}
}

func (s *Sampler) lock() {
	<-s.lockCh
}

func (s *Sampler) unlock() {
	s.lockCh <- struct{}{}
}

func (s *Sampler) lockFor(ctx context.Context) bool {
	select {
	case <-s.lockCh:
		return true
	default:
	}
	if s.lockWaited != nil {
		s.lockWaited()
	}
	wait := s.RetireLockWait
	if wait <= 0 {
		wait = DefaultRetireLockWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-s.lockCh:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *Sampler) Tick(ctx context.Context) error {
	s.lock()
	defer s.unlock()
	startAt := s.clock.Now()
	now := startAt.Unix()
	win := now - now%WindowSeconds
	sbs, err := s.lister.ListSandboxes(ctx)
	if err != nil {
		return err
	}
	present := make(map[string]daytona.Sandbox, len(sbs))
	raw := make(map[string]daytona.Sandbox, len(sbs))
	for _, sb := range sbs {
		raw[sb.ID] = sb
		if accountLabeled(sb) {
			present[sb.ID] = sb
		}
	}
	s.finishRetireIntents(ctx)
	recs, err := s.ledger.Records(ctx)
	if err != nil {
		return err
	}
	gone := s.confirmMissing(ctx, recs, raw)
	adopted := s.adoptOrphans(ctx, present, now)
	var gapAlerts []gapAlert
	for _, rec := range recs {
		now = s.clock.Now().Unix()
		win = now - now%WindowSeconds
		if _, ok := adopted[rec.SandboxID]; ok {
			continue
		}
		if rec.Closed {
			if order, ok := s.ledger.GetOrderState(ctx, rec.OrderID); !ok || order.State != "closed" {
				if err := s.closeOrder(ctx, rec, now); err != nil {
					s.log.Error("acctusage: resume the interrupted close", zap.String("order", rec.OrderID), zap.Error(err))
					continue
				}
			} else if s.ledger.HasDeleteIntent(ctx, rec.SandboxID) {
				if err := s.ledger.ClearDeleteIntent(ctx, rec.SandboxID); err != nil {
					s.log.Error("acctusage: resume the interrupted intent clear", zap.String("sandbox", rec.SandboxID), zap.Error(err))
				}
			}
			closedStart := rec.ClosedWindow
			if closedStart == 0 {
				closedStart = rec.LastWindow
			}
			aside, aerr := s.ledger.AsideMark(ctx, rec.SandboxID)
			if aerr != nil {
				s.log.Error("acctusage: read the aside mark", zap.String("sandbox", rec.SandboxID), zap.Error(aerr))
				continue
			}
			acked, kerr := s.ledger.AckedMark(ctx, rec.SandboxID)
			if kerr != nil {
				s.log.Error("acctusage: read the acked mark", zap.String("sandbox", rec.SandboxID), zap.Error(kerr))
				continue
			}
			if acked >= closedStart || aside >= closedStart {
				if rerr := s.ledger.RetireRecord(ctx, rec.SandboxID); rerr != nil {
					s.log.Error("acctusage: remove the finished record", zap.String("sandbox", rec.SandboxID), zap.Error(rerr))
				}
			} else {
				queued, qerr := s.ledger.WindowQueued(ctx, rec.SandboxID, closedStart)
				if qerr != nil {
					s.log.Error("acctusage: read the window queue", zap.String("sandbox", rec.SandboxID), zap.Error(qerr))
					continue
				}
				if !queued {
					w, werr := closedWindowAt(ctx, s.ledger, rec, closedStart)
					if werr != nil {
						s.log.Error("acctusage: read window before resuming", zap.String("sandbox", rec.SandboxID), zap.Error(werr))
						continue
					}
					w.Closed = true
					if _, rerr := s.ledger.Window(ctx, rec.SandboxID, closedStart); errors.Is(rerr, redis.Nil) {
						w.RunSecs = 0
						w.Present = false
					}
					if aerr := s.ledger.AddWindow(ctx, *w); aerr != nil {
						s.log.Error("acctusage: queue the closed window again", zap.String("sandbox", rec.SandboxID), zap.Error(aerr))
					}
				}
			}
			if sb, ok := raw[rec.SandboxID]; ok && strings.EqualFold(sb.State, "started") {
				if order, ok := s.ledger.GetOrderState(ctx, rec.OrderID); ok && order.State == "closed" {
					s.stopClosedOrder(ctx, rec.SandboxID, now)
				}
			}
			continue
		}
		if !rec.DeleteIntent && s.ledger.HasDeleteIntent(ctx, rec.SandboxID) {
			rec.DeleteIntent = true
		}
		if rec.DeleteIntent {
			s.closeWithIntent(ctx, rec, win, now)
			continue
		}
		sb, seen := raw[rec.SandboxID]
		if seen {
			missingRule := rec.MissingSince > 0 && (win-rec.MissingSince) > reappearanceGapSecs &&
				rec.AbsentLast-rec.MissingSince > reappearanceGapSecs
			if rec.MissingSince != 0 {
				rec.MissingSince = 0
				rec.AbsentLast = 0
				if err := s.ledger.Save(ctx, rec); err != nil {
					s.log.Error("acctusage: clear missing mark", zap.String("sandbox", rec.SandboxID), zap.Error(err))
				}
			}
			s.noteBack(rec.SandboxID)
			s.repairOrderKey(ctx, rec)
			started := strings.EqualFold(sb.State, "started")
			if rec.LastSampleAt > 0 {
				runningAcross := rec.LastWindowOpen && started
				gapSecs := win - rec.LastWindow
				if gapSecs > reappearanceGapSecs {
					windows := gapSecs/WindowSeconds - 1
					if missingRule {
						runningAcross = false
						s.log.Warn("acctusage: a sandbox reappeared after a missing-and-unconfirmed gap of more than five minutes; the gap is billed as not running", zap.String("sandbox", rec.SandboxID), zap.Int64("gap_secs", gapSecs), zap.Int64("windows", windows))
						gapAlerts = append(gapAlerts, gapAlert{
							kind:   alert.Kind("acctusage_reappearance_gap"),
							title:  "acctusage: a gap of more than five minutes was billed as not running: the sandbox was missing and unconfirmed through it",
							fields: map[string]any{"order": rec.OrderID, "sandbox": rec.SandboxID, "gap_secs": gapSecs, "rule": "missing_unconfirmed", "windows": windows},
						})
					} else {
						s.log.Warn("acctusage: windows were filled for a gap of more than five minutes and billed per contract section 5", zap.String("sandbox", rec.SandboxID), zap.Int64("gap_secs", gapSecs), zap.Int64("windows", windows))
						gapAlerts = append(gapAlerts, gapAlert{
							kind:   alert.Kind("acctusage_gap_filled"),
							title:  "acctusage: windows were filled for a gap of more than five minutes and billed per contract section 5",
							fields: map[string]any{"order": rec.OrderID, "sandbox": rec.SandboxID, "gap_secs": gapSecs, "rule": "contract_section_5", "windows": windows},
						})
					}
				}
				s.fillGapWindows(ctx, rec, rec.LastWindow, win, runningAcross, true)
			}
			if serr := s.recordSample(ctx, rec, win, started, now); serr != nil {
				s.log.Error("acctusage: the sample could not be written", zap.String("sandbox", rec.SandboxID), zap.Error(serr))
				return serr
			}
		} else if gone[rec.SandboxID] {
			if rec.LastSampleAt > 0 {
				s.fillGapWindows(ctx, rec, rec.LastWindow, win, false, false)
			}
			s.closeAtWindow(ctx, rec, win, now)
		} else {
			s.noteMissing(ctx, rec, now)
		}
	}
	finNow := s.clock.Now().Unix()
	s.flushGapAlerts(ctx, gapAlerts)
	return s.purge(ctx, finNow-int64(WindowHold.Seconds()))
}

type gapAlert struct {
	kind   alert.Kind
	title  string
	fields map[string]any
}

func (s *Sampler) flushGapAlerts(ctx context.Context, pending []gapAlert) {
	if len(pending) == 0 {
		return
	}
	byKind := map[alert.Kind][]gapAlert{}
	var kinds []alert.Kind
	for _, p := range pending {
		if _, ok := byKind[p.kind]; !ok {
			kinds = append(kinds, p.kind)
		}
		byKind[p.kind] = append(byKind[p.kind], p)
	}
	for _, kind := range kinds {
		items := byKind[kind]
		if len(items) == 1 {
			s.alerter.Notify(ctx, kind, alert.SeverityWarning, items[0].title, items[0].fields)
			continue
		}
		orders := make([]string, 0, 10)
		windows := int64(0)
		for _, it := range items {
			windows += it.fields["windows"].(int64)
			if len(orders) < 10 {
				orders = append(orders, it.fields["order"].(string))
			}
		}
		s.alerter.Notify(ctx, kind, alert.SeverityWarning, items[0].title,
			map[string]any{"count": len(items), "order": orders[0], "orders": orders, "rule": items[0].fields["rule"], "windows": windows})
	}
}

func (s *Sampler) adoptOrphans(ctx context.Context, present map[string]daytona.Sandbox, now int64) map[string]bool {
	recs, err := s.ledger.Records(ctx)
	if err != nil {
		s.log.Error("acctusage: adoption could not read the ledger", zap.Error(err))
		return nil
	}
	known := make(map[string]bool, len(recs))
	for _, rec := range recs {
		known[rec.SandboxID] = true
	}
	adopted := map[string]bool{}
	for id, sb := range present {
		if known[id] {
			continue
		}
		orderID := sb.Labels[orderLabel]
		owner := sb.Labels["daytona-owner"]
		accountID := strings.TrimPrefix(owner, "acct:")
		if orderID == "" || !strings.HasPrefix(owner, "acct:") || accountID == "" || !validRateLabel(sb.Labels[rateLabel]) {
			if last, ok := s.adoptionAlerts[id]; !ok || now-last >= 3600 {
				s.adoptionAlerts[id] = now
				s.log.Error("acctusage: adoption failed: sandbox with broken labels", zap.String("sandbox", id))
				s.alerter.Notify(ctx, alert.Kind("acctusage_adoption_failed"), alert.SeverityCritical,
					"acctusage: account sandbox without a ledger record could not be adopted", map[string]any{"sandbox": id})
			}
			continue
		}
		if order, ok := s.ledger.GetOrderState(ctx, orderID); ok {
			if order.State == "closed" {
				closedAt := order.ClosedAt
				started := strings.EqualFold(sb.State, "started")
				if started {
					s.stopClosedOrder(ctx, id, now)
				}
				if _, ok := s.closedOrderAlerts[id]; !ok {
					if closedAt == 0 || now-closedAt > 600 {
						s.closedOrderAlerts[id] = now
						s.log.Error("acctusage: a closed order's sandbox is still listed", zap.String("sandbox", id), zap.String("order", orderID))
						s.alerter.Notify(ctx, alert.Kind("acctusage_closed_order_listed"), alert.SeverityCritical,
							"acctusage: a closed order's sandbox is still listed ten minutes after closing", map[string]any{"sandbox": id, "order": orderID})
					}
				}
				continue
			}
			if order.State == "inflight" {
				continue
			}
		}
		rec := Record{
			SandboxID: id, OrderID: orderID,
			AccountID: accountID,
			Principal: sb.Labels[principalLabel], KeyID: sb.Labels[keyLabel], Rate: sb.Labels[rateLabel],
			CPU: sb.CPU, MemGB: sb.Memory, DiskGB: sb.Disk, CreatedAt: now,
		}
		if err := s.ledger.Create(ctx, rec); err != nil {
			s.log.Error("acctusage: adoption could not write the record", zap.String("sandbox", id), zap.Error(err))
			continue
		}
		s.log.Error("acctusage: adopted account sandbox with no ledger record", zap.String("sandbox", id), zap.String("order", orderID))
		if err := s.ledger.SetOrderCreated(ctx, orderID, id); err != nil {
			s.log.Error("acctusage: adoption could not set the order key", zap.String("order", orderID), zap.Error(err))
		}
		writeAt := s.clock.Now().Unix()
		writeWin := writeAt - writeAt%WindowSeconds
		if serr := s.recordSample(ctx, &rec, writeWin, strings.EqualFold(sb.State, "started"), writeAt); serr != nil {
			s.log.Error("acctusage: the adopted sample could not be written", zap.String("sandbox", id), zap.Error(serr))
		}
		adopted[id] = true
	}
	return adopted
}

func (s *Sampler) repairOrderKey(ctx context.Context, rec *Record) {
	if order, ok := s.ledger.GetOrderState(ctx, rec.OrderID); !ok || order.State == "inflight" {
		if err := s.ledger.SetOrderCreated(ctx, rec.OrderID, rec.SandboxID); err != nil {
			s.log.Error("acctusage: repair the created order key", zap.String("order", rec.OrderID), zap.Error(err))
		}
	}
}

func (s *Sampler) stopClosedOrder(ctx context.Context, sandboxID string, now int64) {
	if last, ok := s.closedOrderStops[sandboxID]; ok && now-last < closedOrderStopRetickSecs {
		return
	}
	if s.QueueStop == nil {
		return
	}
	s.closedOrderStops[sandboxID] = now
	if err := s.QueueStop(ctx, sandboxID, "order_closed"); err != nil {
		s.log.Error("acctusage: stop of a closed order's sandbox", zap.String("sandbox", sandboxID), zap.Error(err))
	}
}

func (s *Sampler) confirmMissing(ctx context.Context, recs []*Record, present map[string]daytona.Sandbox) map[string]bool {
	if s.Lookup == nil {
		return nil
	}
	var missing []string
	for _, rec := range recs {
		if rec.Closed || rec.DeleteIntent || s.ledger.HasDeleteIntent(ctx, rec.SandboxID) {
			continue
		}
		if _, ok := present[rec.SandboxID]; !ok {
			missing = append(missing, rec.SandboxID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	n := confirmationLookupBudget
	if n > len(missing) {
		n = len(missing)
	}
	start := s.lookupCursor % len(missing)
	chosen := make([]string, 0, n)
	for i := 0; i < n; i++ {
		chosen = append(chosen, missing[(start+i)%len(missing)])
	}
	s.lookupCursor = (start + n) % len(missing)

	gone := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range chosen {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			lctx, cancel := context.WithTimeout(ctx, confirmationLookupTimeout)
			defer cancel()
			sb, err := s.Lookup.GetSandbox(lctx, id)
			if err != nil && errors.Is(err, daytona.ErrNotFound) || err == nil && sb != nil && sb.ID != id {
				mu.Lock()
				gone[id] = true
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	return gone
}

func (s *Sampler) noteBack(sandboxID string) {
	delete(s.missingAlertAt, sandboxID)
}

func (s *Sampler) noteMissing(ctx context.Context, rec *Record, now int64) {
	if rec.MissingSince == 0 {
		rec.MissingSince = now
	}
	rec.AbsentLast = now
	if err := s.ledger.Save(ctx, rec); err != nil {
		s.log.Error("acctusage: mark missing", zap.String("sandbox", rec.SandboxID), zap.Error(err))
	}
	last, alerted := s.missingAlertAt[rec.SandboxID]
	if now-rec.MissingSince >= missingConfirmAlertSecs && (!alerted || now-last >= missingRepeatAlertSecs) {
		s.missingAlertAt[rec.SandboxID] = now
		s.log.Error("acctusage: an account sandbox is missing from the list and unconfirmed",
			zap.String("order", rec.OrderID), zap.String("sandbox", rec.SandboxID),
			zap.Int64("missing_secs", now-rec.MissingSince))
		s.alerter.Notify(ctx, alert.Kind("acctusage_missing_unconfirmed"), alert.SeverityCritical,
			fmt.Sprintf("acctusage: order %s: sandbox %s has been missing from the list for %s without a confirmed close",
				rec.OrderID, rec.SandboxID, time.Duration(now-rec.MissingSince)*time.Second),
			map[string]any{"order": rec.OrderID, "sandbox": rec.SandboxID, "missing_secs": now - rec.MissingSince})
	}
}

func validRateLabel(v string) bool {
	parts := strings.Split(v, ":")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			return false
		}
	}
	return true
}

func (s *Sampler) recordSample(ctx context.Context, rec *Record, win int64, started bool, now int64) error {
	if win <= rec.AckedWindow {
		win = rec.AckedWindow + WindowSeconds
	}
	w, err := s.ledger.Window(ctx, rec.SandboxID, win)
	if err != nil && !errors.Is(err, redis.Nil) {
		s.log.Error("acctusage: read window before sample", zap.String("sandbox", rec.SandboxID), zap.Error(err))
		return err
	}
	if w == nil {
		w = &Window{
			SandboxID: rec.SandboxID, OrderID: rec.OrderID, AccountID: rec.AccountID,
			CPU: rec.CPU, MemGB: rec.MemGB, DiskGB: rec.DiskGB, Start: win,
		}
	}
	if started {
		w.RunSecs += TickIntervalSeconds
		if w.RunSecs > WindowSeconds {
			w.RunSecs = WindowSeconds
		}
	}
	w.Present = true
	if err := s.ledger.AddWindow(ctx, *w); err != nil {
		if !errors.Is(err, ErrWindowHandOver) {
			s.log.Error("acctusage: write window", zap.String("sandbox", rec.SandboxID), zap.Error(err))
			return err
		}
	} else if s.OnWindowWritten != nil {
		s.OnWindowWritten()
	}
	rec.LastWindow = win
	rec.LastSampleAt = now
	rec.LastWindowOpen = started
	if err := s.ledger.Save(ctx, rec); err != nil {
		s.log.Error("acctusage: save record", zap.String("sandbox", rec.SandboxID), zap.Error(err))
		return err
	}
	return nil
}

func (s *Sampler) forgetState(sandboxID string) {
	delete(s.missingAlertAt, sandboxID)
	delete(s.closedOrderStops, sandboxID)
}

func (s *Sampler) closeWithIntent(ctx context.Context, rec *Record, win, now int64) {
	s.forgetState(rec.SandboxID)
	start := rec.LastWindow
	if rec.LastSampleAt == 0 || start <= rec.AckedWindow {
		start = win
	}
	if err := s.closeRecord(ctx, rec, start, now); err != nil {
		s.log.Error("acctusage: close on delete intent", zap.String("sandbox", rec.SandboxID), zap.Error(err))
	}
}

func closedWindowAt(ctx context.Context, ledger *Ledger, rec *Record, start int64) (*Window, error) {
	w, err := ledger.Window(ctx, rec.SandboxID, start)
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	if w == nil {
		w = &Window{
			SandboxID: rec.SandboxID, OrderID: rec.OrderID, AccountID: rec.AccountID,
			CPU: rec.CPU, MemGB: rec.MemGB, DiskGB: rec.DiskGB, Start: start,
		}
	}
	return w, nil
}

func (s *Sampler) closeRecord(ctx context.Context, rec *Record, start, now int64) error {
	w, err := closedWindowAt(ctx, s.ledger, rec, start)
	if err != nil {
		s.log.Error("acctusage: read window before close", zap.String("sandbox", rec.SandboxID), zap.Error(err))
		return err
	}
	w.Closed = true
	if aerr := s.ledger.AddWindow(ctx, *w); aerr != nil {
		if !errors.Is(aerr, ErrWindowHandOver) {
			s.log.Error("acctusage: close window", zap.String("sandbox", rec.SandboxID), zap.Error(aerr))
			return aerr
		}
		next := start + WindowSeconds
		if cur := now - now%WindowSeconds; next < cur {
			next = cur
		}
		w2, werr := closedWindowAt(ctx, s.ledger, rec, next)
		if werr != nil {
			s.log.Error("acctusage: read window before close", zap.String("sandbox", rec.SandboxID), zap.Error(werr))
			return werr
		}
		w2.Closed = true
		if _, rerr := s.ledger.Window(ctx, rec.SandboxID, next); errors.Is(rerr, redis.Nil) {
			w2.RunSecs = 0
			w2.Present = false
		}
		if aerr := s.ledger.AddWindow(ctx, *w2); aerr != nil {
			s.log.Error("acctusage: close the following window", zap.String("sandbox", rec.SandboxID), zap.Error(aerr))
			return aerr
		}
		start = next
	}
	rec.Closed = true
	rec.ClosedWindow = start
	if err := s.ledger.Save(ctx, rec); err != nil {
		s.log.Error("acctusage: close record", zap.String("sandbox", rec.SandboxID), zap.Error(err))
		return err
	}
	return s.closeOrder(ctx, rec, now)
}

func (s *Sampler) closeOrder(ctx context.Context, rec *Record, now int64) error {
	if err := s.ledger.SetOrderClosed(ctx, rec.OrderID, rec.SandboxID, now); err != nil {
		s.log.Error("acctusage: close order key", zap.String("order", rec.OrderID), zap.Error(err))
		return err
	}
	if err := s.ledger.ClearDeleteIntent(ctx, rec.SandboxID); err != nil {
		s.log.Error("acctusage: clear delete intent", zap.String("sandbox", rec.SandboxID), zap.Error(err))
		return err
	}
	return nil
}

type OrderView struct {
	OrderID      string `json:"order_id"`
	SandboxID    string `json:"sandbox_id"`
	AccountID    string `json:"account_id"`
	State        string `json:"state"`
	LastSampleAt int64  `json:"last_sample_at"`
	MissingSince int64  `json:"missing_since"`
	Closed       bool   `json:"closed"`
}

type RetireIntent struct {
	OrderID string `json:"order_id"`
	Reason  string `json:"reason"`
	Wallet  string `json:"wallet"`
	Force   bool   `json:"force"`
	Time    int64  `json:"time"`
}

func (l *Ledger) StoreRetireIntent(ctx context.Context, in RetireIntent) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return l.rdb.Set(ctx, retireIntentKeyPrefix+in.OrderID, b, 0).Err()
}

func (l *Ledger) GetRetireIntent(ctx context.Context, orderID string) (*RetireIntent, error) {
	b, err := l.rdb.Get(ctx, retireIntentKeyPrefix+orderID).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	var in RetireIntent
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

func (l *Ledger) ClearRetireIntent(ctx context.Context, orderID string) error {
	return l.rdb.Del(ctx, retireIntentKeyPrefix+orderID).Err()
}

func (l *Ledger) ListRetireIntentOrders(ctx context.Context) ([]string, error) {
	var cursor uint64
	var out []string
	for {
		keys, next, err := l.rdb.Scan(ctx, cursor, retireIntentKeyPrefix+"*", 100).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			out = append(out, strings.TrimPrefix(k, retireIntentKeyPrefix))
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	return out, nil
}

func (l *Ledger) PushAudit(ctx context.Context, e events.Event) error {
	return events.Push(ctx, l.rdb, e)
}

type RetireResult struct {
	Record     *Record
	StopQueued bool
}

type SandboxExistsError struct{ State string }

func (e *SandboxExistsError) Error() string { return "acctusage: sandbox exists" }

var ErrLookupUnavailable = errors.New("acctusage: sandbox lookup unavailable")

var ErrLockBusy = errors.New("acctusage: the sampler is busy")

const DefaultRetireLockWait = 20 * time.Second

func (s *Sampler) RetireOrder(ctx context.Context, orderID, reason string, force bool) (*RetireResult, error) {
	if !s.lockFor(ctx) {
		return nil, ErrLockBusy
	}
	defer s.unlock()
	recs, err := s.ledger.Records(ctx)
	if err != nil {
		return nil, err
	}
	var rec *Record
	for _, r := range recs {
		if r.OrderID == orderID {
			rec = r
			break
		}
	}
	if rec == nil {
		return nil, ErrOrderNotFound
	}
	intent, ierr := s.ledger.GetRetireIntent(ctx, orderID)
	if ierr != nil {
		s.log.Error("acctusage: the retire intent could not be read", zap.String("order", orderID), zap.Error(ierr))
	}
	if intent != nil {
		reason = intent.Reason
		force = intent.Force
	}
	now := s.clock.Now().Unix()
	if rec.Closed {
		if order, ok := s.ledger.GetOrderState(ctx, rec.OrderID); ok && order.State == "closed" &&
			!s.ledger.HasDeleteIntent(ctx, rec.SandboxID) && intent == nil {
			return nil, ErrOrderClosed
		}
		s.forgetState(rec.SandboxID)
		if err := s.closeOrder(ctx, rec, now); err != nil {
			s.log.Error("acctusage: retire could not finish the interrupted close", zap.String("order", orderID), zap.Error(err))
			return nil, err
		}
		s.reportRetireOutcome(ctx, intent, orderID, reason, rec, false, false)
		return &RetireResult{Record: rec}, nil
	}
	if s.Lookup == nil {
		return nil, ErrLookupUnavailable
	}
	sb, lerr := s.Lookup.GetSandbox(ctx, rec.SandboxID)
	lookupFailed := lerr != nil && !errors.Is(lerr, daytona.ErrNotFound)
	if lookupFailed && !force {
		return nil, ErrLookupUnavailable
	}
	now = s.clock.Now().Unix()
	if sb != nil {
		if sb.ID != rec.SandboxID || strings.EqualFold(sb.State, "destroyed") {
			sb = nil
		}
	}
	win := now - now%WindowSeconds
	if win <= rec.AckedWindow {
		win = rec.AckedWindow + WindowSeconds
	}
	stopQueued := false
	if sb != nil || lookupFailed {
		if !force {
			if sb != nil {
				return nil, &SandboxExistsError{State: sb.State}
			}
			return nil, ErrLookupUnavailable
		}
		if s.QueueStop != nil {
			if qerr := s.QueueStop(ctx, rec.SandboxID, "order_closed"); qerr != nil {
				return nil, qerr
			}
			stopQueued = true
		}
		if lookupFailed {
			win += WindowSeconds
		}
	}
	s.forgetState(rec.SandboxID)
	if cerr := s.closeRecord(ctx, rec, win, now); cerr != nil {
		s.log.Error("acctusage: retire could not close the order", zap.String("order", orderID), zap.Error(cerr))
		return nil, cerr
	}
	s.reportRetireOutcome(ctx, intent, orderID, reason, rec, force, stopQueued)
	return &RetireResult{Record: rec, StopQueued: stopQueued}, nil
}

func (s *Sampler) reportRetireOutcome(ctx context.Context, intent *RetireIntent, orderID, reason string, rec *Record, force, stopQueued bool) {
	if intent != nil {
		if err := s.auditRetireIntent(ctx, intent, rec, stopQueued); err != nil {
			return
		}
		if err := s.ledger.ClearRetireIntent(ctx, orderID); err != nil {
			s.log.Error("acctusage: the retire intent could not be cleared", zap.String("order", orderID), zap.Error(err))
		}
		return
	}
	s.notifyRetired(ctx, orderID, reason, rec, force, stopQueued)
}

func (s *Sampler) notifyRetired(ctx context.Context, orderID, reason string, rec *Record, force, stopQueued bool) {
	s.log.Warn("acctusage: an operator retired a stuck account order",
		zap.String("order", orderID), zap.String("sandbox", rec.SandboxID), zap.String("reason", reason),
		zap.Bool("forced", force), zap.Bool("stop_queued", stopQueued))
	s.alerter.Notify(ctx, alert.Kind("acctusage_order_retired"), alert.SeverityWarning,
		"acctusage: an operator retired a stuck account order",
		map[string]any{"order": orderID, "sandbox": rec.SandboxID, "reason": reason,
			"forced": force, "stop_queued": stopQueued})
}

func (s *Sampler) auditRetireIntent(ctx context.Context, in *RetireIntent, rec *Record, stopQueued bool) error {
	reason := in.Reason
	if stopQueued {
		reason += "; forced retire: a stop was queued for the sandbox"
	}
	s.log.Warn("acctusage: finishing a retire from its intent",
		zap.String("order", in.OrderID), zap.String("sandbox", rec.SandboxID), zap.String("reason", in.Reason),
		zap.Bool("forced", in.Force), zap.Bool("stop_queued", stopQueued))
	s.alerter.Notify(ctx, alert.Kind("acctusage_order_retired"), alert.SeverityWarning,
		"acctusage: an operator retired a stuck account order",
		map[string]any{"order": in.OrderID, "sandbox": rec.SandboxID, "reason": in.Reason,
			"wallet": in.Wallet, "forced": in.Force, "stop_queued": stopQueued})
	if err := s.ledger.PushAudit(ctx, events.Event{
		Type: events.TypeOrderRetired, Message: reason,
		SandboxID: rec.SandboxID, User: in.Wallet, OrderID: in.OrderID,
	}); err != nil {
		s.log.Error("acctusage: the retire audit entry could not be written", zap.String("order", in.OrderID), zap.Error(err))
		return err
	}
	return nil
}

func (s *Sampler) finishRetireIntents(ctx context.Context) {
	orders, err := s.ledger.ListRetireIntentOrders(ctx)
	if err != nil {
		s.log.Error("acctusage: the retire intents could not be listed", zap.Error(err))
		return
	}
	for _, orderID := range orders {
		in, err := s.ledger.GetRetireIntent(ctx, orderID)
		if err != nil || in == nil {
			continue
		}
		recs, err := s.ledger.Records(ctx)
		if err != nil {
			s.log.Error("acctusage: the records could not be listed for a retire intent", zap.String("order", orderID), zap.Error(err))
			continue
		}
		var rec *Record
		for _, r := range recs {
			if r.OrderID == orderID {
				rec = r
				break
			}
		}
		if rec == nil {
			if err := s.ledger.ClearRetireIntent(ctx, orderID); err != nil {
				s.log.Error("acctusage: the retire intent could not be cleared", zap.String("order", orderID), zap.Error(err))
			}
			continue
		}
		stopQueued := false
		if !rec.Closed {
			if in.Force && s.QueueStop != nil {
				if err := s.QueueStop(ctx, rec.SandboxID, "order_closed"); err != nil {
					s.log.Error("acctusage: the forced stop of a retire intent", zap.String("sandbox", rec.SandboxID), zap.Error(err))
					continue
				}
				stopQueued = true
			}
			now := s.clock.Now().Unix()
			win := now - now%WindowSeconds
			if win <= rec.AckedWindow {
				win = rec.AckedWindow + WindowSeconds
			}
			s.forgetState(rec.SandboxID)
			if cerr := s.closeRecord(ctx, rec, win, now); cerr != nil {
				s.log.Error("acctusage: a retire intent's close", zap.String("order", orderID), zap.Error(cerr))
				continue
			}
		}
		if err := s.auditRetireIntent(ctx, in, rec, stopQueued); err != nil {
			continue
		}
		if err := s.ledger.ClearRetireIntent(ctx, orderID); err != nil {
			s.log.Error("acctusage: the retire intent could not be cleared", zap.String("order", orderID), zap.Error(err))
		}
	}
}

func accountLabeled(sb daytona.Sandbox) bool {
	return sb.Labels["0g-billing"] == "account" || strings.HasPrefix(sb.Labels["daytona-owner"], "acct:")
}

func (s *Sampler) Orders(ctx context.Context) ([]OrderView, bool, error) {
	recs, err := s.ledger.Records(ctx)
	if err != nil {
		return nil, false, err
	}
	truncated := len(recs) > 500
	if truncated {
		recs = recs[len(recs)-500:]
	}
	views := make([]OrderView, 0, len(recs))
	for i := len(recs) - 1; i >= 0; i-- {
		rec := recs[i]
		state := "unknown"
		if order, ok := s.ledger.GetOrderState(ctx, rec.OrderID); ok && order.State != "" {
			state = order.State
		}
		views = append(views, OrderView{
			OrderID: rec.OrderID, SandboxID: rec.SandboxID, AccountID: rec.AccountID,
			State: state, LastSampleAt: rec.LastSampleAt, Closed: rec.Closed,
			MissingSince: rec.MissingSince,
		})
	}
	return views, truncated, nil
}

func (s *Sampler) closeAtWindow(ctx context.Context, rec *Record, win, now int64) {
	s.forgetState(rec.SandboxID)
	if win <= rec.AckedWindow {
		return
	}
	if err := s.closeRecord(ctx, rec, win, now); err != nil {
		s.log.Error("acctusage: close at window", zap.String("sandbox", rec.SandboxID), zap.Error(err))
	}
}

func (s *Sampler) fillGapWindows(ctx context.Context, rec *Record, fromWin, toWin int64, runningAcross bool, presentAfter bool) {
	for w := fromWin + WindowSeconds; w < toWin; w += WindowSeconds {
		if w <= rec.AckedWindow {
			continue
		}
		gap := Window{
			SandboxID: rec.SandboxID, OrderID: rec.OrderID, AccountID: rec.AccountID,
			CPU: rec.CPU, MemGB: rec.MemGB, DiskGB: rec.DiskGB, Start: w,
			Present: presentAfter,
		}
		if runningAcross {
			gap.RunSecs = WindowSeconds
		}
		if err := s.ledger.AddWindow(ctx, gap); err != nil {
			s.log.Error("acctusage: gap window", zap.String("sandbox", rec.SandboxID), zap.Int64("window", w), zap.Error(err))
		}
	}
}

func (s *Sampler) purge(ctx context.Context, cutoff int64) error {
	queue, err := s.ledger.rdb.ZRangeByScore(ctx, windowQueueKey, &redis.ZRangeBy{Min: "-inf", Max: fmt.Sprintf("(%d", cutoff)}).Result()
	if err != nil {
		return err
	}
	aside, err := s.ledger.rdb.ZRangeByScore(ctx, windowIndexKey, &redis.ZRangeBy{Min: "-inf", Max: fmt.Sprintf("(%d", cutoff)}).Result()
	if err != nil {
		return err
	}
	if len(queue) == 0 && len(aside) == 0 {
		return nil
	}
	stillQueued := make(map[string]bool, len(queue))
	for _, m := range queue {
		stillQueued[m] = true
	}
	silent := map[string]bool{}
	for _, m := range aside {
		if !stillQueued[m] {
			silent[m] = true
		}
	}
	pipe := s.ledger.rdb.Pipeline()
	for _, m := range queue {
		parts := strings.Split(m, ":")
		if len(parts) != 2 {
			continue
		}
		if w, err := s.ledger.Window(ctx, parts[0], mustAtoi64(parts[1])); err == nil && w.Closed {
			pipe.Del(ctx, ledgerKey(parts[0]))
			pipe.Del(ctx, ackedKeyPrefix+parts[0])
			pipe.ZRem(ctx, ledgerIndexKey, parts[0])
			s.forgetState(parts[0])
		}
		pipe.Del(ctx, windowKey(parts[0], mustAtoi64(parts[1])))
		pipe.ZRem(ctx, windowIndexKey, m)
		pipe.ZRem(ctx, windowQueueKey, m)
	}
	for m := range silent {
		parts := strings.Split(m, ":")
		if len(parts) != 2 {
			continue
		}
		if w, err := s.ledger.Window(ctx, parts[0], mustAtoi64(parts[1])); err == nil && w.Closed {
			pipe.Del(ctx, ledgerKey(parts[0]))
			pipe.Del(ctx, ackedKeyPrefix+parts[0])
			pipe.ZRem(ctx, ledgerIndexKey, parts[0])
			s.forgetState(parts[0])
		}
		pipe.Del(ctx, windowKey(parts[0], mustAtoi64(parts[1])))
		pipe.ZRem(ctx, windowIndexKey, m)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	if len(queue) > 0 {
		s.log.Error("acctusage: unsent windows past the 6h hold were dropped", zap.Int("count", len(queue)))
		s.alerter.Notify(ctx, alert.Kind("acctusage_windows_dropped"), alert.SeverityCritical, "acctusage: unsent usage windows dropped after 6h hold", map[string]any{"count": len(queue)})
	}
	if len(silent) > 0 {
		s.log.Error("acctusage: set-aside windows past the 6h hold were dropped", zap.Int("count", len(silent)))
		s.alerter.Notify(ctx, alert.Kind("acctusage_windows_dropped"), alert.SeverityCritical, "acctusage: set-aside usage windows dropped after 6h hold", map[string]any{"count": len(silent)})
	}
	return nil
}

func mustAtoi64(s string) int64 {
	var v int64
	fmt.Sscanf(s, "%d", &v) //nolint:errcheck
	return v
}
