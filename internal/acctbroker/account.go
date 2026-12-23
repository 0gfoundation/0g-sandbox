package acctbroker

import (
	"context"
	"errors"
	"time"
)

var ErrKeyUnknown = errors.New("acctbroker: key not found")

type Key struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	Kind        string
	Products    []string
	ExpiresAt   int64
	Suspended   bool
	Cursor      string
}

type Scope struct {
	Kind       string
	ID         string
	LeftMicros *int64
}

type Verdict struct {
	Serve       bool
	Reason      string
	Scopes      []Scope
	Cursor      string
	PrincipalID string
	KeyID       string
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

var _ = time.Time{}
