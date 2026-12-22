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

	errCorrupt = errors.New("acctusage: a stored value cannot be decoded")
)

const (
	closedOrderKeep   = 30 * 24 * time.Hour
	maxFailuresInARow = 3
)

var addWindowScript = redis.NewScript(`
local mark = tonumber(redis.call('GET', KEYS[1]) or '0')
local fresh = tonumber(ARGV[1]) > mark
if fresh then
	redis.call('SET', KEYS[2], ARGV[2])
	redis.call('ZADD', KEYS[3], ARGV[1], ARGV[3])
	redis.call('ZADD', KEYS[4], ARGV[1], ARGV[3])
end
if fresh or ARGV[5] == 'sample' then
	redis.call('SET', KEYS[5], ARGV[4])
end
return fresh and 1 or 0`)

var handoverScript = redis.NewScript(`
local mark = tonumber(redis.call('GET', KEYS[1]) or '0')
local start = tonumber(ARGV[1])
if start < mark then return '' end
if start > mark then redis.call('SET', KEYS[1], ARGV[1], 'EX', 604800) end
return redis.call('GET', KEYS[2]) or ''`)

var settleAsideScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v or tonumber(v) < tonumber(ARGV[1]) then
	redis.call('SET', KEYS[1], ARGV[1], 'EX', 604800)
end
redis.call('ZREM', KEYS[2], ARGV[2])
return 1`)

var settleAckScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v or tonumber(v) < tonumber(ARGV[1]) then
	redis.call('SET', KEYS[1], ARGV[1], 'EX', 604800)
end
redis.call('DEL', KEYS[2])
redis.call('ZREM', KEYS[3], ARGV[2])
redis.call('ZREM', KEYS[4], ARGV[2])
return 1`)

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
	CloseRestated  bool  `json:"close_restated"`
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

func (l *Ledger) HasRecord(ctx context.Context, sandboxID string) (bool, error) {
	n, err := l.rdb.Exists(ctx, ledgerKey(sandboxID)).Result()
	return n == 1, err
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
		return nil, fmt.Errorf("%w: %v", errCorrupt, err)
	}
	acked, err := l.AckedMark(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if acked > rec.AckedWindow {
		rec.AckedWindow = acked
	}
	return &rec, nil
}

