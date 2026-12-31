package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var errIdentityUnavailable = errors.New("acctbroker: no identity of the provider answers this route")

func routePath(pathAndQuery string) string {
	if i := strings.IndexByte(pathAndQuery, '?'); i >= 0 {
		return pathAndQuery[:i]
	}
	return pathAndQuery
}

// routeGoesByKnown says which call to a provider goes by the identity that was
// verified last: what runs on, the reading and the ending of sandboxes and the
// way into one. Everything else, and every path that is not in this table,
// needs a current one.
func routeGoesByKnown(method, pathAndQuery string) bool {
	p := routePath(pathAndQuery)
	switch {
	case method == http.MethodGet && (p == "/api/sandbox" || strings.HasPrefix(p, "/api/sandbox/")):
		return true
	case method == http.MethodDelete && strings.HasPrefix(p, "/api/sandbox/"):
		return true
	case strings.HasPrefix(p, "/api/toolbox/"):
		return true
	case method == http.MethodPost && strings.HasPrefix(p, "/api/sandbox/"):
		switch {
		case strings.HasSuffix(p, "/stop"), strings.HasSuffix(p, "/archive"), strings.HasSuffix(p, "/ssh-access"):
			return true
		}
	}
	return false
}

// PinsForRoute answers the TLS pins a call to a provider is pinned to: the
// known identity for the routes that go on while nobody can verify a provider,
// the current one for everything that begins something.
func (b *Broker) PinsForRoute(ctx context.Context, appID, method, pathAndQuery string) ([]string, error) {
	if routeGoesByKnown(method, pathAndQuery) {
		resolved, err := b.knownApp(ctx, appID)
		if err != nil {
			return nil, err
		}
		if !resolved.expiresAt.After(b.Now()) {
			return nil, fmt.Errorf("%w: the known identity of %s is over", errIdentityUnavailable, appID)
		}
		return resolved.tlsPins, nil
	}
	return b.PinsFor(ctx, appID)
}
