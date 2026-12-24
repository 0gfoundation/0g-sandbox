package e2e_test

import (
	"fmt"
	"testing"
	"time"
)

func TestS44AProviderWhoseClockIsBehind(t *testing.T) {
	var exact int64
	for _, behind := range []time.Duration{0, 5 * time.Second, 60 * time.Second, 110 * time.Second} {
		for _, into := range []time.Duration{0, 15 * time.Second, 45 * time.Second} {
			t.Run(fmt.Sprintf("%s behind, created %s into the minute", behind, into), func(t *testing.T) {
				e := readyEnv(t)
				for d := time.Duration(0); d < into; d += 15 * time.Second {
					e.clock.Advance(15 * time.Second)
				}
				e.brok.broker.Now = func() time.Time { return e.clock.Now().Add(behind) }
				id := e.placed(t, `{"snapshot":"snap-1"}`)
				before := e.balance()
				e.runFor(5 * time.Minute)
				if st := e.daytonaF.state(id); st != "started" {
					t.Fatalf("the new sandbox is %s", st)
				}
				billed := before - e.balance()
				if behind == 0 && into == 0 {
					exact = billed
				}
				// Nothing runs before it was ordered: what the provider's clock is behind, it goes without, once.
				minute, late := exact/5, exact/300*int64(behind/time.Second)
				if billed < exact-late-minute || billed > exact+minute {
					t.Errorf("billed %d for five minutes, want about %d", billed, exact-late)
				}
			})
		}
	}
}
