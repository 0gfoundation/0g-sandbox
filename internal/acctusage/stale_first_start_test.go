package acctusage

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestAProviderThatNeverStartedIsNotStale(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ledger := NewLedger(rdb)
	state, err := ledger.StaleState(context.Background(), 600, time.Now().Unix()+1000)
	if err != nil {
		t.Fatal(err)
	}
	if state != StaleFresh {
		t.Fatalf("with neither a first start nor a last ok, a fresh provider must not read as past the limit, got %v", state)
	}
	if Stale(0, 0, 600, time.Now().Unix()+1000) {
		t.Fatal("Stale with no first start and no last ok must be false for the whole max-stale window")
	}
}
