package accountfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type KeyEntry struct {
	AccountID   string   `json:"account_id"`
	PrincipalID string   `json:"principal_id"`
	Products    []string `json:"products"`
	ExpiresAt   int64    `json:"expires_at"`
	Suspended   bool     `json:"suspended"`
}

type FeedEvent struct {
	AccountID   string `json:"account_id"`
	PrincipalID string `json:"principal_id"`
	KeyID       string `json:"key_id"`
	Type        string `json:"type"`
	Reason      string `json:"reason"`
}

type File struct {
	Keys           map[string]KeyEntry `json:"keys"`
	Balances       map[string]int64    `json:"balances"`
	Stopped        map[string]string   `json:"stopped"`
	StoppedKeys    map[string]string   `json:"stopped_keys"`
	Reclaim        map[string]bool     `json:"reclaim"`
	FailReports    int                 `json:"fail_report_calls"`
	FeedEvents     []FeedEvent         `json:"feed_events"`
	MaxItemAgeSecs int64               `json:"max_item_age_secs"`
	MaxItemMicros  int64               `json:"max_item_micros"`
}

type Client struct {
	mu          sync.Mutex
	now         func() int64
	keys        map[string]KeyEntry
	balances    map[string]int64
	stopped     map[string]string
	stoppedKeys map[string]string
	reclaim     map[string]bool
	fail        int
	events      []FeedEvent
	applied     map[string]bool
	forced      map[string]string
	maxItemAge  int64
	maxItemMic  int64
	verdictCal  int
	lookupCal   int
	reportCal   int
}

func Load(path string) (*Client, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return NewFrom(f), nil
}

func LoadAt(path string, now func() int64) (*Client, error) {
	c, err := Load(path)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
	return c, nil
}

func NewFrom(f File) *Client {
	return NewFromAt(f, func() int64 { return time.Now().Unix() })
}

func NewFromAt(f File, now func() int64) *Client {
	balances := map[string]int64{}
	for k, v := range f.Balances {
		balances[k] = v
	}
	stoppedKeys := map[string]string{}
	for k, v := range f.StoppedKeys {
		stoppedKeys[lower(k)] = v
	}
	keys := map[string]KeyEntry{}
	for k, v := range f.Keys {
		keys[lower(k)] = v
	}
	for k, v := range f.StoppedKeys {
		stoppedKeys[lower(k)] = v
	}
	return &Client{
		now:         now,
		keys:        keys,
		balances:    balances,
		stopped:     map[string]string{},
		stoppedKeys: map[string]string{},
		reclaim:     map[string]bool{},
		fail:        f.FailReports,
		events:      f.FeedEvents,
		applied:     map[string]bool{},
		forced:      map[string]string{},
		maxItemAge:  f.MaxItemAgeSecs,
		maxItemMic:  f.MaxItemMicros,
	}
}

func (c *Client) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookupCal++
	entry, ok := c.keys[lower(address)]
	if !ok {
		return acctbroker.Key{}, acctbroker.ErrKeyUnknown
	}
	return acctbroker.Key{
		AccountID:   entry.AccountID,
		PrincipalID: entry.PrincipalID,
		KeyID:       lower(address),
		Products:    entry.Products,
		ExpiresAt:   entry.ExpiresAt,
		Suspended:   entry.Suspended,
	}, nil
}

func (c *Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verdictCal++
	v := acctbroker.Verdict{
		Serve:       true,
		PrincipalID: principalID,
		KeyID:       keyID,
		Scopes:      []acctbroker.Scope{{Kind: "account", ID: accountID}},
	}
	if reason, stopped := c.stopped[accountID]; stopped {
		v.Serve = false
		v.Reason = reason
	}
	if keyID != "" {
		if reason, stopped := c.stoppedKeys[lower(keyID)]; stopped {
			v.Serve = false
			v.Reason = reason
		}
		if key, ok := c.keys[lower(keyID)]; ok {
			switch {
			case key.Suspended:
				v.Serve = false
				v.Reason = "key_suspended"
			case key.ExpiresAt > 0 && key.ExpiresAt <= c.now():
				v.Serve = false
				v.Reason = "key_expired"
			}
		}
	}
	bal := c.balances[accountID]
	v.Scopes[0].LeftMicros = &bal
	return v, nil
}

func (c *Client) verdictFor(accountID, principalID, keyID string, now int64) acctbroker.Verdict {
	v := acctbroker.Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []acctbroker.Scope{{Kind: "account", ID: accountID}}}
	if reason, stopped := c.stopped[accountID]; stopped {
		v.Serve = false
		v.Reason = reason
	}
	if keyID != "" {
		if reason, stopped := c.stoppedKeys[lower(keyID)]; stopped {
			v.Serve = false
			v.Reason = reason
		}
		if key, ok := c.keys[lower(keyID)]; ok {
			switch {
			case key.Suspended:
				v.Serve = false
				v.Reason = "key_suspended"
			case key.ExpiresAt > 0 && key.ExpiresAt <= now:
				v.Serve = false
				v.Reason = "key_expired"
			}
		}
	}
	bal := c.balances[accountID]
	v.Scopes[0].LeftMicros = &bal
	return v
}

