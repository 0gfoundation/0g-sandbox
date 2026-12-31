package acctbroker

import (
	"context"
	"errors"
)

var (
	// ErrKeyUnknown: the account service knows no such wallet for this product.
	ErrKeyUnknown = errors.New("acctbroker: key not found")
	// ErrFeedGone: the feed does not go back to the cursor any more. It comes with the cursor to go on from; what
	// happened before that one is told nowhere, so what is stored has to be read again.
	ErrFeedGone = errors.New("acctbroker: the feed does not go back to the cursor")
	// ErrRefused: the service has read the call and does not take it as it is. The same call again is refused again.
	ErrRefused = errors.New("acctbroker: the account service refused the call")
)

// Key is a wallet that pays from an account. The ids are the account service's own; none of them is the wallet's address.
type Key struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	Role        string // its principal's in the account: owner, admin, billing or member; empty for a service
	Products    []string
	ExpiresAt   int64
	Suspended   bool     // revoked or expired, or its principal or account is not active
	Cursor      int64    // of the feed, read before this answer
	Verdict     *Verdict // as the same answer brought it; nil when it brought none
}

// Scope is one bound of a verdict: the paying account's money, a sponsor's limit, or the budget of an account, a principal
// or a key.
type Scope struct {
	Kind       string // payer, sponsorship, account, principal or key
	ID         string
	LeftMicros *int64 // nil: no limit
}

type Verdict struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	Serve       bool
	Reason      string
	ResetsAt    int64  // when a stop ends by itself; 0 when it does not
	PayerID     string // the account that pays: the key's own or its sponsor's; empty means the key's own
	LiveMicros  *int64 // what the account that pays holds; nil when the answer does not say
	Scopes      []Scope
	Cursor      int64 // of the feed, read before this answer
}

// VerdictsAtOnce is how many entries one call of Verdicts may have.
const VerdictsAtOnce = 100

// VerdictEntry names a payer whose verdict is asked for.
type VerdictEntry struct {
	AccountID   string
	PrincipalID string
	KeyID       string
}

// VerdictAnswer is what became of one entry: its verdict, or why it has none.
type VerdictAnswer struct {
	Verdict Verdict
	Err     error
}

type UsageItemReport struct {
	EventID        string
	WindowStart    int64
	WindowEnd      int64
	AccountID      string
	PrincipalID    string
	KeyID          string
	SKU            string
	Unit           string
	QuantityMicros int64
	RateMicros     int64
	AmountMicros   int64
	ProviderMicros int64
	ProviderID     string
	Resource       string
}

type ItemOutcome struct {
	EventID string
	Outcome string
	Reason  string
}

type AccountEvent struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	Type        string
	Reason      string
}

type AccountClient interface {
	LookupKey(ctx context.Context, address string) (Key, error)
	Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error)
	// Verdicts answers 1 to VerdictsAtOnce entries, each in its place. An error of the call says nothing about any of them.
	Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error)
	ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error)
	Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error)
	ReclaimCheck(ctx context.Context, accountID string) (bool, error)
}

func (v Verdict) LeftMicros(scopeKind, scopeID string) *int64 {
	for i := range v.Scopes {
		if v.Scopes[i].Kind == scopeKind && v.Scopes[i].ID == scopeID {
			return v.Scopes[i].LeftMicros
		}
	}
	return nil
}
