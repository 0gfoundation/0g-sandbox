package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.uber.org/zap"
)

// stopAnswerLimit is how long a stop or a delete takes at most to be answered.
var stopAnswerLimit = 10 * time.Second

type providerCall struct {
	status int
	body   []byte
	err    error
}

type inflightProviderCall struct {
	done chan struct{}
	res  providerCall
}

// callUntil waits for the provider's answer to a call until answerBy, with a zero answerBy as long as the call takes; the
// call itself goes on. While one with the same key is on its way no second one is sent: whoever asks again waits for that one.
func (b *Broker) callUntil(ctx context.Context, key string, answerBy time.Time, launch func(context.Context) (int, []byte, error)) (providerCall, bool) {
	entry, onItsWay := b.actionInflight.LoadOrStore(key, &inflightProviderCall{done: make(chan struct{})})
	c := entry.(*inflightProviderCall)
	if !onItsWay {
		go func() {
			c.res.status, c.res.body, c.res.err = launch(ctx)
			b.actionInflight.CompareAndDelete(key, c)
			close(c.done)
		}()
	}
	var late <-chan time.Time
	if !answerBy.IsZero() {
		late = time.After(time.Until(answerBy))
	}
	select {
	case <-c.done:
		return c.res, true
	case <-late:
		return providerCall{}, false
	}
}

// settled says whether a stop or a delete is over with this answer: it was taken on, or the provider's own program (it speaks JSON)
// knows no such sandbox.
func settled(status int, body []byte, err error) bool {
	if err != nil || status != http.StatusNotFound {
		return err == nil && status/100 == 2
	}
	_, _, ok := parsedJSONBody(status, body)
	return ok
}

func (b *Broker) serveUserStop(w http.ResponseWriter, r *http.Request, uc *userContext, id string, order *Order, answerBy time.Time) {
	nth, err := b.Store.AskStop(r.Context(), order.ID, b.Now().Unix())
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	listing, err := b.Store.GetListing(r.Context(), order.ProviderAppID)
	if err != nil {
		w.WriteHeader(http.StatusAccepted)
		w.Write(writeJSON(0, map[string]any{"id": id, "state": "stopping"}))
		return
	}
	payloadJSON, _ := json.Marshal(map[string]any{
		"account_id":   uc.key.AccountID,
		"principal_id": uc.key.PrincipalID,
		"key_id":       uc.key.KeyID,
	})
	forwardPath := "/api/sandbox/" + url.PathEscape(id) + "/stop"
	key := "stop:" + order.ID + ":" + strconv.FormatInt(nth, 10)
	res, inTime := b.callUntil(r.Context(), key, answerBy, func(ctx context.Context) (int, []byte, error) {
		status, respBody, err := b.ProviderGateway.Forward(ctx, listing, http.MethodPost, forwardPath, []byte{}, payloadJSON)
		if settled(status, respBody, err) {
			if cerr := b.Store.ConfirmStop(ctx, order.ID, nth, b.Now().Unix()); cerr != nil {
				zap.L().Warn("could not note that a stop was taken on", zap.String("order", order.ID), zap.Error(cerr))
			}
		}
		return status, respBody, err
	})
	if inTime && settled(res.status, res.body, res.err) {
		b.writeProviderActionAnswer(w, r.Context(), uc, id, order, res.status, res.body, r.Method != http.MethodGet)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	w.Write(writeJSON(0, map[string]any{"id": id, "state": "stopping"}))
}

func (b *Broker) writeProviderActionAnswer(w http.ResponseWriter, ctx context.Context, uc *userContext, id string, order *Order, status int, respBody []byte, nonGet bool) {
	if status == http.StatusUnauthorized {
		zap.L().Error("a provider refuses the broker's signature", zap.String("provider", order.ProviderAppID), zap.ByteString("answer", respBody[:min(len(respBody), 300)]))
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	out, errAnswer, ok := parsedJSONBody(status, respBody)
	if !ok {
		if nonGet && status >= 200 && status < 300 {
			fresh, ferr := b.findOrderForAccount(ctx, uc.key.AccountID, id)
			if ferr != nil {
				fresh, ferr = b.Store.GetOrder(ctx, order.ID)
			}
			if ferr == nil && fresh.SandboxID != "" {
				w.WriteHeader(http.StatusOK)
				w.Write(brokerOrderView(fresh))
				return
			}
		}
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	if errAnswer || status >= 400 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(out)
		return
	}
	if status >= 200 && status < 300 {
		merged := sandboxFields(respBody)
		merged["id"] = order.SandboxID
		merged["cpu"], merged["memory"], merged["disk"] = order.CPU, order.MemGB, order.DiskGB
		w.WriteHeader(status)
		w.Write(writeJSON(0, merged))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(out)
}
