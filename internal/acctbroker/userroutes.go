package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
)

func (b *Broker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/listings", b.serveListingSubmit)
	mux.HandleFunc("DELETE /v1/listings/{app_id}", b.serveDelisting)
	mux.HandleFunc("GET /v1/listings", b.serveListingList)
	mux.HandleFunc("POST /v1/usage", b.serveUsageReport)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`ok`))
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) {
		w.Write(writeJSON(http.StatusOK, map[string]any{"app_id": b.AppID, "signer": strings.ToLower(b.SignerAddress.Hex())}))
	})
	mux.HandleFunc("POST /api/sandbox", b.serveCreate)
	mux.HandleFunc("GET /api/sandbox", b.serveListSandboxes)
	mux.HandleFunc("GET /api/sandbox/{id}", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/start", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/stop", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/archive", b.serveSandboxAction)
	mux.HandleFunc("DELETE /api/sandbox/{id}", b.serveSandboxAction)
	return withForbiddenDefault(mux)
}

func withForbiddenDefault(next *http.ServeMux) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, pattern := next.Handler(r)
		if pattern == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (b *Broker) serveListingSubmit(w http.ResponseWriter, r *http.Request) {
	body, err := readAll(r)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	resp := b.HandleListingSubmit(r.Context(), body, r.Header.Get("X-Owner-Signature"))
	var m map[string]any
	json.Unmarshal(resp, &m)
	status, _ := m["status"].(float64)
	w.WriteHeader(int(status))
	w.Write(resp)
}

func (b *Broker) serveDelisting(w http.ResponseWriter, r *http.Request) {
	body, err := readAll(r)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	resp, err2 := b.HandleDelisting(r.Context(), r.PathValue("app_id"), body, r.Header.Get("X-Owner-Signature"))
	if err2 != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var m map[string]any
	json.Unmarshal(resp, &m)
	status, _ := m["status"].(float64)
	w.WriteHeader(int(status))
}

func (b *Broker) serveListingList(w http.ResponseWriter, r *http.Request) {
	resp, err := b.ListPublicListings(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Write(resp)
}

type userContext struct {
	address string
	key     Key
	verdict Verdict
}

func (b *Broker) authenticate(w http.ResponseWriter, r *http.Request, bodyLimit int64) (*userContext, []byte, bool) {
	body, err := readAllLimit(r, bodyLimit)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return nil, nil, false
		}
		w.WriteHeader(http.StatusBadRequest)
		return nil, nil, false
	}
	addr, _, err := b.AuthenticateUser(r, body)
	if errors.Is(err, appauth.ErrMixedAuth) {
		w.WriteHeader(http.StatusBadRequest)
		return nil, nil, false
	}
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return nil, nil, false
	}
	address := strings.ToLower(addr.Hex())
	key, err := b.Accounts.LookupKey(r.Context(), address)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return nil, nil, false
	}
	now := b.Now().Unix()
	if !keyUsableNow(key, now) {
		if err := b.Store.SetKeyUsable(r.Context(), key.KeyID, false, b.Now().Unix()); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return nil, nil, false
		}
		w.WriteHeader(http.StatusForbidden)
		return nil, nil, false
	}
	return &userContext{address: address, key: key}, body, true
}

func (b *Broker) serveCreate(w http.ResponseWriter, r *http.Request) {
	uc, body, ok := b.authenticate(w, r, createBodyLimit)
	if !ok {
		return
	}
	resp, status := b.handleCreate(r.Context(), uc, body)
	w.WriteHeader(status)
	w.Write(resp)
}

const createSizeError = "the create must name a snapshot; size comes from the provider's snapshot and only the optional size selector is accepted"

var refusedCreateFields = map[string]bool{"cpu": true, "mem_gb": true, "disk_gb": true, "memory": true, "disk": true}

var brokerCreateFields = map[string]bool{"provider_app_id": true, "providers": true, "max_rate": true, "size": true, "max_hourly_micros": true}

var providerCreateFields = map[string]bool{
	"snapshot": true, "name": true, "env": true, "labels": true, "sealed": true, "seal_id": true, "publicPorts": true,
	"user": true, "target": true, "networkBlockAll": true, "networkAllowList": true,
}

