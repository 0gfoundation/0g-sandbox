package main

import (
	"context"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

// verdictsOneByOne answers as ask does; its first error is the error of the call.
func verdictsOneByOne(ctx context.Context, ask func(ctx context.Context, account, principal, key string) (acctbroker.Verdict, error), entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	out := make([]acctbroker.VerdictAnswer, len(entries))
	for i, e := range entries {
		v, err := ask(ctx, e.AccountID, e.PrincipalID, e.KeyID)
		if err != nil {
			return nil, err
		}
		out[i].Verdict = v
	}
	return out, nil
}