func checkArithmetic(quantityMicros, rateMicros, amountMicros int64) bool {
	expected := roundHalfAwayFromZero(quantityMicros, rateMicros)
	diff := amountMicros - expected
	if diff < 0 {
		diff = -diff
	}
	return diff <= 1
}

func roundHalfAwayFromZero(quantityMicros, rateMicros int64) int64 {
	num := new(big.Int).Mul(big.NewInt(quantityMicros), big.NewInt(rateMicros))
	quo, rem := new(big.Int).QuoRem(num, big.NewInt(1000000), new(big.Int))
	absRem := new(big.Int).Abs(rem)
	if absRem.Cmp(big.NewInt(500000)) >= 0 {
		if num.Sign() < 0 {
			quo.Sub(quo, big.NewInt(1))
		} else {
			quo.Add(quo, big.NewInt(1))
		}
	}
	return quo.Int64()
}

func (c *Client) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reportCal++
	if c.fail > 0 {
		c.fail--
		return nil, nil, errors.New("accountfake: injected report failure")
	}
	outcomes := make([]acctbroker.ItemOutcome, 0, len(items))
	verdicts := []acctbroker.Verdict{}
	now := c.now()
	for _, it := range items {
		outcome := "applied"
		reason := ""
		switch {
		case c.forced[it.EventID] != "":
			outcome = c.forced[it.EventID]
			if outcome == "duplicate" {
				outcome = "duplicate"
				reason = "seen"
			}
			if outcome == "held" {
				reason = "manual_hold"
			}
			if outcome == "rejected" {
				reason = "policy"
			}
			if outcome == "event_id_collision" {
				reason = "id_collision"
			}
		case it.AmountMicros < 0 || it.RateMicros < 0:
			outcome = "rejected"
			reason = "negative_amount"
		case !checkArithmetic(it.QuantityMicros, it.RateMicros, it.AmountMicros):
			outcome = "rejected"
			reason = "arithmetic"
		case c.maxItemAge > 0 && it.WindowStart < now-c.maxItemAge:
			outcome = "rejected"
			reason = "too_old"
		case c.maxItemMic > 0 && it.AmountMicros > c.maxItemMic:
			outcome = "rejected"
			reason = "too_large"
		case c.applied[it.EventID]:
			outcome = "duplicate"
			reason = "seen"
		default:
			c.applied[it.EventID] = true
			c.balances[it.AccountID] -= it.AmountMicros
		}
		if outcome == "held" {
			c.applied[it.EventID] = true
		}
		outcomes = append(outcomes, acctbroker.ItemOutcome{EventID: it.EventID, Outcome: outcome, Reason: reason})
	}
	triples := map[acctbroker.UsageItemReport]bool{}
	for _, it := range items {
		triples[it] = true
	}
	for it := range triples {
		verdicts = append(verdicts, c.verdictFor(it.AccountID, it.PrincipalID, it.KeyID, now))
	}
	return outcomes, verdicts, nil
}

func (c *Client) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := 0
	if cursor != "" {
		for i := range c.events {
			if fmt.Sprintf("%d", i) == cursor {
				start = i + 1
			}
		}
	}
	var out []acctbroker.AccountEvent
	for i := start; i < len(c.events); i++ {
		ev := c.events[i]
		out = append(out, acctbroker.AccountEvent{AccountID: ev.AccountID, PrincipalID: ev.PrincipalID,
			KeyID: ev.KeyID, Type: ev.Type, Reason: ev.Reason})
	}
	next := ""
	if n := start + len(out); n > start {
		next = fmt.Sprintf("%d", n-1)
	}
	return out, next, nil
}

func (c *Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reclaim[accountID], nil
}

func (c *Client) SetReclaim(accountID string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reclaim[accountID] = ok
}

func (c *Client) PushEvent(ev FeedEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *Client) SetStopKey(keyID, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reason != "" {
		c.stoppedKeys[lower(keyID)] = reason
	} else {
		delete(c.stoppedKeys, lower(keyID))
	}
}

func (c *Client) SetStopped(accountID string, stopped bool, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stopped {
		c.stopped[accountID] = reason
	} else {
		delete(c.stopped, accountID)
	}
}

func (c *Client) ForceOutcome(eventID, outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forced[eventID] = outcome
}

func (c *Client) Balance(accountID string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.balances[accountID]
}

func (c *Client) AppliedEventIDs() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]bool{}
	for k, v := range c.applied {
		out[k] = v
	}
	return out
}

func (c *Client) ReportCalls() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]int{"applied": len(c.applied), "calls": c.reportCal}
}

func (c *Client) Counters() (lookups, verdicts, reports int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookupCal, c.verdictCal, c.reportCal
}

func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 32
		}
	}
	return string(b)
}
