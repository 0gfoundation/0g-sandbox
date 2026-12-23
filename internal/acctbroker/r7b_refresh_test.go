package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type r7bVerdictAccount struct {
	failKeys map[string]bool
}

func (a *r7bVerdictAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r7bVerdictAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	if a.failKeys[keyID] {
		return Verdict{}, errors.New("account down for this key")
	}
	return Verdict{Serve: true}, nil
}

func (a *r7bVerdictAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}
func (a *r7bVerdictAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (a *r7bVerdictAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func TestR7bRefresherDoesNotStarveHealthyTriples(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	failKeys := map[string]bool{}
	for i := 0; i < 500; i++ {
		accountID := fmt.Sprintf("acc-%03d", i)
		keyID := fmt.Sprintf("key-%03d", i)
		if i < 8 {
			failKeys[keyID] = true
		}
		order := &Order{ID: fmt.Sprintf("ord-%03d", i), ProviderAppID: "prov-1", SandboxID: fmt.Sprintf("sbx-%03d", i),
			AccountID: accountID, PrincipalID: "pr-1", KeyID: keyID,
			CPU: 1, MemGB: 1, DiskGB: 1, State: OrderOpen,
			CreatedAt: 1700000000, UpdatedAt: 1700000000, OpenedAt: 1700000000}
		if err := store.CreateOrder(context.Background(), order); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: accountID,
			PrincipalID: "pr-1", KeyID: keyID, Serve: true, RefreshedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
	}
	c := &clockBox{t: time.Unix(1700000000+600, 0)}
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Accounts: &r7bVerdictAccount{failKeys: failKeys},
		Now:      c.Now,
	}
	for pass := 0; pass < 6; pass++ {
		if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Minute)
	}
	tv, err := store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cutoff := c.Now().Add(-5 * time.Minute).Unix()
	stale := []string{}
	for _, v := range tv {
		if failKeys[v.KeyID] {
			continue
		}
		if v.RefreshedAt < cutoff {
			stale = append(stale, fmt.Sprintf("%s@%d", v.KeyID, v.RefreshedAt))
		}
	}
	if len(stale) > 0 {
		t.Fatalf("%d healthy triples were not re-read within 5 minutes: %v", len(stale), stale[:5])
	}
}

func TestR7bEachRefreshPassLogsItsMetrics(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		keyID := fmt.Sprintf("key-met-%d", i)
		if err := store.CreateOrder(context.Background(), &Order{ID: fmt.Sprintf("ord-met-%d", i),
			ProviderAppID: "prov-1", SandboxID: fmt.Sprintf("sbx-met-%d", i),
			AccountID: "acc-met", PrincipalID: "pr-1", KeyID: keyID,
			CPU: 1, MemGB: 1, DiskGB: 1, State: OrderOpen,
			CreatedAt: 1700000000, UpdatedAt: 1700000000, OpenedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-met",
			PrincipalID: "pr-1", KeyID: keyID, Serve: true, RefreshedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
	}
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	br := &Broker{Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Accounts: &r7bVerdictAccount{},
		Now:      func() time.Time { return time.Unix(1700000900, 0) }}
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	metricLine := ""
	wanted := map[string]bool{"due": false, "read": false, "failed": false, "oldest_age_secs": false}
	for _, e := range logs.All() {
		got := map[string]bool{}
		for _, f := range e.Context {
			got[f.Key] = true
		}
		all := true
		for k := range wanted {
			if !got[k] {
				all = false
			}
		}
		if all {
			metricLine = e.Message
			for k := range wanted {
				wanted[k] = got[k]
			}
		}
	}
	if metricLine == "" {
		t.Fatalf("no pass logged a metric line with due, read, failed and oldest age: %d entries", logs.Len())
	}
}
