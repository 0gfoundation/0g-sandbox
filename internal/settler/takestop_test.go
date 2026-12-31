package settler

import (
	"context"
	"testing"
)

func TestAStopThatWasTakenBackCanBePutBack(t *testing.T) {
	const key = "stop:sandbox:sb"
	for _, c := range []struct{ name, before, taken, meanwhile, after string }{
		{name: "nothing waits"},
		{name: "a stop of the account route", before: "stop_asked|t1|account", after: "stop_asked|t1|account"},
		{name: "another one was queued since", before: "stop_asked|t1|account", meanwhile: "no_funds|t2|account", after: "no_funds|t2|account"},
		{name: "a stop for the size of the disk", before: "disk_over_size|t1", taken: "disk_over_size|t1", after: "disk_over_size|t1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, rdb := context.Background(), newTestRedis(t)
			marker := func() string { value, _ := rdb.Get(ctx, key).Result(); return value }
			if c.before != "" {
				rdb.Set(ctx, key, c.before, 0)
			}
			putBack, err := TakeAccountStop(ctx, rdb, "sb")
			if err != nil || marker() != c.taken {
				t.Fatalf("taken back, the marker is %q: %v", marker(), err)
			}
			if c.meanwhile != "" {
				rdb.Set(ctx, key, c.meanwhile, 0)
			}
			if err := putBack(ctx); err != nil || marker() != c.after {
				t.Fatalf("put back, the marker is %q: %v", marker(), err)
			}
		})
	}
	t.Run("the store does not answer", func(t *testing.T) {
		rdb := newTestRedis(t)
		rdb.Close() //nolint:errcheck
		if putBack, err := TakeAccountStop(context.Background(), rdb, "sb"); err == nil || putBack != nil {
			t.Fatalf("no error: %v", err)
		}
	})
}