func createFieldCheck(body []byte) (string, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", false
	}
	for name := range fields {
		if refusedCreateFields[name] {
			return name, true
		}
	}
	raw, ok := fields["snapshot"]
	if !ok {
		return "snapshot", true
	}
	var snap string
	if err := json.Unmarshal(raw, &snap); err != nil || snap == "" {
		return "snapshot", true
	}
	if nameRaw, has := fields["name"]; has {
		var name string
		if err := json.Unmarshal(nameRaw, &name); err != nil || strings.Contains(name, ".") {
			return "name", true
		}
	}
	return "", false
}

func splitCreateBody(body []byte) (createRequest, []byte, string, error) {
	var req createRequest
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return req, nil, "", err
	}
	brokerPart := map[string]json.RawMessage{}
	names := make([]string, 0, len(fields))
	for name, raw := range fields {
		switch {
		case brokerCreateFields[name]:
			brokerPart[name] = raw
		case providerCreateFields[name]:
			names = append(names, name)
		default:
			return req, nil, name, nil
		}
	}
	for _, name := range []string{"snapshot", "sealed"} {
		if raw, ok := fields[name]; ok {
			brokerPart[name] = raw
		}
	}
	brokerJSON, err := json.Marshal(brokerPart)
	if err != nil {
		return req, nil, "", err
	}
	if err := strictDecode(brokerJSON, &req); err != nil {
		return req, nil, "", err
	}
	sort.Strings(names)
	var forward bytes.Buffer
	forward.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			forward.WriteByte(',')
		}
		key, _ := json.Marshal(name)
		forward.Write(key)
		forward.WriteByte(':')
		forward.Write(bytes.TrimSpace(fields[name]))
	}
	forward.WriteByte('}')
	return req, forward.Bytes(), "", nil
}

