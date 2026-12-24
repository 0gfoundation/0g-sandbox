package acctbroker

import (
	"context"
	"sync"
	"testing"
	"time"
)

func d23OpenOrder(t *testing.T, s Store, id string) *Order {
	t.Helper()
	o, err := s.GetOrder(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func g3GrantSetup(t *testing.T, f *userFixture, appAddr string, actions ...string) {
	t.Helper()
	if err := f.store.PutGrant(context.Background(), Grant{
		Owner: f.addr, Grantee: appAddr, AppID: "attestor",
		Actions: actions, ValidUntil: g2Future(), CreatedAt: 1800000000,
	}); err != nil {
		t.Fatal(err)
	}
}

type clockBox struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clockBox) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clockBox) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func r4P4StopFrom(t *testing.T, f *usageFixture, now int64) {
	t.Helper()
	stop := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
}
