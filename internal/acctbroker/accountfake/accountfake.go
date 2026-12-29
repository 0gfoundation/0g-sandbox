package accountfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type KeyEntry struct {
	AccountID   string   `json:"account_id"`
	PrincipalID string   `json:"principal_id"`
	KeyID       string   `json:"key_id"` // the wallet's address when left out
	Role        string   `json:"role"`   // owner when left out
	Products    []string `json:"products"`
	ExpiresAt   int64    `json:"expires_at"`
	Suspended   bool     `json:"suspended"`
}

// WalletEntry is a user who signs in with a wallet: their personal account and their principal there.
type WalletEntry struct {
	AccountID   string `json:"account_id"`
	PrincipalID string `json:"principal_id"`
}

type FeedEvent struct {
	AccountID   string `json:"account_id"`
	PrincipalID string `json:"principal_id"`
	KeyID       string `json:"key_id"`
	Type        string `json:"type"`
	Reason      string `json:"reason"`
}

var ErrUnknownAccount = errors.New("accountfake: unknown account")

const (
	daySecs          = 86400
	maxClockSkewSecs = 60
)

type feedEvent struct {
	FeedEvent
	seq int64
}

type usageFingerprint struct {
	windowStart, windowEnd int64
	quantity, rate, amount int64
}

type File struct {
	Keys           map[string]KeyEntry    `json:"keys"`
	Wallets        map[string]WalletEntry `json:"wallets"` // left out: nobody is told who signs in with a wallet
	Balances       map[string]int64       `json:"balances"`
	Stopped        map[string]string      `json:"stopped"`
	StoppedKeys    map[string]string      `json:"stopped_keys"`
	Sponsors       map[string]string      `json:"sponsors"` // the account that pays for another one
	Reclaim        map[string]bool        `json:"reclaim"`
	FailReports    int                    `json:"fail_report_calls"`
	FeedEvents     []FeedEvent            `json:"feed_events"`
	MaxItemAgeSecs int64                  `json:"max_item_age_secs"`
	MaxItemMicros  int64                  `json:"max_item_micros"`
	SkuList        []string               `json:"skus"`
}

type Client struct {
	mu          sync.Mutex
	now         func() int64
	keys        map[string]KeyEntry
	wallets     map[string]WalletEntry
	balances    map[string]int64
	stopped     map[string]string
	stoppedKeys map[string]string
	sponsors    map[string]string
	reclaim     map[string]bool
	fail        int
	events      []feedEvent
	applied     map[string]usageFingerprint
	forced      map[string]string
	maxItemAge  int64
	maxItemMic  int64
	skus        map[string]bool
	nextSeq     int64
	feedWait    time.Duration
	pushed      chan struct{}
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
	stopped := map[string]string{}
	for k, v := range f.Stopped {
		stopped[k] = v
	}
	keys := map[string]KeyEntry{}
	for k, v := range f.Keys {
		if v.KeyID == "" {
			v.KeyID = lower(k)
		}
		if v.Role == "" {
			v.Role = "owner"
		}
		keys[lower(k)] = v
	}
	var wallets map[string]WalletEntry
	if f.Wallets != nil {
		wallets = map[string]WalletEntry{}
		for k, v := range f.Wallets {
			wallets[lower(k)] = v
		}
	}
	sponsors := map[string]string{}
	for k, v := range f.Sponsors {
		sponsors[k] = v
	}
	var skus map[string]bool
	if f.SkuList != nil {
		skus = map[string]bool{}
		for _, s := range f.SkuList {
			skus[s] = true
		}
	}
	events := make([]feedEvent, 0, len(f.FeedEvents))
	nextSeq := int64(0)
	for _, ev := range f.FeedEvents {
		nextSeq++
		events = append(events, feedEvent{FeedEvent: ev, seq: nextSeq})
	}
	return &Client{
		now:         now,
		keys:        keys,
		wallets:     wallets,
		balances:    balances,
		stopped:     stopped,
		stoppedKeys: stoppedKeys,
		sponsors:    sponsors,
		reclaim:     map[string]bool{},
		fail:        f.FailReports,
		events:      events,
		applied:     map[string]usageFingerprint{},
		forced:      map[string]string{},
		maxItemAge:  f.MaxItemAgeSecs,
		maxItemMic:  f.MaxItemMicros,
		skus:        skus,
		nextSeq:     nextSeq,
		pushed:      make(chan struct{}),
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
	verdict := c.verdictFor(entry.AccountID, entry.PrincipalID, entry.KeyID, c.now())
	suspended := entry.Suspended
	if _, stopped := c.stoppedKeys[lower(address)]; stopped {
		suspended = true
	}
	return acctbroker.Key{
		AccountID:   entry.AccountID,
		PrincipalID: entry.PrincipalID,
		KeyID:       entry.KeyID,
		Role:        entry.Role,
		Products:    entry.Products,
		ExpiresAt:   entry.ExpiresAt,
		Suspended:   suspended,
		Cursor:      c.head(),
		Verdict:     &verdict,
	}, nil
}

func (c *Client) LookupWallet(ctx context.Context, address string) (acctbroker.Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wallets == nil {
		return acctbroker.Key{}, acctbroker.ErrWalletsNotAnswered
	}
	user, ok := c.wallets[lower(address)]
	if !ok {
		return acctbroker.Key{}, acctbroker.ErrKeyUnknown
	}
	keyID := acctbroker.WalletKeyID(user.AccountID, address)
	verdict := c.verdictFor(user.AccountID, user.PrincipalID, keyID, c.now())
	return acctbroker.Key{
		AccountID:   user.AccountID,
		PrincipalID: user.PrincipalID,
		KeyID:       keyID,
		Role:        "owner",
		Products:    []string{"sandbox"},
		Cursor:      c.head(),
		Verdict:     &verdict,
	}, nil
}

func (c *Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verdictCal++
	if !c.knowsAccount(accountID) {
		return acctbroker.Verdict{}, ErrUnknownAccount
	}
	return c.verdictFor(accountID, principalID, keyID, c.now()), nil
}

func (c *Client) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(entries) == 0 || len(entries) > acctbroker.VerdictsAtOnce {
		return nil, acctbroker.ErrRefused
	}
	c.verdictCal++
	out := make([]acctbroker.VerdictAnswer, len(entries))
	for i, e := range entries {
		if !c.knowsAccount(e.AccountID) {
			out[i].Err = ErrUnknownAccount
			continue
		}
		out[i].Verdict = c.verdictFor(e.AccountID, e.PrincipalID, e.KeyID, c.now())
	}
	return out, nil
}