func (b *Broker) handleCreate(ctx context.Context, uc *userContext, body []byte) ([]byte, int) {
	if name, refused := createFieldCheck(body); refused {
		if name == "name" {
			return writeJSON(http.StatusBadRequest, map[string]any{"error": "name must not contain a dot", "field": name}), http.StatusBadRequest
		}
		return writeJSON(http.StatusBadRequest, map[string]any{"error": createSizeError, "field": name}), http.StatusBadRequest
	}
	req, forwardBody, unknown, err := splitCreateBody(body)
	if err != nil {
		return statusBody(http.StatusBadRequest), http.StatusBadRequest
	}
	if unknown != "" {
		return writeJSON(http.StatusBadRequest, map[string]any{"error": "field is not accepted in a create", "field": unknown}), http.StatusBadRequest
	}
	verdict, err := b.Accounts.Verdict(ctx, uc.key.AccountID, uc.key.PrincipalID, uc.key.KeyID)
	if err != nil {
		return statusBody(http.StatusServiceUnavailable), http.StatusServiceUnavailable
	}
	b.seedTripleVerdict(ctx, uc.key, verdict)
	if !verdict.Serve {
		return writeJSON(http.StatusForbidden, map[string]any{"error": "verdict", "reason": verdict.Reason}), http.StatusForbidden
	}
	now := b.Now().Unix()
	snaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		return statusBody(http.StatusInternalServerError), http.StatusInternalServerError
	}
	cands, counts := b.candidates(ctx, req, snaps)
	if len(cands) == 0 {
		return writeJSON(http.StatusConflict, map[string]any{"error": "no_provider", "excluded": counts}), http.StatusConflict
	}
	if req.ProviderAppID != "" {
		cands = cands[:1]
	} else if len(cands) > 3 {
		cands = cands[:3]
	}
	type providerResp struct {
		ID     string `json:"id"`
		CPU    int64  `json:"cpu"`
		Memory int64  `json:"memory"`
		Disk   int64  `json:"disk"`
	}
	var lastStatus int
	for i, cand := range cands {
		cost, ok := checkedPrecheckCost(cand.CPU, cand.MemGB, cand.DiskGB, &cand.Rate)
		covered := ok
		if covered {
			for _, sc := range verdict.Scopes {
				if sc.LeftMicros != nil && *sc.LeftMicros < cost {
					covered = false
				}
			}
		}
		if !covered {
			return writeJSON(http.StatusForbidden, map[string]any{"error": "insufficient_balance"}), http.StatusForbidden
		}
		orderID := b.orderIDs()
		order := &Order{
			ID: orderID, ProviderAppID: cand.AppID, AccountID: uc.key.AccountID,
			PrincipalID: uc.key.PrincipalID, KeyID: uc.key.KeyID,
			CPU: cand.CPU, MemGB: cand.MemGB, DiskGB: cand.DiskGB,
			Rate: cand.Rate, State: OrderPlacing,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := b.Store.CreateOrder(ctx, order); err != nil {
			return statusBody(http.StatusInternalServerError), http.StatusInternalServerError
		}
		sentAt := b.Now().Unix()
		held, err := b.Store.ClaimOrderWork(ctx, orderID, sentAt+int64(orderClaimSpan/time.Second), sentAt)
		if err != nil || !held {
			return statusBody(http.StatusInternalServerError), http.StatusInternalServerError
		}
		payload, _ := json.Marshal(map[string]any{
			"account_id":   uc.key.AccountID,
			"principal_id": uc.key.PrincipalID,
			"key_id":       uc.key.KeyID,
			"order_id":     orderID,
			"rate":         cand.Rate,
		})
		if err := b.Store.SavePlacingForward(ctx, orderID, cand.AppID, forwardBody, payload, sentAt); err != nil {
			return statusBody(http.StatusInternalServerError), http.StatusInternalServerError
		}
		status, respBody, err := b.ProviderGateway.Forward(ctx, &cand.Listing, http.MethodPost, "/api/sandbox", forwardBody, payload)
		lastStatus = status
		if err != nil {
			status = 0
			saveCtx := context.WithoutCancel(ctx)
			if errors.Is(err, errLookupTimedOut) {
				b.Store.ReleaseOrderWork(saveCtx, orderID)
				return statusBody(http.StatusServiceUnavailable), http.StatusServiceUnavailable
			}
			if errors.Is(err, ErrRequestUnsent) {
				if cerr := b.Store.SetOrderForward(saveCtx, orderID, OrderAbandoned, now); cerr != nil {
					zap.L().Warn("could not abandon the order of an unsent create; the reaper settles it",
						zap.String("order", orderID), zap.Error(cerr))
				}
				b.Store.ReleaseOrderWork(saveCtx, orderID)
				continue
			}
			b.Store.ReleaseOrderWork(saveCtx, orderID)
			return writeJSON(http.StatusGatewayTimeout, map[string]any{
				"error": "create_unanswered", "provider_app_id": cand.AppID,
			}), http.StatusGatewayTimeout
		}
		if status >= 200 && status < 300 {
			var pr providerResp
			if err := json.Unmarshal(respBody, &pr); err != nil || pr.ID == "" {
				b.Store.ReleaseOrderWork(ctx, orderID)
				return writeJSON(http.StatusBadGateway, map[string]any{"error": "create_failed"}), http.StatusBadGateway
			}
			if pr.CPU != cand.CPU || pr.Memory != cand.MemGB || pr.Disk != cand.DiskGB {
				delStatus, _, delErr := b.ProviderGateway.Forward(ctx, &cand.Listing, http.MethodDelete, "/api/sandbox/"+pr.ID, nil, payload)
				queueSandbox := ""
				if delErr != nil || (delStatus < 200 || delStatus >= 300) && delStatus != http.StatusNotFound {
					queueSandbox = pr.ID
				}
				if err := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, queueSandbox, payload); err != nil {
					zap.L().Warn("could not abandon the mismatching order; the reaper settles it",
						zap.String("order", orderID), zap.Error(err))
				}
				b.Store.ReleaseOrderWork(ctx, orderID)
				return writeJSON(http.StatusConflict, map[string]any{
					"error":   "size_mismatch",
					"sandbox": map[string]any{"cpu": pr.CPU, "mem_gb": pr.Memory, "disk_gb": pr.Disk},
					"order":   map[string]any{"cpu": cand.CPU, "mem_gb": cand.MemGB, "disk_gb": cand.DiskGB},
				}), http.StatusConflict
			}
			if err := b.Store.SetOrderOpen(ctx, orderID, pr.ID, cand.CPU, cand.MemGB, cand.DiskGB, cand.Rate); err != nil {
				var taken SandboxTakenError
				if errors.As(err, &taken) {
					delStatus, _, delErr := b.ProviderGateway.Forward(ctx, &cand.Listing, http.MethodDelete, "/api/sandbox/"+pr.ID, nil, payload)
					queueSandbox := ""
					if delErr != nil || (delStatus < 200 || delStatus >= 300) && delStatus != http.StatusNotFound {
						queueSandbox = pr.ID
					}
					if cerr := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, queueSandbox, payload); cerr != nil {
						zap.L().Warn("could not abandon the order of a reused sandbox id; the reaper settles it",
							zap.String("order", orderID), zap.Error(cerr))
					}
					b.Store.ReleaseOrderWork(ctx, orderID)
					b.alertWarn(alert.KindSandboxIdReused, "a create answer named a sandbox id another order holds",
						map[string]any{"order": orderID, "held_order": taken.OrderID, "sandbox": pr.ID, "provider": cand.AppID})
					return writeJSON(http.StatusBadGateway, map[string]any{"error": "create_failed"}), http.StatusBadGateway
				}
				return statusBody(http.StatusInternalServerError), http.StatusInternalServerError
			}
			b.Store.ReleaseOrderWork(ctx, orderID)
			merged := sandboxFields(respBody)
			merged["id"] = pr.ID
			merged["cpu"], merged["memory"], merged["disk"] = cand.CPU, cand.MemGB, cand.DiskGB
			merged["provider_app_id"] = cand.AppID
			merged["rate"] = cand.Rate
			merged["size"] = map[string]any{"cpu": cand.CPU, "mem_gb": cand.MemGB, "disk_gb": cand.DiskGB}
			merged["hourly_micros"] = appauth.HourlyCost(cand.CPU, cand.MemGB, cand.DiskGB, &cand.Rate)
			if req.Sealed {
				if cert, ok := sealAttestation(respBody); ok {
					merged["env"] = map[string]any{"SANDBOX_SEAL_ATTESTATION": cert}
				} else {
					zap.L().Warn("a sealed create was answered without a container key certificate",
						zap.String("provider", cand.AppID), zap.String("order", orderID))
				}
			}
			return writeJSON(http.StatusOK, merged), http.StatusOK
		}
		if status == http.StatusConflict {
			var conflict struct {
				Error string        `json:"error"`
				Rate  *appauth.Rate `json:"rate"`
			}
			json.Unmarshal(respBody, &conflict)
			if conflict.Error == "rate_mismatch" {
				if resolved, err := b.resolveApp(ctx, cand.AppID); err == nil {
					if info, err := b.InfoClient.FetchInfo(ctx, cand.URL, resolved.tlsPins); err == nil && info.BrokerAppID == b.AppID {
						cands[i].Rate = info.Rate
					}
				}
			}
		}
		if err := b.Store.SetOrderForward(ctx, orderID, OrderAbandoned, now); err != nil {
			zap.L().Warn("could not abandon the order after the provider's answer; the reaper settles it",
				zap.String("order", orderID), zap.Error(err))
		}
		b.Store.ReleaseOrderWork(ctx, orderID)
		if status == http.StatusServiceUnavailable || (status == http.StatusConflict && isRateMismatch(respBody)) {
			continue
		}
		if out, ok := parsedJSONBody(respBody); ok {
			return out, status
		}
		return statusBody(http.StatusBadGateway), http.StatusBadGateway
	}
	if lastStatus == http.StatusServiceUnavailable {
		return statusBody(http.StatusServiceUnavailable), http.StatusServiceUnavailable
	}
	return writeJSON(http.StatusServiceUnavailable, map[string]any{"error": "create_failed"}), http.StatusServiceUnavailable
}

