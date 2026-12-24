package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"
)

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

func (b *Broker) callWithLimit(key string, limit time.Duration, ctx context.Context, launch func(context.Context) (int, []byte, error)) (providerCall, bool) {
	for {
		existing, loaded := b.actionInflight.LoadOrStore(key, &inflightProviderCall{done: make(chan struct{})})
		c := existing.(*inflightProviderCall)
		if loaded {
			select {
			case <-c.done:
				return c.res, true
			case <-time.After(limit):
				return providerCall{}, false
			}
		}
		go func() {
			c.res.status, c.res.body, c.res.err = launch(ctx)
			b.actionInflight.CompareAndDelete(key, c)
			close(c.done)
		}()
		select {
		case <-c.done:
			return c.res, true
		case <-time.After(limit):
			return providerCall{}, false
		}
	}
}

func (b *Broker) serveUserStop(w http.ResponseWriter, r *http.Request, uc *userContext, id string, order *Order) {
	if err := b.Store.AskStop(r.Context(), order.ID, b.Now().Unix()); err != nil {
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
	saveCtx := context.WithoutCancel(r.Context())
	res, inTime := b.callWithLimit("stop:"+order.ID, stopAnswerLimit, saveCtx, func(ctx context.Context) (int, []byte, error) {
		return b.ProviderGateway.Forward(ctx, listing, http.MethodPost, forwardPath, []byte{}, payloadJSON)
	})
	if inTime && res.err == nil && (res.status/100 == 2 || res.status == http.StatusNotFound) {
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
