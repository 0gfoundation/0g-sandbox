package accounthttp

import (
	"fmt"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type wireScope struct {
	ID         string `json:"id"`
	LeftMicros *int64 `json:"left_micros"`
}

type wireScopes struct {
	Payer       *wireScope `json:"payer,omitempty"`
	Sponsorship *wireScope `json:"sponsorship,omitempty"`
	Account     *wireScope `json:"account,omitempty"`
	Principal   *wireScope `json:"principal,omitempty"`
	Key         *wireScope `json:"key,omitempty"`
}

type wireVerdict struct {
	AccountID   string      `json:"account_id"`
	PrincipalID string      `json:"principal_id"`
	KeyID       string      `json:"key_id"`
	Product     string      `json:"product"`
	Verdict     string      `json:"verdict"`
	Reason      string      `json:"reason,omitempty"`
	ResetsAt    int64       `json:"resets_at,omitempty"`
	PayerID     string      `json:"payer_id"`
	LiveMicros  *int64      `json:"live_micros,omitempty"`
	Scopes      *wireScopes `json:"scopes"`
	Error       string      `json:"error,omitempty"`
}

var errUnknownVerdict = fmt.Errorf("%w: a verdict that is neither serve nor stop", ErrMalformedAnswer)

// known: a word nobody here knows stops no sandbox.
func (v wireVerdict) known() bool { return v.Verdict == "serve" || v.Verdict == "stop" }

type wireEntry struct {
	AccountID   string `json:"account_id"`
	PrincipalID string `json:"principal_id"`
	KeyID       string `json:"key_id"`
}

type wireKeyInfo struct {
	ID        string   `json:"id"`
	Products  []string `json:"products"`
	ExpiresAt int64    `json:"expires_at"`
	Revoked   bool     `json:"revoked"`
}

type wirePrincipal struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type wireAccount struct {
	ID string `json:"id"`
}

func mapVerdict(v wireVerdict, cursor int64) acctbroker.Verdict {
	out := acctbroker.Verdict{
		AccountID:   v.AccountID,
		PrincipalID: v.PrincipalID,
		KeyID:       v.KeyID,
		Serve:       v.Verdict == "serve",
		Reason:      v.Reason,
		ResetsAt:    v.ResetsAt,
		PayerID:     v.PayerID,
		LiveMicros:  v.LiveMicros,
		Cursor:      cursor,
	}
	if v.Scopes == nil {
		return out
	}
	for _, s := range []struct {
		kind  string
		scope *wireScope
	}{
		{"payer", v.Scopes.Payer},
		{"sponsorship", v.Scopes.Sponsorship},
		{"account", v.Scopes.Account},
		{"principal", v.Scopes.Principal},
		{"key", v.Scopes.Key},
	} {
		if s.scope != nil {
			out.Scopes = append(out.Scopes, acctbroker.Scope{Kind: s.kind, ID: s.scope.ID,
				LeftMicros: s.scope.LeftMicros})
		}
	}
	return out
}
