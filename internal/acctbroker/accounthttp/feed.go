package accounthttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type wireEvent struct {
	Seq        int64           `json:"seq"`
	Kind       string          `json:"kind"`
	ID         string          `json:"id"`
	Verdict    *wireVerdict    `json:"verdict"`
	Suspension *wireSuspension `json:"suspension"`
}

type wireSuspension struct {
	AccountID string `json:"account_id"`
}

type GoneCursor struct {
	Head string
}

func (g *GoneCursor) Error() string {
	return "accounthttp: the feed goes on from cursor " + g.Head
}

func (c *Client) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	after := int64(0)
	if cursor != "" {
		n, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return nil, "", errors.New("accounthttp: the cursor is not a whole number")
		}
		after = n
	}
	query := url.Values{
		"after":   {strconv.FormatInt(after, 10)},
		"wait_ms": {"25000"},
	}
	var a struct {
		Events []wireEvent `json:"events"`
		Cursor *int64      `json:"cursor"`
	}
	err := c.call(ctx, http.MethodGet, "/v1/feed", query, nil, &a)
	if err != nil {
		return nil, "", goneError(err)
	}
	if a.Cursor == nil {
		return nil, "", fmt.Errorf("%w: the feed answered no cursor", ErrMalformedAnswer)
	}
	events := make([]acctbroker.AccountEvent, len(a.Events))
	for i, e := range a.Events {
		events[i] = mapEvent(e)
	}
	return events, strconv.FormatInt(*a.Cursor, 10), nil
}

func mapEvent(e wireEvent) acctbroker.AccountEvent {
	out := acctbroker.AccountEvent{Type: e.Kind}
	switch e.Kind {
	case "key":
		out.KeyID = e.ID
	case "principal":
		out.PrincipalID = e.ID
	case "account", "suspension":
		out.AccountID = e.ID
	case "verdict":
		out.AccountID = e.ID
		if e.Verdict != nil {
			out.PrincipalID = e.Verdict.PrincipalID
			out.KeyID = e.Verdict.KeyID
			out.Reason = e.Verdict.Reason
		}
	}
	return out
}

func (c *Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	body := struct {
		AccountID string `json:"account_id"`
	}{AccountID: accountID}
	var a struct {
		Reclaim string `json:"reclaim"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/reclaim:check", nil, body, &a); err != nil {
		return false, err
	}
	switch a.Reclaim {
	case "yes":
		return true, nil
	case "no", "not_now":
		return false, nil
	}
	return false, fmt.Errorf("%w: the reclaim check answered %q", ErrMalformedAnswer, a.Reclaim)
}

func goneError(err error) error {
	var se *statusError
	if !errors.As(err, &se) || se.Status != http.StatusGone {
		return err
	}
	var head struct {
		Head *int64 `json:"head"`
	}
	if json.Unmarshal(se.body, &head) != nil || head.Head == nil {
		return se
	}
	return fmt.Errorf("%w: %w", acctbroker.ErrFeedGone,
		&GoneCursor{Head: strconv.FormatInt(*head.Head, 10)})
}