func (b *Broker) seedTripleVerdict(ctx context.Context, key Key, verdict Verdict) {
	tv := TripleVerdict{
		AccountID: key.AccountID, PrincipalID: key.PrincipalID, KeyID: key.KeyID,
		Serve: verdict.Serve, Reason: verdict.Reason, RefreshedAt: b.Now().Unix(),
	}
	if err := b.Store.SetTripleVerdict(ctx, tv); err != nil {
		zap.L().Error("could not cache the create verdict", zap.Error(err))
	}
}

var sandboxFieldTypes = map[string]func(json.RawMessage) (any, bool){
	"id":           decodeAs[string],
	"name":         decodeAs[string],
	"state":        decodeAs[string],
	"snapshot":     decodeAs[string],
	"createdAt":    decodeAs[string],
	"updatedAt":    decodeAs[string],
	"cpu":          decodeAs[int64],
	"memory":       decodeAs[int64],
	"disk":         decodeAs[int64],
	"labels":       decodeAs[map[string]string],
	"preview_urls": decodeAs[map[string]string],
}

func decodeAs[T any](raw json.RawMessage) (any, bool) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

func sealAttestation(body []byte) (string, bool) {
	var fields struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if err := json.Unmarshal(body, &fields); err != nil || fields.Env == nil {
		return "", false
	}
	raw, ok := fields.Env["SANDBOX_SEAL_ATTESTATION"]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return "", false
	}
	var cert string
	if err := json.Unmarshal(raw, &cert); err != nil || cert == "" {
		return "", false
	}
	return cert, true
}

