package acctbroker

import (
	"errors"
	"time"
)

var knownWaitLimit = 2 * time.Second

// forgetAppIdentity drops what the broker remembers in memory about an app
// that a definite word said is not verified: whoever finds that word, a
// lookup, the code reader or the registry, forgets it at once.
func (b *Broker) forgetAppIdentity(appID string) {
	b.resolverMu.Lock()
	if b.resolverCache != nil {
		delete(b.resolverCache, appID)
	}
	b.resolverMu.Unlock()
}

func notVerifiedWord(err error) bool { return errors.Is(err, ErrAppNotVerified) }
