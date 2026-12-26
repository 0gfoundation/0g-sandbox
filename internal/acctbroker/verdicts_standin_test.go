package acctbroker

import "context"

// VerdictsOneByOne answers as ask does; its first error is the error of the call.
func VerdictsOneByOne(ctx context.Context, ask func(ctx context.Context, account, principal, key string) (Verdict, error), entries []VerdictEntry) ([]VerdictAnswer, error) {
	out := make([]VerdictAnswer, len(entries))
	for i, e := range entries {
		v, err := ask(ctx, e.AccountID, e.PrincipalID, e.KeyID)
		if err != nil {
			return nil, err
		}
		out[i].Verdict = v
	}
	return out, nil
}