func sandboxFields(body []byte) map[string]any {
	out := map[string]any{}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return out
	}
	for name, raw := range fields {
		decode, known := sandboxFieldTypes[name]
		if !known || string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		if v, ok := decode(raw); ok {
			out[name] = v
		}
	}
	return out
}

func parsedJSONBody(body []byte) ([]byte, bool) {
	var probe struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &probe); err == nil && probe.Error != "" {
		errMsg := probe.Error
		if len(errMsg) > 300 {
			errMsg = errMsg[:300]
		}
		return writeJSON(0, map[string]any{"error": errMsg}), true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false
	}
	out, err := json.Marshal(sandboxFields(body))
	if err != nil {
		return nil, false
	}
	return out, true
}

func brokerOrderView(order *Order) []byte {
	return writeJSON(0, map[string]any{
		"id": order.SandboxID, "provider_app_id": order.ProviderAppID, "state": string(order.State),
		"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB, "rate": order.Rate,
	})
}

func isRateMismatch(respBody []byte) bool {
	var conflict struct {
		Error string `json:"error"`
	}
	json.Unmarshal(respBody, &conflict)
	return conflict.Error == "rate_mismatch"
}

func (b *Broker) serveListSandboxes(w http.ResponseWriter, r *http.Request) {
	uc, _, ok := b.authenticate(w, r, userBodyLimit)
	if !ok {
		return
	}
	orders, err := b.Store.ListOrdersByAccount(r.Context(), uc.key.AccountID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	type sbx struct {
		ID            string       `json:"id"`
		ProviderAppID string       `json:"provider_app_id"`
		State         string       `json:"state"`
		CPU           int64        `json:"cpu"`
		MemGB         int64        `json:"mem_gb"`
		DiskGB        int64        `json:"disk_gb"`
		Rate          appauth.Rate `json:"rate"`
	}
	out := []sbx{}
	for _, o := range orders {
		if o.SandboxID == "" {
			continue
		}
		out = append(out, sbx{ID: o.SandboxID, ProviderAppID: o.ProviderAppID, State: string(o.State),
			CPU: o.CPU, MemGB: o.MemGB, DiskGB: o.DiskGB, Rate: o.Rate})
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{"sandboxes": out}))
}

