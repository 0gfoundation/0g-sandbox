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
	registerRetrySoon = 30 * time.Second
	registerRetryLate = 5 * time.Minute
	reregisterEvery   = time.Minute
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
		wait, ok := c.registerOnce(ctx, alert)
		now := time.Now()
		if ctx.Err() != nil {
			return
		}
		if ok {
			c.wantReregistration()
			if !c.awaitReregistration(ctx, now.Add(reregisterEvery)) {
				return
			}
			continue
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
	time.Duration, bool) {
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
	err := c.call(ctx, http.MethodPost, "/v1/apps:register", nil, body, &a)
	if err != nil {
		if ctx.Err() != nil {
			return 0, false
		}
		var se *statusError
		if errors.As(err, &se) {
			switch {
			case se.Status == http.StatusForbidden && se.Code == "not_attested",
				se.Status == http.StatusTooManyRequests,
				se.Status == http.StatusServiceUnavailable,
				se.Status >= 500:
				return registerRetrySoon, false
			case se.Status >= 400 && se.Status < 500:
				if alert != nil {
					alert(se.Status, se.Code, se.Message)
				}
				return registerRetryLate, false
			}
			return registerRetrySoon, false
		}
		return registerRetrySoon, false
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
	switch {
	case !strings.EqualFold(strings.TrimPrefix(a.AppSigner, "0x"), strings.TrimPrefix(own, "0x")):
		if alert != nil {
			alert(200, "", "the account service's answer names another app signer")
		}
		return registerRetryLate, false
	case !hasLookup:
		if alert != nil {
			alert(200, "", "the account service's answer lacks the lookup scope")
		}
		return registerRetryLate, false
	case !hasUsage:
		if alert != nil {
			alert(200, "", "the account service's answer lacks the usage scope")
		}
		return registerRetryLate, false
	}
	c.generation.Add(1)
	if c.OnRegistered != nil {
		c.OnRegistered(a.Product, a.Scopes)
	}
	return 0, true
}
