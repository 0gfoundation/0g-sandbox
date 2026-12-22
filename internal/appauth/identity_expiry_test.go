package appauth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

type expiredResolver struct {
	Resolver
	until time.Time
}

func (r expiredResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	signer, pins, _, err := r.Resolver.Resolve(ctx, appID)
	return signer, pins, r.until, err
}

func TestVerifyRefusesAnIdentityThatHasRunOut(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	for _, tc := range []struct {
		name  string
		until time.Time
		ok    bool
	}{
		{"valid", now.Add(time.Minute), true},
		{"run out", now.Add(-time.Second), false},
	} {
		h := e.sign(t, "me", http.MethodGet, "/x", nil, []byte(`{}`), now)
		_, _, err := Verify(e.request(t, h, http.MethodGet, "/x", nil), "me", nil, expiredResolver{e.resolver, tc.until}, e.nonces, now)
		if tc.ok && err != nil || !tc.ok && !isErr(t, err, ErrResolve) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}
