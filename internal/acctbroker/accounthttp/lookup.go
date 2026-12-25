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

func (c *Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	body := struct {
		Entries []wireEntry `json:"entries"`
	}{Entries: []wireEntry{{AccountID: accountID, PrincipalID: principalID, KeyID: keyID}}}
	var a struct {
		Verdicts []wireVerdict `json:"verdicts"`
		Cursor   int64         `json:"cursor"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/verdicts", nil, body, &a); err != nil {
		return acctbroker.Verdict{}, err
	}
	if len(a.Verdicts) != 1 {
		return acctbroker.Verdict{}, fmt.Errorf("%w: one entry was asked, %d verdicts came back",
			ErrMalformedAnswer, len(a.Verdicts))
	}
	v := a.Verdicts[0]
	if v.AccountID != accountID || v.PrincipalID != principalID || v.KeyID != keyID {
		return acctbroker.Verdict{}, fmt.Errorf("%w: the verdict names another entry than the one asked",
			ErrMalformedAnswer)
	}
	if v.Error != "" {
		return acctbroker.Verdict{}, fmt.Errorf("accounthttp: the account service answered %s for the entry",
			v.Error)
	}
	if !v.known() {
		return acctbroker.Verdict{}, errUnknownVerdict
	}
	return mapVerdict(v, a.Cursor), nil
}
