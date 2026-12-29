package accounthttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/ethereum/go-ethereum/common"
)

func (c *Client) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	if !common.IsHexAddress(address) {
		return acctbroker.Key{}, errors.New("accounthttp: the wallet address is not an address")
	}
	var a struct {
		Key       *wireKeyInfo   `json:"key"`
		Principal *wirePrincipal `json:"principal"`
		Account   *wireAccount   `json:"account"`
		Verdict   *wireVerdict   `json:"verdict"`
		Cursor    int64          `json:"cursor"`
	}
	path := "/v1/keys/" + strings.ToLower(common.HexToAddress(address).Hex())
	err := c.call(ctx, http.MethodGet, path, nil, nil, &a)
	var se *statusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound && se.Code == "not_found" {
		return acctbroker.Key{}, fmt.Errorf("%w: %w", acctbroker.ErrKeyUnknown, err)
	}
	if err != nil {
		return acctbroker.Key{}, err
	}
	switch {
	case a.Key == nil || a.Key.ID == "":
		return acctbroker.Key{}, fmt.Errorf("%w: the lookup answered no key id", ErrMalformedAnswer)
	case a.Principal == nil || a.Principal.ID == "":
		return acctbroker.Key{}, fmt.Errorf("%w: the lookup answered no principal id", ErrMalformedAnswer)
	case a.Account == nil || a.Account.ID == "":
		return acctbroker.Key{}, fmt.Errorf("%w: the lookup answered no account id", ErrMalformedAnswer)
	}
	out := acctbroker.Key{
		AccountID:   a.Account.ID,
		PrincipalID: a.Principal.ID,
		KeyID:       a.Key.ID,
		Role:        a.Principal.Role,
		Products:    a.Key.Products,
		ExpiresAt:   a.Key.ExpiresAt,
		Suspended:   a.Key.Revoked,
		Cursor:      a.Cursor,
	}
	if a.Verdict != nil && a.Verdict.Error == "" {
		if !a.Verdict.known() {
			return acctbroker.Key{}, errUnknownVerdict
		}
		v := mapVerdict(*a.Verdict, a.Cursor)
		out.Verdict = &v
	}
	return out, nil
}

// LookupWallet answers the user who signs in with a wallet: their personal account and their principal there.
func (c *Client) LookupWallet(ctx context.Context, address string) (acctbroker.Key, error) {
	if !common.IsHexAddress(address) {
		return acctbroker.Key{}, errors.New("accounthttp: the wallet address is not an address")
	}
	type entry struct {
		Wallet string `json:"wallet"`
	}
	body := struct {
		Entries []entry `json:"entries"`
	}{Entries: []entry{{Wallet: strings.ToLower(common.HexToAddress(address).Hex())}}}
	var a struct {
		Verdicts []struct {
			wireVerdict
			Wallet string `json:"wallet"`
		} `json:"verdicts"`
		Cursor int64 `json:"cursor"`
	}
	err := c.call(ctx, http.MethodPost, "/v1/verdicts", nil, body, &a)
	var se *statusError
	// A service that names nobody by a wallet yet finds the entry malformed.
	if errors.As(err, &se) && (se.Status == http.StatusForbidden && se.Code == "missing_scope" || se.Status == http.StatusBadRequest) {
		return acctbroker.Key{}, fmt.Errorf("%w: %w", acctbroker.ErrWalletsNotAnswered, err)
	}
	if err != nil {
		return acctbroker.Key{}, err
	}
	if len(a.Verdicts) != 1 || !strings.EqualFold(a.Verdicts[0].Wallet, body.Entries[0].Wallet) {
		return acctbroker.Key{}, fmt.Errorf("%w: the verdict names another wallet than the one asked", ErrMalformedAnswer)
	}
	v := a.Verdicts[0].wireVerdict
	switch {
	case v.Error == "not_found":
		return acctbroker.Key{Cursor: a.Cursor}, fmt.Errorf("%w: nobody signs in with the wallet", acctbroker.ErrKeyUnknown)
	case v.Error != "":
		return acctbroker.Key{}, fmt.Errorf("accounthttp: the account service answered %s for the wallet", v.Error)
	case !v.known():
		return acctbroker.Key{}, errUnknownVerdict
	case v.AccountID == "" || v.PrincipalID == "" || v.KeyID != "":
		return acctbroker.Key{}, fmt.Errorf("%w: a wallet's verdict names its account, its principal and no key", ErrMalformedAnswer)
	}
	v.KeyID = acctbroker.WalletKeyID(v.AccountID, address)
	verdict := mapVerdict(v, a.Cursor)
	return acctbroker.Key{
		AccountID:   v.AccountID,
		PrincipalID: v.PrincipalID,
		KeyID:       v.KeyID,
		Role:        "owner",
		Products:    []string{"sandbox"},
		Cursor:      a.Cursor,
		Verdict:     &verdict,
	}, nil
}

func (c *Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	answers, err := c.Verdicts(ctx, []acctbroker.VerdictEntry{{AccountID: accountID, PrincipalID: principalID, KeyID: keyID}})
	if err != nil {
		return acctbroker.Verdict{}, err
	}
	return answers[0].Verdict, answers[0].Err
}

func (c *Client) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	if len(entries) == 0 || len(entries) > acctbroker.VerdictsAtOnce {
		return nil, fmt.Errorf("accounthttp: a verdict call has 1 to %d entries, not %d", acctbroker.VerdictsAtOnce, len(entries))
	}
	var body struct {
		Entries []wireEntry `json:"entries"`
	}
	for _, e := range entries {
		body.Entries = append(body.Entries, wireEntry{AccountID: e.AccountID, PrincipalID: e.PrincipalID, KeyID: acctbroker.RegisteredKeyID(e.KeyID)})
	}
	var a struct {
		Verdicts []wireVerdict `json:"verdicts"`
		Cursor   int64         `json:"cursor"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/verdicts", nil, body, &a); err != nil {
		return nil, err
	}
	if len(a.Verdicts) != len(entries) {
		return nil, fmt.Errorf("%w: %d entries were asked, %d verdicts came back", ErrMalformedAnswer, len(entries), len(a.Verdicts))
	}
	out := make([]acctbroker.VerdictAnswer, len(entries))
	for i, v := range a.Verdicts {
		switch {
		case v.AccountID != entries[i].AccountID || v.PrincipalID != entries[i].PrincipalID || v.KeyID != acctbroker.RegisteredKeyID(entries[i].KeyID):
			return nil, fmt.Errorf("%w: the verdict names another entry than the one asked", ErrMalformedAnswer)
		case v.Error != "":
			out[i].Err = fmt.Errorf("accounthttp: the account service answered %s for the entry", v.Error)
		case !v.known():
			out[i].Err = errUnknownVerdict
		default:
			v.KeyID = entries[i].KeyID
			out[i].Verdict = mapVerdict(v, a.Cursor)
		}
	}
	return out, nil
}