func (b *Broker) serveSandboxAction(w http.ResponseWriter, r *http.Request) {
	uc, body, ok := b.authenticate(w, r, userBodyLimit)
	if !ok {
		return
	}
	id := r.PathValue("id")
	order, err := b.findOrderForAccount(r.Context(), uc.key.AccountID, id)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	listing, err := b.Store.GetListing(r.Context(), order.ProviderAppID)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	var payload map[string]any
	var forwardPath string
	switch {
	case r.Method == http.MethodGet:
		forwardPath = "/api/sandbox/" + id
	case r.Method == http.MethodDelete:
		forwardPath = "/api/sandbox/" + id
	default:
		forwardPath = "/api/sandbox/" + id + "/" + strings.TrimPrefix(r.URL.Path, "/api/sandbox/"+id+"/")
	}
	payload = map[string]any{
		"account_id":   uc.key.AccountID,
		"principal_id": uc.key.PrincipalID,
		"key_id":       uc.key.KeyID,
	}
	if strings.HasSuffix(forwardPath, "/start") {
		orderKey := Key{AccountID: order.AccountID, PrincipalID: order.PrincipalID, KeyID: order.KeyID}
		verdict, err := b.Accounts.Verdict(r.Context(), orderKey.AccountID, orderKey.PrincipalID, orderKey.KeyID)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		b.seedTripleVerdict(r.Context(), orderKey, verdict)
		if !verdict.Serve {
			w.WriteHeader(http.StatusForbidden)
			w.Write(writeJSON(http.StatusForbidden, map[string]any{"error": "verdict", "reason": verdict.Reason}))
			return
		}
		if unusable, err := b.Store.KeyUnusable(r.Context(), orderKey.KeyID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		} else if unusable {
			w.WriteHeader(http.StatusForbidden)
			w.Write(writeJSON(http.StatusForbidden, map[string]any{"error": "key_unusable", "reason": "key_unusable"}))
			return
		}
		cost, costOK := checkedPrecheckCost(order.CPU, order.MemGB, order.DiskGB, &order.Rate)
		covered := costOK
		if covered {
			for _, sc := range verdict.Scopes {
				if sc.LeftMicros != nil && *sc.LeftMicros < cost {
					covered = false
				}
			}
		}
		if !covered {
			w.WriteHeader(http.StatusForbidden)
			w.Write(writeJSON(http.StatusForbidden, map[string]any{"error": "insufficient_balance"}))
			return
		}
		payload["rate"] = order.Rate
	}
	payloadJSON, _ := json.Marshal(payload)
	fwdBody := body
	if fwdBody == nil {
		fwdBody = []byte{}
	}
	status, respBody, err := b.ProviderGateway.Forward(r.Context(), listing, r.Method, forwardPath, fwdBody, payloadJSON)
	saveCtx := context.WithoutCancel(r.Context())
	if r.Method == http.MethodDelete {
		confirmed := err == nil && (status >= 200 && status < 300 || status == http.StatusNotFound)
		queueSandbox := ""
		if !confirmed {
			queueSandbox = id
		}
		if cerr := b.Store.CloseOrderWithDelete(saveCtx, order.ID, order.ProviderAppID, queueSandbox, payloadJSON, b.Now().Unix()); cerr != nil {
			zap.L().Warn("could not close the order and queue its delete", zap.String("order", order.ID), zap.Error(cerr))
		}
		if !confirmed {
			w.WriteHeader(http.StatusAccepted)
			w.Write(writeJSON(0, map[string]any{"id": id, "state": "deleting"}))
			return
		}
	}
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	out, ok := parsedJSONBody(respBody)
	if !ok {
		if r.Method != http.MethodGet && status >= 200 && status < 300 {
			fresh, ferr := b.findOrderForAccount(r.Context(), uc.key.AccountID, id)
			if ferr != nil {
				fresh, ferr = b.Store.GetOrder(r.Context(), order.ID)
			}
			if ferr == nil && fresh.SandboxID != "" {
				w.WriteHeader(http.StatusOK)
				w.Write(brokerOrderView(fresh))
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	var errProbe map[string]json.RawMessage
	if json.Unmarshal(respBody, &errProbe) == nil && string(bytes.TrimSpace(errProbe["error"])) != "" && errProbe["error"] != nil {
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
	w.WriteHeader(status)
	w.Write(out)
}

func (b *Broker) findOrderForAccount(ctx context.Context, accountID, sandboxID string) (*Order, error) {
	orders, err := b.Store.ListOrdersByAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	for i := range orders {
		if orders[i].SandboxID == sandboxID && orders[i].State == OrderOpen {
			return &orders[i], nil
		}
	}
	return nil, ErrNotFound
}
