package accounthttp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

var (
	RegisterRetrySoon = 30 * time.Second
	RegisterRetryLate = 5 * time.Minute
	ReregisterEvery   = time.Minute
	registerLimit     = 15 * time.Second
)

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (c *Client) KeepRegistered(ctx context.Context, alert func(status int, code, message string)) {
	for ctx.Err() == nil {
		wait, err := c.registerOnce(ctx, alert)
		now := time.Now()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			c.wantReregistration()
			if !c.awaitReregistration(ctx, now.Add(ReregisterEvery)) {
				return
			}
			continue
		}
		if c.OnWaiting != nil {
			c.OnWaiting(err, wait)
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

func (c *Client) awaitReregistration(ctx context.Context, eligible time.Time) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-c.rereg:
		}
		if !time.Now().Before(eligible) {
			c.wantReregistration()
			return true
		}
		if !sleepCtx(ctx, time.Until(eligible)) {
			return false
		}
		c.wantReregistration()
		return true
	}
}

func (c *Client) registerOnce(ctx context.Context, alert func(status int, code, message string)) (
	time.Duration, error) {
	body := struct {
		AppID string `json:"app_id"`
	}{AppID: c.appID}
	var a struct {
		Product   string   `json:"product"`
		Name      string   `json:"name"`
		AppID     string   `json:"app_id"`
		AppSigner string   `json:"app_signer"`
		Scopes    []string `json:"scopes"`
	}
	limited, cancel := context.WithTimeout(ctx, registerLimit)
	defer cancel()
	err := c.call(limited, http.MethodPost, "/v1/apps:register", nil, body, &a)
	if err != nil {
		if ctx.Err() != nil {
			return 0, err
		}
		var se *statusError
		switch {
		case errors.As(err, &se):
			if se.Status >= 500 || se.Status == http.StatusTooManyRequests ||
				se.Status == http.StatusForbidden && se.Code == "not_attested" {
				return RegisterRetrySoon, err
			}
			if alert != nil {
				alert(se.Status, se.Code, se.Message)
			}
			return RegisterRetryLate, err
		case errors.Is(err, ErrMalformedAnswer):
			if alert != nil {
				alert(200, "", "what answers at ACCOUNT_URL is not the account service")
			}
			return RegisterRetryLate, err
		}
		return RegisterRetrySoon, err
	}
	own := strings.ToLower(crypto.PubkeyToAddress(c.key.PublicKey).Hex())
	hasLookup, hasUsage := false, false
	for _, s := range a.Scopes {
		if s == "lookup" {
			hasLookup = true
		}
		if s == "usage" {
			hasUsage = true
		}
	}
	wrong := ""
	switch {
	case !strings.EqualFold(strings.TrimPrefix(a.AppSigner, "0x"), strings.TrimPrefix(own, "0x")):
		wrong = "the account service's answer names another app signer"
	case !hasLookup:
		wrong = "the account service's answer lacks the lookup scope"
	case !hasUsage:
		wrong = "the account service's answer lacks the usage scope"
	}
	if wrong != "" {
		if alert != nil {
			alert(200, "", wrong)
		}
		return RegisterRetryLate, errors.New(wrong)
	}
	c.generation.Add(1)
	if c.OnRegistered != nil {
		c.OnRegistered(a.Product, a.Scopes)
	}
	return 0, nil
}
