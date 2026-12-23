package acctusage

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
)

const checkinAnswerLimit = 16 * 1024

type CheckinDeps struct {
	SignKey        *ecdsa.PrivateKey
	OwnAppID       string
	BrokerAppID    string
	BrokerURL      string
	PublicURL      string
	Mock           bool
	Alerter        alert.Alerter
	TLSPins        func(context.Context) ([]string, error)
	Now            func() time.Time
	Log            *zap.Logger
	Timeout        time.Duration
	RetryInterval  time.Duration
	SteadyInterval time.Duration
	SilenceAfter   time.Duration
}

// CheckinState is the last answer of the broker, and what has gone wrong since.
type CheckinState struct {
	State    string `json:"state"`
	Note     string `json:"note"`
	At       int64  `json:"at"`
	Error    string `json:"error,omitempty"`
	FailedAt int64  `json:"failed_at,omitempty"`
}

type Checkin struct {
	deps           CheckinDeps
	cache          clientCache
	mu             sync.Mutex
	seen           CheckinState
	lastLogged     string
	started        time.Time
	lastSuccess    time.Time
	silenceAlerted bool
}

// checkinFailure: the dashboard and the alert say one thing, the log has the cause too.
type checkinFailure struct {
	says  string
	cause error
}

func NewCheckin(d CheckinDeps) *Checkin {
	if d.Timeout == 0 {
		d.Timeout = 45 * time.Second
	}
	if d.RetryInterval == 0 {
		d.RetryInterval = time.Minute
	}
	if d.SteadyInterval == 0 {
		d.SteadyInterval = 10 * time.Minute
	}
	if d.SilenceAfter == 0 {
		d.SilenceAfter = time.Hour
	}
	return &Checkin{deps: d}
}

func (c *Checkin) State() CheckinState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

type checkinBody struct {
	URL string `json:"url"`
}

type checkinAnswerBody struct {
	State string `json:"state"`
	Note  string `json:"note"`
}

func sanitizeNote(note string) string {
	var b strings.Builder
	for _, r := range note {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	runes := []rune(b.String())
	if len(runes) > 200 {
		runes = runes[:200]
	}
	return string(runes)
}

func validCheckinState(state string) bool {
	switch state {
	case "listed", "pending", "suspended", "stopped":
		return true
	}
	return false
}

func (c *Checkin) call(ctx context.Context) bool {
	state, note, failure := c.ask(ctx)
	if ctx.Err() != nil {
		return false
	}
	if failure != nil {
		c.recordFailure(failure)
		return false
	}
	c.recordAnswer(ctx, state, note)
	return true
}

func (c *Checkin) ask(ctx context.Context) (state, note string, failure *checkinFailure) {
	ctx, cancel := context.WithTimeout(ctx, c.deps.Timeout)
	defer cancel()
	raw, err := json.Marshal(checkinBody{URL: c.deps.PublicURL})
	if err != nil {
		return "", "", &checkinFailure{"the check-in cannot be written", err}
	}
	client, err := pinnedClient(ctx, c.deps.Timeout, c.deps.Mock, c.deps.TLSPins, &c.cache)
	if err != nil {
		return "", "", &checkinFailure{"the broker's identity cannot be read", err}
	}
	req, err := appSignedRequest(ctx, c.deps.SignKey, c.deps.OwnAppID, c.deps.BrokerAppID, c.deps.BrokerURL,
		http.MethodPost, "/v1/checkin", raw, []byte("{}"), c.deps.Now())
	if err != nil {
		return "", "", &checkinFailure{"the check-in cannot be written", err}
	}
	resp, err := client.Do(req)
	switch {
	case errors.Is(err, appauth.ErrTLSPinMismatch):
		return "", "", &checkinFailure{"another machine answers in the broker's place: it has another TLS key", err}
	case err != nil:
		return "", "", &checkinFailure{"the broker does not answer", err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", &checkinFailure{says: "the broker refused it: " + strconv.Itoa(resp.StatusCode)}
	}
	answerBytes, err := io.ReadAll(io.LimitReader(resp.Body, checkinAnswerLimit+1))
	var answer checkinAnswerBody
	if err != nil || len(answerBytes) > checkinAnswerLimit || json.Unmarshal(answerBytes, &answer) != nil || !validCheckinState(answer.State) {
		return "", "", &checkinFailure{"the answer cannot be read", err}
	}
	return answer.State, sanitizeNote(answer.Note), nil
}

func (c *Checkin) recordFailure(failure *checkinFailure) {
	c.mu.Lock()
	c.seen.Error, c.seen.FailedAt = failure.says, c.deps.Now().Unix()
	c.mu.Unlock()
	c.logChange("failed: "+failure.says, failure.cause)
}

var pauseAlerts = map[string]struct {
	kind    alert.Kind
	message string
}{
	"suspended": {alert.KindBrokerSuspendedUs, "acctusage: the broker suspended this provider, it gets no new sandboxes"},
	"stopped":   {alert.KindBrokerStoppedUs, "acctusage: the broker's admin stopped this provider, it gets no new sandboxes"},
}

func (c *Checkin) recordAnswer(ctx context.Context, state, note string) {
	now := c.deps.Now()
	c.mu.Lock()
	changed := c.seen.State != state || c.seen.Note != note
	c.seen = CheckinState{State: state, Note: note, At: now.Unix()}
	c.lastSuccess = now
	c.silenceAlerted = false
	c.mu.Unlock()
	c.logChange(state+": "+note, nil)
	if pause, ok := pauseAlerts[state]; ok && changed {
		c.deps.Alerter.Notify(ctx, pause.kind, alert.SeverityCritical, pause.message,
			map[string]any{"state": state, "note": note, "event": strconv.FormatInt(now.Unix(), 10)})
	}
}

func (c *Checkin) logChange(what string, cause error) {
	c.mu.Lock()
	same := c.lastLogged == what
	c.lastLogged = what
	seen := c.seen
	c.mu.Unlock()
	if !same {
		c.deps.Log.Info("acctusage: check-in changed",
			zap.String("state", seen.State), zap.String("note", seen.Note), zap.String("error", seen.Error), zap.NamedError("cause", cause))
	}
}

func (c *Checkin) Run(ctx context.Context) {
	c.mu.Lock()
	c.started = c.deps.Now()
	c.mu.Unlock()
	for {
		wait := c.deps.SteadyInterval
		if !c.call(ctx) {
			c.silenceCheck(ctx)
			wait = c.deps.RetryInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Checkin) silenceCheck(ctx context.Context) {
	c.mu.Lock()
	last := c.lastSuccess
	if c.started.After(last) {
		last = c.started
	}
	silent := c.deps.Now().Sub(last)
	due := !c.silenceAlerted && silent >= c.deps.SilenceAfter
	if due {
		c.silenceAlerted = true
	}
	failure := c.seen.Error
	c.mu.Unlock()
	if due && ctx.Err() == nil {
		c.deps.Alerter.Notify(ctx, alert.KindCheckinSilent, alert.SeverityCritical,
			"acctusage: no check-in with the broker has succeeded for too long", map[string]any{"silent_secs": int64(silent.Seconds()), "error": failure})
	}
}