func (c *Client) knowsAccount(accountID string) bool {
	if _, ok := c.balances[accountID]; ok {
		return true
	}
	for _, entry := range c.keys {
		if entry.AccountID == accountID {
			return true
		}
	}
	for _, user := range c.wallets {
		if user.AccountID == accountID {
			return true
		}
	}
	return false
}

func (c *Client) head() int64 {
	return c.nextSeq
}

func (c *Client) verdictFor(accountID, principalID, keyID string, now int64) acctbroker.Verdict {
	payer := accountID
	if sponsor := c.sponsors[accountID]; sponsor != "" {
		payer = sponsor
	}
	v := acctbroker.Verdict{Serve: true, AccountID: accountID, PrincipalID: principalID, KeyID: keyID, PayerID: payer,
		Scopes: []acctbroker.Scope{{Kind: "payer", ID: payer}, {Kind: "account", ID: accountID}}, Cursor: c.head()}
	if reason, stopped := c.stopped[accountID]; stopped {
		v.Serve = false
		v.Reason = reason
	}
	live := c.balances[payer]
	v.LiveMicros = &live
	left := live
	if left <= 0 {
		left = 0
		if v.Serve {
			v.Serve = false
			v.Reason = "no_funds"
		}
	}
	v.Scopes[0].LeftMicros = &left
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
	if len(items) > 1000 {
		return nil, nil, acctbroker.ErrRefused
	}
	outcomes := make([]acctbroker.ItemOutcome, 0, len(items))
	verdicts := []acctbroker.Verdict{}
	seenTriples := map[acctbroker.VerdictEntry]bool{}
	now := c.now()
	for _, it := range items {
		outcome := "applied"
		reason := ""
		fp := usageFingerprint{windowStart: it.WindowStart, windowEnd: it.WindowEnd,
			quantity: it.QuantityMicros, rate: it.RateMicros, amount: it.AmountMicros}
		switch {
		case c.forced[it.EventID] != "":
			outcome = c.forced[it.EventID]
			if outcome == "duplicate" {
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
		case !c.knowsAccount(it.AccountID):
			outcome = "rejected"
			reason = "unknown_account"
		case !validSku(it.SKU) || (c.skus != nil && !c.skus[it.SKU]):
			outcome = "rejected"
			reason = "unknown_sku"
		case it.AmountMicros < 0 || it.RateMicros < 0:
			outcome = "rejected"
			reason = "bad_item"
		case !checkArithmetic(it.QuantityMicros, it.RateMicros, it.AmountMicros):
			outcome = "rejected"
			reason = "amount_mismatch"
		case it.WindowEnd > now+maxClockSkewSecs:
			outcome = "rejected"
			reason = "in_future"
		case it.WindowEnd > it.WindowStart && it.WindowStart/daySecs != (it.WindowEnd-1)/daySecs:
			outcome = "rejected"
			reason = "crosses_day"
		case len(it.EventID) > 154:
			outcome = "rejected"
			reason = "event_id_too_long"
		case c.maxItemMic > 0 && it.AmountMicros > c.maxItemMic:
			outcome = "rejected"
			reason = "over_item_max"
		default:
			previous, applied := c.applied[lower(it.EventID)]
			switch {
			case applied && previous == fp:
				outcome = "duplicate"
				reason = "seen"
			case applied:
				outcome = "event_id_collision"
			case c.maxItemAge > 0 && it.WindowEnd < now-c.maxItemAge:
				outcome = "rejected"
				reason = "too_old"
			default:
				c.applied[lower(it.EventID)] = fp
				payer := it.AccountID
				if sponsor := c.sponsors[payer]; sponsor != "" {
					payer = sponsor
				}
				c.balances[payer] -= it.AmountMicros
			}
		}
		if outcome == "held" {
			c.applied[lower(it.EventID)] = fp
		}
		switch outcome {
		case "applied", "duplicate", "held":
			triple := acctbroker.VerdictEntry{AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID}
			if !seenTriples[triple] {
				seenTriples[triple] = true
				verdicts = append(verdicts, c.verdictFor(it.AccountID, it.PrincipalID, it.KeyID, now))
			}
		}
		outcomes = append(outcomes, acctbroker.ItemOutcome{EventID: it.EventID, Outcome: outcome, Reason: reason})
	}
	return outcomes, verdicts, nil
}

func validSku(sku string) bool {
	if len(sku) == 0 || len(sku) > 64 {
		return false
	}
	if sku[0] < 'a' || sku[0] > 'z' {
		return false
	}
	for i := 1; i < len(sku); i++ {
		b := sku[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' {
			continue
		}
		return false
	}
	return true
}

func (c *Client) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	var timer *time.Timer
	for {
		c.mu.Lock()
		place, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil && cursor != "" {
			c.mu.Unlock()
			return nil, "", fmt.Errorf("%w: a cursor that cannot be read", acctbroker.ErrFeedGone)
		}
		head := c.nextSeq
		gone := place > head || (len(c.events) > 0 && place+1 < c.events[0].seq) ||
			(len(c.events) == 0 && place < head)
		if gone {
			next := strconv.FormatInt(head, 10)
			c.mu.Unlock()
			return nil, next, acctbroker.ErrFeedGone
		}
		var out []acctbroker.AccountEvent
		for i := range c.events {
			if c.events[i].seq <= place {
				continue
			}
			ev := c.events[i].FeedEvent
			out = append(out, acctbroker.AccountEvent{AccountID: ev.AccountID, PrincipalID: ev.PrincipalID,
				KeyID: ev.KeyID, Type: ev.Type, Reason: ev.Reason})
		}
		next := strconv.FormatInt(head, 10)
		wait, pushed := c.feedWait, c.pushed
		c.mu.Unlock()
		if wait <= 0 || len(out) > 0 {
			return out, next, nil
		}
		if timer == nil {
			timer = time.NewTimer(wait)
			defer timer.Stop()
		}
		select {
		case <-pushed:
		case <-timer.C:
			return nil, next, nil
		case <-ctx.Done():
			return nil, next, ctx.Err()
		}
	}
}

func (c *Client) SetFeedWait(max time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.feedWait = max
}

func (c *Client) KeepLastEvents(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n <= 0 {
		c.events = nil
		return
	}
	if len(c.events) > n {
		c.events = c.events[len(c.events)-n:]
	}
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
	c.nextSeq++
	c.events = append(c.events, feedEvent{FeedEvent: ev, seq: c.nextSeq})
	close(c.pushed)
	c.pushed = make(chan struct{})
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

// SetWallets says who signs in with which wallet from now on; nil: nobody is told any more.
func (c *Client) SetWallets(wallets map[string]WalletEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wallets = nil
	if wallets == nil {
		return
	}
	c.wallets = map[string]WalletEntry{}
	for k, v := range wallets {
		c.wallets[lower(k)] = v
	}
}

// SetSponsor lets another account pay for this one, "" ends it.
func (c *Client) SetSponsor(accountID, sponsorID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sponsorID == "" {
		delete(c.sponsors, accountID)
		return
	}
	c.sponsors[accountID] = sponsorID
}

func (c *Client) ForceOutcome(eventID, outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forced[eventID] = outcome
}

func (c *Client) SetBalance(accountID string, micros int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.balances[accountID] = micros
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
	for k := range c.applied {
		out[k] = true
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
