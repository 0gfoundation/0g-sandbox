package acctusage

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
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

type CheckinState struct {
	State string `json:"state"`
	Note  string `json:"note"`
	At    int64  `json:"at"`
	Error string `json:"error,omitempty"`
}

type Checkin struct {
	deps           CheckinDeps
	cache          clientCache
	mu             sync.Mutex
	state          string
	note           string
	at             int64
	errText        string
	lastLogged     string
	started        time.Time
	lastSuccess    time.Time
	silenceAlerted bool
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
	return &Checkin{deps: d, lastLogged: "\x00none"}
}

func (c *Checkin) State() CheckinState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CheckinState{State: c.state, Note: c.note, At: c.at, Error: c.errText}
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
	if failure != "" {
		c.recordFailure(failure)
		return false
	}
	c.recordAnswer(ctx, state, note)
	return true
}

func (c *Checkin) ask(ctx context.Context) (state, note, failure string) {
	ctx, cancel := context.WithTimeout(ctx, c.deps.Timeout)
	defer cancel()
	raw, err := json.Marshal(checkinBody{URL: c.deps.PublicURL})
	if err != nil {
		return "", "", "the check-in cannot be written"
	}
	client, err := pinnedClient(ctx, c.deps.Timeout, c.deps.Mock, c.deps.TLSPins, &c.cache)
	if err != nil {
		return "", "", "the broker's identity cannot be read"
	}
	req, err := appSignedRequest(ctx, c.deps.SignKey, c.deps.OwnAppID, c.deps.BrokerAppID, c.deps.BrokerURL,
		http.MethodPost, "/v1/checkin", raw, []byte("{}"), c.deps.Now())
	if err != nil {
		return "", "", "the check-in cannot be written"
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "the broker does not answer"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "the broker refused it: " + strconv.Itoa(resp.StatusCode)
	}
	answerBytes, err := io.ReadAll(io.LimitReader(resp.Body, checkinAnswerLimit+1))
	var answer checkinAnswerBody
	if err != nil || len(answerBytes) > checkinAnswerLimit || json.Unmarshal(answerBytes, &answer) != nil || !validCheckinState(answer.State) {
		return "", "", "the answer cannot be read"
	}
	return answer.State, sanitizeNote(answer.Note), ""
}

func (c *Checkin) recordFailure(errText string) {
	c.mu.Lock()
	c.errText = errText
	c.mu.Unlock()
	c.noteChange()
}

var pauseAlerts = map[string]struct {
	kind    alert.Kind
	message string
}{
	"suspended": {alert.KindBrokerSuspendedUs, "acctusage: the broker suspended this provider, it gets no new sandboxes"},
	"stopped":   {alert.KindBrokerStoppedUs, "acctusage: the broker's admin stopped this provider, it gets no new sandboxes"},
}

func (c *Checkin) recordAnswer(ctx context.Context, state, note string) {
	c.mu.Lock()
	now := c.deps.Now()
	changed := c.state != state
	c.errText = ""
	c.state = state
	c.note = note
	c.at = now.Unix()
	c.lastSuccess = now
	c.silenceAlerted = false
	c.mu.Unlock()
	c.noteChange()
	if pause, ok := pauseAlerts[state]; ok && changed {
		c.deps.Alerter.Notify(ctx, pause.kind, alert.SeverityCritical, pause.message, map[string]any{"state": state, "note": note})
	}
}

func (c *Checkin) noteChange() {
	c.mu.Lock()
	mark := ""
	if c.errText != "" {
		mark = "err:" + c.errText
	} else {
		mark = "ok:" + c.state
	}
	same := c.lastLogged == mark
	state, note, errText := c.state, c.note, c.errText
	c.lastLogged = mark
	c.mu.Unlock()
	if same {
		return
	}
	c.deps.Log.Info("acctusage: check-in changed",
		zap.String("state", state), zap.String("note", note), zap.String("error", errText))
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
	failure := c.errText
	c.mu.Unlock()
	if due && ctx.Err() == nil {
		c.deps.Alerter.Notify(ctx, alert.KindCheckinSilent, alert.SeverityCritical,
			"acctusage: no check-in with the broker has succeeded for too long", map[string]any{"silent_secs": int64(silent.Seconds()), "error": failure})
	}
}
