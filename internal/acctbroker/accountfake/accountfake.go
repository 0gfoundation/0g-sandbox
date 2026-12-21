package accountfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type KeyEntry struct {
	AccountID   string   `json:"account_id"`
	PrincipalID string   `json:"principal_id"`
	Products    []string `json:"products"`
	ExpiresAt   int64    `json:"expires_at"`
}

type FeedEvent struct {
	AccountID string `json:"account_id"`
	Type      string `json:"type"`
	Reason    string `json:"reason"`
}

type File struct {
	Keys        map[string]KeyEntry `json:"keys"`
	Balances    map[string]int64    `json:"balances"`
	Stopped     map[string]string   `json:"stopped"`
	Reclaim     map[string]bool     `json:"reclaim"`
	FailReports int                 `json:"fail_report_calls"`
	FeedEvents  []FeedEvent         `json:"feed_events"`
}

type Client struct {
	mu       sync.Mutex
	keys     map[string]KeyEntry
	balances map[string]int64
	stopped  map[string]string
	reclaim  map[string]bool
	fail     int
	events   []FeedEvent
	applied  map[string]bool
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

func NewFrom(f File) *Client {
	balances := map[string]int64{}
	for k, v := range f.Balances {
		balances[k] = v
	}
	return &Client{
		keys:     f.Keys,
		balances: balances,
		stopped:  map[string]string{},
		reclaim:  map[string]bool{},
		fail:     f.FailReports,
		events:   f.FeedEvents,
		applied:  map[string]bool{},
	}
}

func (c *Client) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.keys[lower(address)]
	if !ok {
		return acctbroker.Key{}, errors.New("accountfake: unknown key")
	}
	return acctbroker.Key{
		AccountID:   entry.AccountID,
		PrincipalID: entry.PrincipalID,
		KeyID:       lower(address),
		Products:    entry.Products,
		ExpiresAt:   entry.ExpiresAt,
	}, nil
}

func (c *Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := acctbroker.Verdict{
		Serve:  true,
		Scopes: []acctbroker.Scope{{Kind: "account", ID: accountID}},
	}
	if reason, stopped := c.stopped[accountID]; stopped {
		v.Serve = false
		v.Reason = reason
	}
	bal := c.balances[accountID]
	v.Scopes[0].LeftMicros = &bal
	return v, nil
}

func (c *Client) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail > 0 {
		c.fail--
		return errors.New("accountfake: injected report failure")
	}
	for _, it := range items {
		if c.applied[it.EventID] {
			continue
		}
		c.applied[it.EventID] = true
		c.balances[it.AccountID] -= it.AmountMicros
	}
	return nil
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
		out = append(out, acctbroker.AccountEvent{AccountID: c.events[i].AccountID, Type: c.events[i].Type, Reason: c.events[i].Reason})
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

func (c *Client) SetStopped(accountID string, stopped bool, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stopped {
		c.stopped[accountID] = reason
	} else {
		delete(c.stopped, accountID)
	}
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
	return map[string]int{"applied": len(c.applied)}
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