func Absent(err error) bool {
	return errors.Is(err, redis.Nil) || errors.Is(err, errCorrupt)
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
		if Absent(err) {
			continue
		}
		if err != nil {
			return nil, err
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
	return l.rdb.Set(ctx, orderKeyPrefix+orderID, b, closedOrderKeep).Err()
}

func (l *Ledger) KeepClosedOrder(ctx context.Context, orderID string) error {
	return l.rdb.Expire(ctx, orderKeyPrefix+orderID, closedOrderKeep).Err()
}

func windowKey(sid string, start int64) string {
	return fmt.Sprintf("%s%s:%d", windowKeyPrefix, sid, start)
}

func windowMember(sid string, start int64) string {
	return fmt.Sprintf("%s:%d", sid, start)
}

func (l *Ledger) AddSample(ctx context.Context, w Window, rec *Record) error {
	return l.addWindow(ctx, w, rec, "sample")
}

func (l *Ledger) AddClose(ctx context.Context, w Window, rec *Record) error {
	return l.addWindow(ctx, w, rec, "close")
}

func (l *Ledger) addWindow(ctx context.Context, w Window, rec *Record, kind string) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	rb, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	res, err := addWindowScript.Run(ctx, l.rdb,
		[]string{handoverKeyPrefix + w.SandboxID, windowKey(w.SandboxID, w.Start), windowIndexKey, windowQueueKey, ledgerKey(w.SandboxID)},
		w.Start, string(b), windowMember(w.SandboxID, w.Start), string(rb), kind).Int()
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

func (l *Ledger) SettleAside(ctx context.Context, w Window) error {
	return settleAsideScript.Run(ctx, l.rdb, []string{asideKeyPrefix + w.SandboxID, windowQueueKey},
		w.Start, windowMember(w.SandboxID, w.Start)).Err()
}

func (l *Ledger) SettleAck(ctx context.Context, w Window) error {
	return settleAckScript.Run(ctx, l.rdb,
		[]string{ackedKeyPrefix + w.SandboxID, windowKey(w.SandboxID, w.Start), windowQueueKey, windowIndexKey},
		w.Start, windowMember(w.SandboxID, w.Start)).Err()
}

func (l *Ledger) AsideMark(ctx context.Context, sandboxID string) (int64, error) {
	v, err := l.rdb.Get(ctx, asideKeyPrefix+sandboxID).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	return v, nil
}

func (l *Ledger) WindowQueued(ctx context.Context, sandboxID string, start int64) (bool, error) {
	if _, err := l.rdb.ZScore(ctx, windowQueueKey, windowMember(sandboxID, start)).Result(); err != nil {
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
		return nil, fmt.Errorf("%w: %v", errCorrupt, err)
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
		if Absent(err) {
			continue
		}
		if err != nil {
			return nil, err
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
	now := s.clock.Now().Unix()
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
	var tickErr error
	failed := 0
	for _, rec := range recs {
		if failed >= maxFailuresInARow {
			break
		}
		if adopted[rec.SandboxID] {
			continue
		}
		if err := s.tickRecord(ctx, rec, raw, gone[rec.SandboxID], &gapAlerts); err != nil {
			s.log.Error("acctusage: a record could not be sampled; it is tried again on the next tick",
				zap.String("sandbox", rec.SandboxID), zap.String("order", rec.OrderID), zap.Error(err))
			tickErr = err
			failed++
			continue
		}
		failed = 0
	}
	finNow := s.clock.Now().Unix()
	s.flushGapAlerts(ctx, gapAlerts)
	for id, at := range s.closedOrderStops {
		if finNow-at >= closedOrderStopRetickSecs {
			delete(s.closedOrderStops, id)
		}
	}
	return errors.Join(tickErr, s.purge(ctx, finNow-int64(WindowHold.Seconds()), finNow))
}

func (s *Sampler) tickRecord(ctx context.Context, rec *Record, listed map[string]daytona.Sandbox, gone bool, gapAlerts *[]gapAlert) error {
	now := s.clock.Now().Unix()
	win := now - now%WindowSeconds
	sb, seen := listed[rec.SandboxID]
	if rec.Closed {
		return s.settleClosed(ctx, rec, sb.State, win, now)
	}
	if rec.DeleteIntent || s.ledger.HasDeleteIntent(ctx, rec.SandboxID) {
		rec.DeleteIntent = true
		return s.closeWithIntent(ctx, rec, win, now)
	}
	if seen {
		return s.sampleListed(ctx, rec, sb.State, win, now, gapAlerts)
	}
	if gone {
		if rec.LastSampleAt > 0 {
			if err := s.fillGapWindows(ctx, rec, win, false, false); err != nil {
				return err
			}
		}
		return s.closeAtWindow(ctx, rec, win, now)
	}
	return s.noteMissing(ctx, rec, now)
}

func (s *Sampler) sampleListed(ctx context.Context, rec *Record, state string, win, now int64, gapAlerts *[]gapAlert) error {
	missingRule := rec.MissingSince > 0 && (win-rec.MissingSince) > reappearanceGapSecs &&
		rec.AbsentLast-rec.MissingSince > reappearanceGapSecs
	s.noteBack(rec.SandboxID)
	s.repairOrderKey(ctx, rec)
	started := strings.EqualFold(state, "started")
	if rec.LastSampleAt > 0 {
		gapSecs := win - rec.LastWindow
		if err := s.fillGapWindows(ctx, rec, win, rec.LastWindowOpen && started && !missingRule, true); err != nil {
			return err
		}
		if gapSecs > reappearanceGapSecs {
			*gapAlerts = append(*gapAlerts, s.noteGap(rec, gapSecs, missingRule))
		}
	}
	rec.MissingSince = 0
	rec.AbsentLast = 0
	return s.recordSample(ctx, rec, win, started, now)
}

func (s *Sampler) noteGap(rec *Record, gapSecs int64, missingRule bool) gapAlert {
	g := gapAlert{
		kind:  alert.Kind("acctusage_gap_filled"),
		title: "acctusage: windows were filled for a gap of more than five minutes and billed per contract section 5",
	}
	rule := "contract_section_5"
	if missingRule {
		g.kind = alert.Kind("acctusage_reappearance_gap")
		g.title = "acctusage: a gap of more than five minutes was billed as not running: the sandbox was missing and unconfirmed through it"
		rule = "missing_unconfirmed"
	}
	windows := gapSecs/WindowSeconds - 1
	g.fields = map[string]any{"order": rec.OrderID, "sandbox": rec.SandboxID, "gap_secs": gapSecs, "rule": rule, "windows": windows}
	s.log.Warn(g.title, zap.String("sandbox", rec.SandboxID), zap.Int64("gap_secs", gapSecs), zap.Int64("windows", windows))
	return g
}

func (s *Sampler) settleClosed(ctx context.Context, rec *Record, state string, win, now int64) error {
	order, known, err := s.ledger.OrderState(ctx, rec.OrderID)
	if err != nil {
		return err
	}
	if !known || order.State != "closed" {
		if err := s.closeOrder(ctx, rec, now); err != nil {
			return err
		}
	} else if s.ledger.HasDeleteIntent(ctx, rec.SandboxID) {
		if err := s.ledger.ClearDeleteIntent(ctx, rec.SandboxID); err != nil {
			return err
		}
	}
	if err := s.deliverClose(ctx, rec, win); err != nil {
		return err
	}
	if strings.EqualFold(state, "started") {
		s.stopClosedOrder(ctx, rec.SandboxID, now)
	}
	return nil
}

func (s *Sampler) deliverClose(ctx context.Context, rec *Record, win int64) error {
	queued, err := s.ledger.WindowQueued(ctx, rec.SandboxID, rec.ClosedWindow)
	if err != nil || queued {
		return err
	}
	acked, err := s.ledger.AckedMark(ctx, rec.SandboxID)
	if err != nil {
		return err
	}
	aside, err := s.ledger.AsideMark(ctx, rec.SandboxID)
	if err != nil {
		return err
	}
	refused := aside >= rec.ClosedWindow
	if acked >= rec.ClosedWindow || refused && rec.CloseRestated {
		s.noteBack(rec.SandboxID)
		return s.ledger.RetireRecord(ctx, rec.SandboxID)
	}
	if refused {
		rec.CloseRestated = true
		return s.restateClose(ctx, rec, win)
	}
	err = s.putClose(ctx, rec)
	if errors.Is(err, ErrWindowHandOver) {
		return s.restateClose(ctx, rec, win)
	}
	return err
}

func (s *Sampler) restateClose(ctx context.Context, rec *Record, win int64) error {
	rec.ClosedWindow = max(rec.ClosedWindow+WindowSeconds, win)
	return s.putClose(ctx, rec)
}

func (s *Sampler) putClose(ctx context.Context, rec *Record) error {
	w, err := s.ledger.Window(ctx, rec.SandboxID, rec.ClosedWindow)
	if Absent(err) {
		w, err = &Window{
			SandboxID: rec.SandboxID, OrderID: rec.OrderID, AccountID: rec.AccountID,
			CPU: rec.CPU, MemGB: rec.MemGB, DiskGB: rec.DiskGB, Start: rec.ClosedWindow,
		}, nil
	}
	if err != nil {
		return err
	}
	w.Closed = true
	return s.ledger.AddClose(ctx, *w, rec)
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
		order, ok, oerr := s.ledger.OrderState(ctx, orderID)
		if oerr != nil {
			s.log.Error("acctusage: adoption could not read the order key", zap.String("order", orderID), zap.Error(oerr))
			continue
		}
		if ok {
			if order.State == "closed" {
				if err := s.ledger.KeepClosedOrder(ctx, orderID); err != nil {
					s.log.Error("acctusage: keep the closed order key", zap.String("order", orderID), zap.Error(err))
				}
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
	order, ok, err := s.ledger.OrderState(ctx, rec.OrderID)
	if err != nil {
		s.log.Error("acctusage: read the order key", zap.String("order", rec.OrderID), zap.Error(err))
		return
	}
	if !ok || order.State == "inflight" {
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

func (s *Sampler) noteMissing(ctx context.Context, rec *Record, now int64) error {
	if rec.MissingSince == 0 {
		rec.MissingSince = now
	}
	rec.AbsentLast = now
	saveErr := s.ledger.Save(ctx, rec)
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
	return saveErr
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
	if err != nil && !Absent(err) {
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
	rec.LastWindow = win
	rec.LastSampleAt = now
	rec.LastWindowOpen = started
	err = s.ledger.AddSample(ctx, *w, rec)
	if errors.Is(err, ErrWindowHandOver) {
		return nil
	}
	if err == nil && s.OnWindowWritten != nil {
		s.OnWindowWritten()
	}
	return err
}

func (s *Sampler) forgetState(sandboxID string) {
	delete(s.missingAlertAt, sandboxID)
	delete(s.closedOrderStops, sandboxID)
}

func (s *Sampler) closeWithIntent(ctx context.Context, rec *Record, win, now int64) error {
	s.forgetState(rec.SandboxID)
	start := rec.LastWindow
	if rec.LastSampleAt == 0 || start <= rec.AckedWindow {
		start = win
	}
	return s.closeRecord(ctx, rec, start, now)
}

func (s *Sampler) closeRecord(ctx context.Context, rec *Record, start, now int64) error {
	rec.Closed = true
	rec.ClosedWindow = start
	err := s.putClose(ctx, rec)
	if errors.Is(err, ErrWindowHandOver) {
		err = s.restateClose(ctx, rec, now-now%WindowSeconds)
	}
	if err != nil {
		return err
	}
	return s.closeOrder(ctx, rec, now)
}

func (s *Sampler) closeOrder(ctx context.Context, rec *Record, now int64) error {
	if err := s.ledger.SetOrderClosed(ctx, rec.OrderID, rec.SandboxID, now); err != nil {
		return err
	}
	return s.ledger.ClearDeleteIntent(ctx, rec.SandboxID)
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
		order, ok, oerr := s.ledger.OrderState(ctx, rec.OrderID)
		if oerr != nil {
			return nil, oerr
		}
		if ok && order.State == "closed" &&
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
		order, ok, oerr := s.ledger.OrderState(ctx, rec.OrderID)
		if oerr != nil {
			return nil, false, oerr
		}
		if ok && order.State != "" {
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

func (s *Sampler) closeAtWindow(ctx context.Context, rec *Record, win, now int64) error {
	s.forgetState(rec.SandboxID)
	if win <= rec.AckedWindow {
		return nil
	}
	return s.closeRecord(ctx, rec, win, now)
}

func (s *Sampler) fillGapWindows(ctx context.Context, rec *Record, toWin int64, runningAcross bool, presentAfter bool) error {
	for w := rec.LastWindow + WindowSeconds; w < toWin; w += WindowSeconds {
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
		rec.LastWindow = w
		if err := s.ledger.AddSample(ctx, gap, rec); err != nil && !errors.Is(err, ErrWindowHandOver) {
			return err
		}
	}
	return nil
}

func (s *Sampler) purge(ctx context.Context, cutoff, now int64) error {
	past := &redis.ZRangeBy{Min: "-inf", Max: fmt.Sprintf("(%d", cutoff)}
	queue, err := s.ledger.rdb.ZRangeByScore(ctx, windowQueueKey, past).Result()
	if err != nil {
		return err
	}
	held, err := s.ledger.rdb.ZRangeByScore(ctx, windowIndexKey, past).Result()
	if err != nil {
		return err
	}
	unsent := make(map[string]bool, len(queue))
	for _, m := range queue {
		unsent[m] = true
	}
	all := append([]string(nil), queue...)
	for _, m := range held {
		if !unsent[m] {
			all = append(all, m)
		}
	}
	if len(all) == 0 {
		return nil
	}
	pipe := s.ledger.rdb.TxPipeline()
	for _, m := range all {
		parts := strings.Split(m, ":")
		if len(parts) != 2 {
			continue
		}
		start := mustAtoi64(parts[1])
		if err := s.keepUndeliveredClose(ctx, parts[0], start, now-now%WindowSeconds); err != nil {
			return err
		}
		pipe.Del(ctx, windowKey(parts[0], start))
		pipe.ZRem(ctx, windowIndexKey, m)
		pipe.ZRem(ctx, windowQueueKey, m)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	s.reportDropped(ctx, len(queue), "acctusage: unsent windows past the 6h hold were dropped", "acctusage: unsent usage windows dropped after 6h hold")
	s.reportDropped(ctx, len(all)-len(queue), "acctusage: set-aside windows past the 6h hold were dropped", "acctusage: set-aside usage windows dropped after 6h hold")
	return nil
}

func (s *Sampler) keepUndeliveredClose(ctx context.Context, sandboxID string, start, win int64) error {
	rec, err := s.ledger.Get(ctx, sandboxID)
	if Absent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !rec.Closed || rec.ClosedWindow != start {
		return nil
	}
	return s.restateClose(ctx, rec, win)
}

func (s *Sampler) reportDropped(ctx context.Context, n int, line, title string) {
	if n == 0 {
		return
	}
	s.log.Error(line, zap.Int("count", n))
	s.alerter.Notify(ctx, alert.Kind("acctusage_windows_dropped"), alert.SeverityCritical, title, map[string]any{"count": n})
}

func mustAtoi64(s string) int64 {
	var v int64
	fmt.Sscanf(s, "%d", &v) //nolint:errcheck
	return v
}
