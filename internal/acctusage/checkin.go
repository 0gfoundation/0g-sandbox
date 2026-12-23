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
	deps             CheckinDeps
	cache            clientCache
	mu               sync.Mutex
	state            string
	note             string
	at               int64
	errText          string
	lastLogged       string
	lastStateAlerted string
	startedAt        int64
	lastSuccessAt    int64
	silenceAlerted   bool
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
	if c.deps.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.deps.Timeout)
		defer cancel()
	}
	raw, err := json.Marshal(checkinBody{URL: c.deps.PublicURL})
	if err != nil {
		return false
	}
	client, err := pinnedClient(ctx, c.deps.Mock, c.deps.TLSPins, &c.cache)
	if err != nil {
		c.recordFailure(ctx, "the broker's identity cannot be read")
		return false
	}
	req, err := appSignedRequest(ctx, c.deps.SignKey, c.deps.OwnAppID, c.deps.BrokerAppID, c.deps.BrokerURL,
		http.MethodPost, "/v1/checkin", raw, []byte("{}"), c.deps.Now())
	if err != nil {
		c.recordFailure(ctx, "the broker's identity cannot be read")
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		c.recordFailure(ctx, "the broker does not answer")
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.recordFailure(ctx, "the broker refused it: "+strconv.Itoa(resp.StatusCode))
		return false
	}
	answerBytes, err := io.ReadAll(io.LimitReader(resp.Body, checkinAnswerLimit+1))
	if err != nil {
		c.recordFailure(ctx, "the answer cannot be read")
		return false
	}
	var answer checkinAnswerBody
	if len(answerBytes) > checkinAnswerLimit || json.Unmarshal(answerBytes, &answer) != nil || !validCheckinState(answer.State) {
		c.recordFailure(ctx, "the answer cannot be read")
		return false
	}
	c.recordAnswer(ctx, answer.State, sanitizeNote(answer.Note))
	return true
}

func (c *Checkin) recordFailure(ctx context.Context, errText string) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	c.errText = errText
	c.mu.Unlock()
	c.noteChange(ctx)
}

func (c *Checkin) recordAnswer(ctx context.Context, state, note string) {
	c.mu.Lock()
	c.errText = ""
	c.state = state
	c.note = note
	c.at = c.deps.Now().Unix()
	c.lastSuccessAt = c.at
	c.silenceAlerted = false
	needAlert := state == "suspended" || state == "stopped"
	pendingAlert := needAlert && c.lastStateAlerted != state
	if pendingAlert {
		c.lastStateAlerted = state
	} else if !needAlert {
		c.lastStateAlerted = ""
	}
	c.mu.Unlock()
	c.noteChange(ctx)
	if pendingAlert {
		c.deps.Alerter.Notify(ctx, alert.Kind("provider_paused"), alert.SeverityCritical,
			"acctusage: the broker paused the provider", map[string]any{"state": state, "note": note})
	}
}

func (c *Checkin) noteChange(ctx context.Context) {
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
	c.startedAt = c.deps.Now().Unix()
	c.mu.Unlock()
	c.call(ctx)
	lastOK := true
	for {
		interval := c.deps.RetryInterval
		if lastOK && c.lastSuccessAt != 0 {
			interval = c.deps.SteadyInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		lastOK = c.call(ctx)
		if !lastOK {
			c.silenceCheck(ctx)
		}
	}
}

func (c *Checkin) silenceCheck(ctx context.Context) {
	now := c.deps.Now().Unix()
	c.mu.Lock()
	last := c.lastSuccessAt
	if c.startedAt > last {
		last = c.startedAt
	}
	elapsed := now - last
	quiet := c.silenceAlerted
	c.silenceAlerted = true
	c.mu.Unlock()
	if !quiet && c.deps.SilenceAfter > 0 && elapsed >= int64(c.deps.SilenceAfter.Seconds()) {
		c.deps.Alerter.Notify(ctx, alert.Kind("provider_paused"), alert.SeverityCritical,
			"acctusage: no check-in with the broker has succeeded", map[string]any{"since": elapsed})
	}
}
