package acctusage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/billingmode"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"

	"github.com/redis/go-redis/v9"
)

const (
	lastReportOKKey       = "acct:report:last_ok"
	firstReporterStartKey = "acct:report:started_at"
	ackedKeyPrefix        = "acct:ack:"
)

var ackedRaiseScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v or tonumber(v) < tonumber(ARGV[1]) then
	redis.call('SET', KEYS[1], ARGV[1])
end
return redis.call('GET', KEYS[1])`)

type ReportItem struct {
	SandboxID string `json:"sandbox_id"`
	OrderID   string `json:"order_id"`
	AccountID string `json:"account_id"`
	CPU       int    `json:"cpu"`
	MemGB     int    `json:"mem_gb"`
	DiskGB    int    `json:"disk_gb"`
	RunSecs   int    `json:"run_secs"`
	Present   bool   `json:"present"`
	Closed    bool   `json:"closed"`
}

type reportBody struct {
	WindowStart int64        `json:"window_start"`
	WindowEnd   int64        `json:"window_end"`
	Items       []ReportItem `json:"items"`
}

type reportAnswer struct {
	Sandboxes map[string]struct {
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	} `json:"sandboxes"`
}

type ReporterDeps struct {
	Ledger       *Ledger
	Lister       SandboxLister
	SignKey      *ecdsa.PrivateKey
	OwnAppID     string
	BrokerAppID  string
	BrokerURL    string
	MaxStaleSecs int64
	Mock         bool
	Alerter      alert.Alerter
	QueueStop    func(ctx context.Context, sandboxID, reason string) error
	TLSPins      func(ctx context.Context) ([]string, error)
	Now          func() time.Time
	Log          *zap.Logger
}

func Stale(lastOK, startedAt, maxStaleSecs, now int64) bool {
	if maxStaleSecs <= 0 {
		return false
	}
	if lastOK == 0 && startedAt == 0 {
		return false
	}
	if lastOK == 0 {
		lastOK = startedAt
	}
	return now-lastOK > maxStaleSecs
}

type StaleState int

const (
	StaleFresh StaleState = iota
	StalePast
	StaleUnknown
)

func (l *Ledger) StaleState(ctx context.Context, maxStaleSecs, now int64) (StaleState, error) {
	if maxStaleSecs <= 0 {
		return StaleFresh, nil
	}
	lastOK, err := l.LastReportOK(ctx)
	if err != nil && !errors.Is(err, redis.Nil) {
		return StaleUnknown, err
	}
	startedAt, err := l.FirstReporterStart(ctx)
	if err != nil && !errors.Is(err, redis.Nil) {
		return StaleUnknown, err
	}
	if Stale(lastOK, startedAt, maxStaleSecs, now) {
		return StalePast, nil
	}
	return StaleFresh, nil
}

func (l *Ledger) FirstReporterStart(ctx context.Context) (int64, error) {
	v, err := l.rdb.Get(ctx, firstReporterStartKey).Result()
	if err != nil {
		return 0, err
	}
	var ts int64
	fmt.Sscanf(v, "%d", &ts) //nolint:errcheck
	return ts, nil
}

type Reporter struct {
	deps         ReporterDeps
	client       *http.Client
	clientPins   string
	mockClient   *http.Client
	staleQueued  map[string]int64
	startedAt    int64
	lastFailure  string
	staleAlerted bool
	agedAlerted  bool
}

func NewReporter(d ReporterDeps) *Reporter {
	log := d.Log
	if log == nil {
		log = zap.NewNop()
	}
	d.Log = log
	if d.Alerter == nil {
		d.Alerter = alert.Nop{}
	}
	startedAt := time.Now().Unix()
	if d.Now != nil {
		startedAt = d.Now().Unix()
	}
	prior, err := d.Ledger.rdb.Get(context.Background(), firstReporterStartKey).Int64()
	if err != nil || prior == 0 {
		if serr := d.Ledger.rdb.SetNX(context.Background(), firstReporterStartKey, startedAt, 0).Err(); serr != nil {
			d.Log.Error("acctusage: could not persist the first start", zap.Error(serr))
		}
	} else if prior < startedAt {
		startedAt = prior
	}
	return &Reporter{deps: d, staleQueued: map[string]int64{}, startedAt: startedAt}
}

func (r *Reporter) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.ReportOnce(ctx); err != nil {
				r.deps.Log.Error("acctusage: report cycle failed", zap.Error(err))
			}
		}
	}
}

func (r *Reporter) Stale(ctx context.Context) bool {
	state, _ := r.deps.Ledger.StaleState(ctx, r.deps.MaxStaleSecs, r.deps.Now().Unix())
	return state == StalePast
}

func (r *Reporter) ReportOnce(ctx context.Context) error {
	now := r.deps.Now().Unix()
	err := r.report(ctx)
	if err != nil {
		r.lastFailure = err.Error()
	}
	state, serr := r.deps.Ledger.StaleState(ctx, r.deps.MaxStaleSecs, now)
	if serr != nil {
		r.deps.Log.Error("acctusage: staleness could not be read from the store; nothing is swept this cycle", zap.Error(serr))
		return err
	}
	switch state {
	case StalePast:
		stopped := r.staleSweep(ctx)
		if !r.staleAlerted {
			r.deps.Alerter.Notify(ctx, alert.Kind("acctusage_provider_stale"), alert.SeverityCritical,
				"acctusage: the provider went stale and stopped its started account sandboxes",
				map[string]any{"last_failure": r.lastFailure, "stopped": stopped})
			r.staleAlerted = true
		}
	case StaleFresh:
		if r.staleAlerted {
			r.deps.Alerter.Notify(ctx, alert.Kind("acctusage_provider_recovered"), alert.SeverityCritical,
				"acctusage: the provider is reporting again after a stale episode",
				map[string]any{"last_failure": r.lastFailure})
			r.staleAlerted = false
			r.lastFailure = ""
		}
		r.staleQueued = map[string]int64{}
	}
	r.checkUnsentBacklog(ctx, now)
	return err
}

func (r *Reporter) checkUnsentBacklog(ctx context.Context, now int64) {
	oldest, ok, err := r.deps.Ledger.OldestQueuedStart(ctx)
	if err != nil {
		return
	}
	aged := ok && now-oldest > 1800
	if aged && !r.agedAlerted {
		r.deps.Alerter.Notify(ctx, alert.Kind("acctusage_unsent_window_aged"), alert.SeverityWarning,
			"acctusage: the oldest unsent usage window is older than thirty minutes",
			map[string]any{"oldest_window_start": oldest, "age_secs": now - oldest})
		r.agedAlerted = true
	}
	if !aged {
		r.agedAlerted = false
	}
}

func (r *Reporter) report(ctx context.Context) error {
	now := r.deps.Now().Unix()
	groups, err := r.pendingGroups(ctx, now)
	if err != nil {
		return err
	}
	httpClient, err := r.httpClient(ctx)
	if err != nil {
		return err
	}
	accountIDs, err := r.accountSandboxes(ctx)
	if err != nil {
		r.deps.Log.Error("acctusage: could not list sandboxes for verdicts; nothing is reported or acknowledged", zap.Error(err))
		return err
	}
	var sendErr error
	for _, windows := range groups {
		if err := r.sendGroup(ctx, httpClient, windows[0].Start, windows, accountIDs); err != nil {
			sendErr = err
			break
		}
	}
	heartbeat := (now - 2*WindowSeconds) - (now-2*WindowSeconds)%WindowSeconds
	if sendErr == nil && len(groups) == 0 && heartbeat >= 0 {
		if err := r.sendGroup(ctx, httpClient, heartbeat, nil, accountIDs); err != nil {
			sendErr = err
		}
	}
	return sendErr
}

func (r *Reporter) staleSweep(ctx context.Context) int {
	sbs, err := r.deps.Lister.ListSandboxes(ctx)
	if err != nil {
		r.deps.Log.Error("acctusage: stale sweep could not list sandboxes", zap.Error(err))
		return 0
	}
	accountIDs, err := r.accountSandboxSet(ctx, sbs)
	if err != nil {
		r.deps.Log.Error("acctusage: stale sweep could not read the ledger", zap.Error(err))
		return 0
	}
	stopped := 0
	now := r.deps.Now().Unix()
	for _, sb := range sbs {
		if !strings.EqualFold(sb.State, "started") || !accountIDs[sb.ID] {
			continue
		}
		if queued, ok := r.staleQueued[sb.ID]; ok && now-queued < 300 {
			continue
		}
		if err := r.deps.QueueStop(ctx, sb.ID, "broker_unreachable"); err != nil {
			r.deps.Log.Error("acctusage: stale stop", zap.String("sandbox", sb.ID), zap.Error(err))
			continue
		}
		r.staleQueued[sb.ID] = now
		stopped++
	}
	return stopped
}

func (r *Reporter) pendingGroups(ctx context.Context, now int64) ([][]Window, error) {
	windows, err := r.deps.Ledger.QueuedWindows(ctx, 0, now-WindowSeconds)
	if err != nil {
		return nil, err
	}
	byStart := map[int64][]Window{}
	var starts []int64
	for _, w := range windows {
		if _, ok := byStart[w.Start]; !ok {
			starts = append(starts, w.Start)
		}
		byStart[w.Start] = append(byStart[w.Start], w)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	groups := make([][]Window, 0, len(starts))
	for _, s := range starts {
		items := byStart[s]
		sort.Slice(items, func(i, j int) bool { return items[i].SandboxID < items[j].SandboxID })
		groups = append(groups, items)
	}
	return groups, nil
}

func (r *Reporter) accountSandboxes(ctx context.Context) (map[string]bool, error) {
	sbs, err := r.deps.Lister.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	return r.accountSandboxSet(ctx, sbs)
}

func (r *Reporter) accountSandboxSet(ctx context.Context, sbs []daytona.Sandbox) (map[string]bool, error) {
	recs, err := r.deps.Ledger.Records(ctx)
	if err != nil {
		return nil, err
	}
	open := make(map[string]bool, len(recs))
	for _, rec := range recs {
		if !rec.Closed {
			open[rec.SandboxID] = true
		}
	}
	out := make(map[string]bool, len(sbs))
	for _, sb := range sbs {
		if billingmode.IsAccountSandbox(sb.Labels, open[sb.ID]) {
			out[sb.ID] = true
		}
	}
	return out, nil
}

func (r *Reporter) sendGroup(ctx context.Context, client *http.Client, start int64, windows []Window, accountIDs map[string]bool) error {
	body := reportBody{WindowStart: start, WindowEnd: start + WindowSeconds, Items: []ReportItem{}}
	finalWindows := make([]Window, 0, len(windows))
	for _, w := range windows {
		raw, ok, err := r.deps.Ledger.HandOverWindow(ctx, w.SandboxID, w.Start)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		var hw Window
		if err := json.Unmarshal(raw, &hw); err != nil {
			return err
		}
		finalWindows = append(finalWindows, hw)
		body.Items = append(body.Items, ReportItem{
			SandboxID: hw.SandboxID, OrderID: hw.OrderID, AccountID: hw.AccountID,
			CPU: hw.CPU, MemGB: hw.MemGB, DiskGB: hw.DiskGB,
			RunSecs: hw.RunSecs, Present: hw.Present, Closed: hw.Closed,
		})
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	hdr, err := appauth.Sign(r.deps.SignKey, r.deps.OwnAppID, r.deps.BrokerAppID, http.MethodPost, "/v1/usage", raw, json.RawMessage("{}"), r.deps.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(r.deps.BrokerURL, "/")+"/v1/usage", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answerBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		for _, w := range finalWindows {
			if err := r.deps.Ledger.MoveQueuedAside(ctx, w); err != nil {
				r.deps.Log.Error("acctusage: could not move a refused window aside", zap.String("sandbox", w.SandboxID), zap.Int64("window", w.Start), zap.Error(err))
			}
			if err := r.deps.Ledger.AsideWindow(ctx, w.SandboxID, w.Start); err != nil {
				r.deps.Log.Error("acctusage: could not mark a refused window aside", zap.String("sandbox", w.SandboxID), zap.Int64("window", w.Start), zap.Error(err))
			}
		}
		r.deps.Log.Error("acctusage: report refused by the broker; moved aside", zap.Int("status", resp.StatusCode), zap.Int("windows", len(windows)))
		r.deps.Alerter.Notify(ctx, alert.Kind("acctusage_report_refused"), alert.SeverityCritical,
			"acctusage: the broker refused a usage report", map[string]any{"status": resp.StatusCode, "windows": len(windows)})
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("usage report: broker answered %d", resp.StatusCode)
	}
	var answer reportAnswer
	if err := json.Unmarshal(answerBytes, &answer); err != nil {
		return err
	}
	reported := map[string]bool{}
	for _, w := range windows {
		reported[w.SandboxID] = true
	}
	for id, verdict := range answer.Sandboxes {
		if verdict.Verdict == "stop" && reported[id] && accountIDs[id] {
			if err := r.deps.QueueStop(ctx, id, verdict.Reason); err != nil {
				r.deps.Log.Error("acctusage: verdict stop", zap.String("sandbox", id), zap.Error(err))
			}
		}
	}
	for _, w := range finalWindows {
		if err := r.deps.Ledger.MarkWindowAcked(ctx, w); err != nil {
			r.deps.Log.Error("acctusage: could not record the acknowledgement; the window stays queued",
				zap.String("sandbox", w.SandboxID), zap.Int64("window", w.Start), zap.Error(err))
			continue
		}
		if err := r.deps.Ledger.RemoveQueued(ctx, w); err != nil {
			r.deps.Log.Error("acctusage: the acknowledged window could not be removed", zap.String("sandbox", w.SandboxID), zap.Int64("window", w.Start), zap.Error(err))
		}
	}
	return r.deps.Ledger.MarkReportOK(ctx, r.deps.Now().Unix())
}

func (r *Reporter) httpClient(ctx context.Context) (*http.Client, error) {
	if r.deps.Mock {
		if r.mockClient == nil {
			r.mockClient = &http.Client{Timeout: 2 * time.Minute}
		}
		return r.mockClient, nil
	}
	var pins []string
	if r.deps.TLSPins != nil {
		var err error
		pins, err = r.deps.TLSPins(ctx)
		if err != nil {
			return nil, err
		}
	}
	if len(pins) == 0 {
		return nil, errNoPin
	}
	key := strings.Join(sortedPins(pins), ",")
	if r.client != nil && r.clientPins == key {
		return r.client, nil
	}
	tlsCfg, err := appauth.PinnedTLSConfig(pins)
	if err != nil {
		return nil, err
	}
	if r.client != nil {
		r.client.CloseIdleConnections()
	}
	transport := &http.Transport{
		DialContext:       (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		TLSClientConfig:   tlsCfg,
		ForceAttemptHTTP2: true,
	}
	r.client = &http.Client{Transport: transport, Timeout: 2 * time.Minute}
	r.clientPins = key
	return r.client, nil
}

func sortedPins(pins []string) []string {
	out := append([]string(nil), pins...)
	sort.Strings(out)
	return out
}

func (l *Ledger) MarkReportOK(ctx context.Context, ts int64) error {
	return l.rdb.Set(ctx, lastReportOKKey, ts, 0).Err()
}

func (l *Ledger) LastReportOK(ctx context.Context) (int64, error) {
	v, err := l.rdb.Get(ctx, lastReportOKKey).Result()
	if err != nil {
		return 0, err
	}
	var ts int64
	fmt.Sscanf(v, "%d", &ts) //nolint:errcheck
	return ts, nil
}

func (l *Ledger) OldestQueuedStart(ctx context.Context) (int64, bool, error) {
	members, err := l.rdb.ZRange(ctx, windowQueueKey, 0, 0).Result()
	if err != nil {
		return 0, false, err
	}
	if len(members) == 0 {
		return 0, false, nil
	}
	parts := strings.Split(members[0], ":")
	if len(parts) != 2 {
		return 0, false, nil
	}
	var start int64
	fmt.Sscanf(parts[1], "%d", &start) //nolint:errcheck
	return start, true, nil
}

func (l *Ledger) MarkWindowAcked(ctx context.Context, w Window) error {
	return ackedRaiseScript.Run(ctx, l.rdb, []string{ackedKeyPrefix + w.SandboxID}, w.Start).Err()
}

func (l *Ledger) RemoveQueued(ctx context.Context, w Window) error {
	member := fmt.Sprintf("%s:%d", w.SandboxID, w.Start)
	pipe := l.rdb.Pipeline()
	pipe.Del(ctx, windowKey(w.SandboxID, w.Start))
	pipe.ZRem(ctx, windowQueueKey, member)
	pipe.ZRem(ctx, windowIndexKey, member)
	_, err := pipe.Exec(ctx)
	return err
}

func (l *Ledger) MoveQueuedAside(ctx context.Context, w Window) error {
	member := fmt.Sprintf("%s:%d", w.SandboxID, w.Start)
	return l.rdb.ZRem(ctx, windowQueueKey, member).Err()
}

func (l *Ledger) RetireRecord(ctx context.Context, sandboxID string) error {
	pipe := l.rdb.Pipeline()
	pipe.Del(ctx, ledgerKey(sandboxID))
	pipe.Del(ctx, ackedKeyPrefix+sandboxID)
	pipe.Del(ctx, handoverKeyPrefix+sandboxID)
	pipe.Del(ctx, asideKeyPrefix+sandboxID)
	pipe.ZRem(ctx, ledgerIndexKey, sandboxID)
	_, err := pipe.Exec(ctx)
	return err
}

var errNoPin = errors.New("no certificate matching the broker's pinned TLS keys")
