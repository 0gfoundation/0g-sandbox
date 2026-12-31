package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
)

func (b *Broker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/listings", b.serveListingList)
	mux.HandleFunc("POST /v1/checkin", b.serveCheckin)
	mux.HandleFunc("GET /v1/admin/providers", b.adminRoute(b.serveAdminProviders))
	mux.HandleFunc("POST /v1/admin/providers/{app_id}/admit", b.adminRoute(b.serveAdmit))
	mux.HandleFunc("POST /v1/admin/providers/{app_id}/stop", b.adminRoute(b.serveStop))
	mux.HandleFunc("POST /v1/admin/usage/resend", b.adminRoute(b.serveUsageResend))
	mux.HandleFunc("POST /v1/usage", b.serveUsageReport)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`ok`))
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) {
		signer := strings.ToLower(b.SignerAddress.Hex())
		apps := b.granteeApps
		if apps == nil {
			apps = []string{}
		}
		w.Write(writeJSON(http.StatusOK, map[string]any{"app_id": b.AppID, "signer": signer, "provider_address": signer, "grantee_apps": apps}))
	})
	mux.HandleFunc("POST /api/grants", b.serveGrantCreate)
	mux.HandleFunc("GET /api/grants", b.serveGrantList)
	mux.HandleFunc("DELETE /api/grants/{grantee}", b.serveGrantRevoke)
	mux.HandleFunc("GET /api/grants/{owner}/{grantee}", b.serveGrantLookup)
	mux.HandleFunc("POST /api/sandbox", b.serveCreate)
	mux.HandleFunc("GET /api/sandbox", b.serveListSandboxes)
	mux.HandleFunc("GET /v1/account", b.serveAccount)
	mux.HandleFunc("GET /api/sandbox/{id}", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/start", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/stop", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/archive", b.serveSandboxAction)
	mux.HandleFunc("POST /api/sandbox/{id}/ssh-access", b.serveSSHAccess)
	mux.HandleFunc("/api/toolbox/{id}/{rest...}", b.serveToolbox)
	mux.HandleFunc("DELETE /api/sandbox/{id}", b.serveSandboxAction)
	servePage(mux)
	return withForbiddenDefault(mux)
}

func withForbiddenDefault(next *http.ServeMux) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, pattern := next.Handler(r)
		if pattern == "" {
			writeUserError(w, http.StatusForbidden, "not_offered", nil)
			return
		}
		next.ServeHTTP(w, r)
	}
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
	address    string
	key        Key
	asked      int64 // when the lookup that brought key began
	verdict    Verdict
	orderer    string
	granteeApp string
	forKey     string
	// grantHeldFor is the key that the app's grant was found to be for.
	grantHeldFor string
	arrived      time.Time
	stops        map[string]int64 // for a start: Store.StopPresses when it came in
}

func userErrorBody(status int, code string, extra map[string]any) []byte {
	if extra == nil {
		extra = map[string]any{}
	}
	extra["error"] = code
	return writeJSON(status, extra)
}

func writeUserError(w http.ResponseWriter, status int, code string, extra map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(userErrorBody(status, code, extra))
}

func (b *Broker) authenticateMessage(w http.ResponseWriter, r *http.Request) (*userContext, *walletMessage, bool) {
	caller, m, ok := b.whoSigned(w, r)
	if !ok {
		return nil, nil, false
	}
	key, asked, refused := b.payingKeyFor(r.Context(), caller, "enter")
	if refused != nil {
		refused.write(w)
		return nil, nil, false
	}
	return &userContext{address: caller, key: key, asked: asked}, m, true
}

func (b *Broker) holdUserBody(w http.ResponseWriter, r *http.Request, m *walletMessage, bodyLimit int64) ([]byte, bool) {
	body, err := readAllLimit(r, bodyLimit)
	if err != nil {
		switch {
		case errors.Is(err, errBodyTooLarge):
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
		case errors.Is(err, os.ErrDeadlineExceeded):
			writeUserError(w, http.StatusRequestTimeout, "too_slow", nil)
		default:
			writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		}
		return nil, false
	}
	if !walletBodyMatches(*m, body) {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return nil, false
	}
	return body, true
}

func (b *Broker) serveCreate(w http.ResponseWriter, r *http.Request) {
	r = withoutClient(r)
	uc, body, ok := b.authenticateUserRoute(w, r, createBodyLimit, "create")
	if !ok {
		return
	}
	resp, status := b.handleCreate(r.Context(), uc, body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(resp)
}

// withoutClient is a signed request that does not end when its client leaves. The provider
// may have it already, and then what it asks for happens all the same.
func withoutClient(r *http.Request) *http.Request {
	return r.WithContext(context.WithoutCancel(r.Context()))
}

const createSizeError = "the create must name a snapshot; size comes from the provider's snapshot and only the optional size selector is accepted"

var refusedCreateFields = map[string]bool{"cpu": true, "mem_gb": true, "disk_gb": true, "memory": true, "disk": true}

var brokerCreateFields = map[string]bool{"provider_app_id": true, "providers": true, "max_rate": true, "size": true, "max_hourly_micros": true, "image_hash": true, "sealed_only": true, "regions": true}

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
	raw, hasSnapshot := fields["snapshot"]
	_, hasImage := fields["image_hash"]
	if !hasSnapshot && !hasImage {
		return "snapshot", true
	}
	if hasSnapshot {
		var snap string
		if err := json.Unmarshal(raw, &snap); err != nil || snap == "" {
			return "snapshot", true
		}
	}
	if nameRaw, has := fields["name"]; has {
		var name string
		if err := json.Unmarshal(nameRaw, &name); err != nil || strings.Contains(name, ".") {
			return "name", true
		}
	}
	return "", false
}

type splitCreate struct {
	req    createRequest
	fields map[string]json.RawMessage
	order  []string
}

func (s splitCreate) forwardFor(snapshotName string) []byte {
	names := s.order
	if _, ok := s.fields["snapshot"]; !ok {
		names = append(append([]string{}, s.order...), "snapshot")
		sort.Strings(names)
	}
	var forward bytes.Buffer
	forward.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			forward.WriteByte(',')
		}
		key, _ := json.Marshal(name)
		forward.Write(key)
		forward.WriteByte(':')
		if name == "snapshot" {
			value, _ := json.Marshal(snapshotName)
			forward.Write(value)
			continue
		}
		forward.Write(bytes.TrimSpace(s.fields[name]))
	}
	forward.WriteByte('}')
	return forward.Bytes()
}

func splitCreateBody(body []byte) (splitCreate, string, error) {
	var split splitCreate
	var req createRequest
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return split, "", err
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
			return split, name, nil
		}
	}
	for _, name := range []string{"snapshot", "sealed"} {
		if raw, ok := fields[name]; ok {
			brokerPart[name] = raw
		}
	}
	brokerJSON, err := json.Marshal(brokerPart)
	if err != nil {
		return split, "", err
	}
	if err := strictDecode(brokerJSON, &req); err != nil {
		return split, "", err
	}
	if raw, ok := fields["max_rate"]; ok {
		var present map[string]json.RawMessage
		if json.Unmarshal(raw, &present) == nil {
			req.maxRateNames = map[string]bool{}
			for name := range present {
				req.maxRateNames[name] = true
			}
		}
	}
	sort.Strings(names)
	split = splitCreate{req: req, fields: fields, order: names}
	return split, "", nil
}

func (b *Broker) handleCreate(ctx context.Context, uc *userContext, body []byte) ([]byte, int) {
	if name, refused := createFieldCheck(body); refused {
		if name == "name" {
			return writeJSON(http.StatusBadRequest, map[string]any{"error": "name must not contain a dot", "field": name}), http.StatusBadRequest
		}
		return writeJSON(http.StatusBadRequest, map[string]any{"error": createSizeError, "field": name}), http.StatusBadRequest
	}
	if field, refused := refusedCreateLimit(body); refused {
		return writeJSON(http.StatusBadRequest, map[string]any{"error": "bad_request", "field": field}), http.StatusBadRequest
	}
	split, unknown, err := splitCreateBody(body)
	if err != nil {
		return userErrorBody(http.StatusBadRequest, "bad_request", nil), http.StatusBadRequest
	}
	if unknown != "" {
		return writeJSON(http.StatusBadRequest, map[string]any{"error": "field is not accepted in a create", "field": unknown}), http.StatusBadRequest
	}
	req := split.req
	verdict, begun, err := b.verdictToKeep(ctx, uc)
	if err != nil {
		return userErrorBody(http.StatusServiceUnavailable, "account_unavailable", nil), http.StatusServiceUnavailable
	}
	b.seedTripleVerdict(ctx, uc.key, verdict, begun)
	if !verdict.Serve {
		refusal := map[string]any{"error": "verdict", "reason": verdict.Reason}
		if verdict.ResetsAt != 0 {
			refusal["resets_at"] = verdict.ResetsAt
		}
		return writeJSON(http.StatusForbidden, refusal), http.StatusForbidden
	}
	now := b.Now().Unix()
	keyState := b.stateOf(uc.key, uc.asked)
	snaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	cands, counts, err := b.candidates(ctx, req, snaps)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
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
	var tried []createTry
	priceChanged := false
	var firstRefusal []byte
	firstRefusalStatus := 0
	for i, cand := range cands {
		if i > 0 && b.Now().After(uc.arrived.Add(moveOnUntil)) {
			break
		}
		if fresh, err := b.Store.GetListing(ctx, cand.AppID); err != nil || fresh.State != ListingListed || !validAppIDForm(cand.AppID) {
			tried = append(tried, createTry{ProviderAppID: cand.AppID, Error: "provider_not_listed"})
			continue
		}
		cost, costOK := checkedPrecheckCost(cand.CPU, cand.MemGB, cand.DiskGB, &cand.Rate)
		orderID := b.orderIDs()
		order := &Order{
			ID: orderID, ProviderAppID: cand.AppID, AccountID: uc.key.AccountID,
			PrincipalID: uc.key.PrincipalID, KeyID: uc.key.KeyID, KeyAddress: uc.address,
			CPU: cand.CPU, MemGB: cand.MemGB, DiskGB: cand.DiskGB,
			Rate: cand.Rate, State: OrderPlacing,
			CreatedAt: now, UpdatedAt: now,
			OrderedBy: uc.orderer, OrderedByApp: uc.granteeApp, ForKey: uc.forKey,
		}
		sentAt := b.Now().Unix()
		forwardBody := split.forwardFor(cand.SnapshotName)
		payload, _ := json.Marshal(map[string]any{
			"account_id":   uc.key.AccountID,
			"principal_id": uc.key.PrincipalID,
			"key_id":       uc.key.KeyID,
			"order_id":     orderID,
			"rate":         cand.Rate,
		})
		heldUntil := sentAt + int64(orderClaimSpan/time.Second)
		cover, err := func() (coverResult, error) {
			defer b.lockAccount(uc.key.AccountID)()
			if payer := verdictPayerWithLimit(verdict, uc.key.AccountID); payer != "" {
				defer b.lockAccount(payerLockName(payer))()
			}
			cover := b.scopeCover(ctx, uc.key.AccountID, "", verdict, cost, costOK)
			if cover.Short || cover.Err != nil {
				return cover, cover.Err
			}
			return cover, b.Store.PlaceOrder(ctx, order, heldUntil, sentAt, forwardBody, payload, keyState)
		}()
		if errors.Is(err, ErrNoGrant) {
			gone := noGrant("create")
			return userErrorBody(gone.status, gone.code, gone.extra), gone.status
		}
		if errors.Is(err, ErrKeyUnusable) {
			return userErrorBody(http.StatusForbidden, "key_unusable", nil), http.StatusForbidden
		}
		if err != nil {
			return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
		}
		if cover.Short {
			return userErrorBody(http.StatusForbidden, "insufficient_balance", insufficientBalance(uc.key, verdict, cover)), http.StatusForbidden
		}
		logGrantee(uc, "create", orderID)
		asked := b.Now()
		status, respBody, err := b.ProviderGateway.Forward(ctx, &cand.Listing, http.MethodPost, "/api/sandbox", forwardBody, payload)
		if err != nil {
			status = 0
			if errors.Is(err, ErrRequestUnsent) {
				tried = append(tried, createTry{ProviderAppID: cand.AppID, Status: 0})
				if cerr := b.Store.SetOrderForward(ctx, orderID, OrderAbandoned, now); cerr != nil {
					zap.L().Warn("could not abandon the order of an unsent create; the reaper settles it",
						zap.String("order", orderID), zap.Error(cerr))
				}
				b.Store.ReleaseOrderWork(ctx, orderID)
				continue
			}
			b.Store.ReleaseOrderWork(ctx, orderID)
			b.tryLast(cand.AppID)
			return writeJSON(http.StatusGatewayTimeout, map[string]any{
				"error": "create_unanswered", "provider_app_id": cand.AppID,
			}), http.StatusGatewayTimeout
		}
		if status >= 500 && status != http.StatusServiceUnavailable || status/100 != 2 && b.Now().Sub(asked) > slowRefusal {
			b.tryLast(cand.AppID)
		} else {
			b.tryAsUsual(cand.AppID)
		}
		if status >= 200 && status < 300 {
			var pr providerResp
			if err := json.Unmarshal(respBody, &pr); err != nil || !validSandboxID(pr.ID) {
				b.Store.ReleaseOrderWork(ctx, orderID)
				b.alertWarn(alert.KindInvalidSandboxID, "a create answer named no usable sandbox id",
					map[string]any{"order": orderID, "provider": cand.AppID, "id_len": len(pr.ID)})
				return userErrorBody(http.StatusBadGateway, "create_failed", nil), http.StatusBadGateway
			}
			if pr.CPU != cand.CPU || pr.Memory != cand.MemGB || pr.Disk != cand.DiskGB {
				if err := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, pr.ID, payload); err != nil {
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
			if req.Sealed {
				certText, hasCert := sealAttestation(respBody)
				certHash, certReadable := sealCertImageHash(certText, hasCert)
				if (cand.ImageHash != "" && certReadable && certHash != cand.ImageHash) || (req.ImageHash != "" && !certReadable) {
					b.alertSealedImageMismatchOnce(cand.AppID,
						map[string]any{"order": orderID, "provider": cand.AppID,
							"advertised": cand.ImageHash, "certified": certHash})
					if err := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, pr.ID, payload); err != nil {
						zap.L().Warn("could not abandon the order of a mismatching image; the reaper settles it",
							zap.String("order", orderID), zap.Error(err))
					}
					b.Store.ReleaseOrderWork(ctx, orderID)
					return writeJSON(http.StatusConflict, map[string]any{
						"error":   "image_mismatch",
						"sandbox": certHash,
						"order":   cand.ImageHash,
					}), http.StatusConflict
				}
			}
			if fresh, ferr := b.Store.GetListing(ctx, cand.AppID); ferr != nil || fresh.State != ListingListed {
				if cerr := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, pr.ID, payload); cerr != nil {
					zap.L().Warn("could not abandon the order of a provider stopped mid-create; the reaper settles it",
						zap.String("order", orderID), zap.Error(cerr))
				}
				b.Store.ReleaseOrderWork(ctx, orderID)
				zap.L().Info("a provider was stopped or paused while it answered a create; its sandbox is deleted",
					zap.String("order", orderID), zap.String("provider", cand.AppID))
				tried = append(tried, createTry{ProviderAppID: cand.AppID, Status: status, Error: "provider_stopped"})
				continue
			}
			if err := b.Store.SetOrderOpen(ctx, orderID, pr.ID, cand.CPU, cand.MemGB, cand.DiskGB, cand.Rate, b.Now().Unix()); err != nil {
				var taken SandboxTakenError
				if errors.As(err, &taken) {
					if cerr := b.Store.AbandonPlacingWithDelete(ctx, orderID, now, cand.AppID, pr.ID, payload); cerr != nil {
						zap.L().Warn("could not abandon the order of a reused sandbox id; the reaper settles it",
							zap.String("order", orderID), zap.Error(cerr))
					}
					b.Store.ReleaseOrderWork(ctx, orderID)
					b.alertWarn(alert.KindSandboxIdReused, "a create answer named a sandbox id another order holds",
						map[string]any{"order": orderID, "held_order": taken.OrderID, "sandbox": pr.ID, "provider": cand.AppID})
					return userErrorBody(http.StatusBadGateway, "create_failed", nil), http.StatusBadGateway
				}
				return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
			}
			b.Store.ReleaseOrderWork(ctx, orderID)
			merged := sandboxFields(respBody)
			merged["id"] = pr.ID
			merged["cpu"], merged["memory"], merged["disk"] = cand.CPU, cand.MemGB, cand.DiskGB
			merged["provider_app_id"] = cand.AppID
			merged["rate"] = cand.Rate
			merged["size"] = map[string]any{"cpu": cand.CPU, "mem_gb": cand.MemGB, "disk_gb": cand.DiskGB}
			merged["hourly_micros"] = appauth.HourlyCost(cand.CPU, cand.MemGB, cand.DiskGB, &cand.Rate)
			merged["stopped_hourly_micros"] = appauth.StoppedHourlyCost(cand.CPU, cand.MemGB, cand.DiskGB, &cand.Rate)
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
		newPrice := status == http.StatusConflict && isRateMismatch(respBody)
		if newPrice {
			priceChanged = true
			b.refreshPrice(ctx, cand.AppID)
		}
		tried = append(tried, createTry{ProviderAppID: cand.AppID, Status: status, Error: providerErrorField(respBody)})
		if err := b.Store.SetOrderForward(ctx, orderID, OrderAbandoned, now); err != nil {
			zap.L().Warn("could not abandon the order after the provider's answer; the reaper settles it",
				zap.String("order", orderID), zap.Error(err))
		}
		b.Store.ReleaseOrderWork(ctx, orderID)
		notHere := status == http.StatusServiceUnavailable ||
			status >= 400 && status < 500 && (status != http.StatusConflict || newPrice)
		if notHere {
			if status >= 400 && status < 500 && status != http.StatusUnauthorized && firstRefusalStatus == 0 {
				if out, _, ok := parsedJSONBody(status, respBody); ok {
					firstRefusal, firstRefusalStatus = out, status
				}
			}
			continue
		}
		if out, _, ok := parsedJSONBody(status, respBody); ok {
			return out, status
		}
		return userErrorBody(http.StatusBadGateway, "create_failed", nil), http.StatusBadGateway
	}
	if tried == nil {
		tried = []createTry{}
	}
	if priceChanged {
		return writeJSON(http.StatusConflict, map[string]any{"error": "rate_mismatch", "tried": tried}), http.StatusConflict
	}
	if firstRefusalStatus != 0 {
		return firstRefusal, firstRefusalStatus
	}
	return writeJSON(http.StatusServiceUnavailable, map[string]any{"error": "create_failed", "tried": tried}), http.StatusServiceUnavailable
}

// verdictToKeep is verdictOf for an answer that goes into the table. begun is
// when the call that brought it began: of two answers the table keeps the later.
func (b *Broker) verdictToKeep(ctx context.Context, uc *userContext) (verdict Verdict, begun int64, err error) {
	begun = uc.asked
	if uc.key.Verdict == nil {
		begun = b.Now().Unix()
	}
	verdict, err = b.verdictOf(ctx, uc.key)
	return verdict, begun, err
}

func (b *Broker) seedTripleVerdict(ctx context.Context, key Key, verdict Verdict, begun int64) {
	tv := TripleVerdict{
		AccountID: key.AccountID, PrincipalID: key.PrincipalID, KeyID: key.KeyID,
		Serve: verdict.Serve, Reason: verdict.Reason, PayerID: sponsorOf(key.AccountID, verdict), Scopes: verdict.Scopes,
		RefreshedAt: begun, WrittenAt: b.Now().Unix(), Cursor: verdict.Cursor,
	}
	if err := b.Store.SetTripleVerdict(ctx, tv); err != nil {
		zap.L().Error("could not cache the create verdict", zap.Error(err))
	}
}

var sandboxFieldTypes = map[string]func(json.RawMessage) (any, bool){
	"id":           decodeAs[string],
	"name":         decodeAs[string],
	"state":        decodeAs[string],
	"desiredState": decodeAs[string],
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

const alertKindSealedImageMismatch alert.Kind = "sealed_image_mismatch"

const sealedImageAlertEvery = int64(3600)

func (b *Broker) alertSealedImageMismatchOnce(provider string, details map[string]any) {
	now := b.Now().Unix()
	b.imageMismatchMu.Lock()
	if b.imageMismatchAt == nil {
		b.imageMismatchAt = map[string]int64{}
	}
	last, seen := b.imageMismatchAt[provider]
	due := !seen || now-last >= sealedImageAlertEvery
	if due {
		b.imageMismatchAt[provider] = now
	}
	b.imageMismatchMu.Unlock()
	if due {
		b.alertNow(alertKindSealedImageMismatch, "a sealed create's certificate names another image than the provider advertises", details)
	}
}

func sealCertImageHash(certText string, hasCert bool) (string, bool) {
	if !hasCert || certText == "" {
		return "", false
	}
	var cert struct {
		ImageHash string `json:"image_hash"`
	}
	if err := json.Unmarshal([]byte(certText), &cert); err != nil {
		return "", false
	}
	return cert.ImageHash, true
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

func parsedJSONBody(status int, body []byte) ([]byte, bool, bool) {
	var probe struct {
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(body, &probe) == nil {
		text := jsonTextValue(probe.Message)
		errText := jsonTextValue(probe.Error)
		errorIndicated := status >= 400 || errText != ""
		if text != "" && errorIndicated {
			return writeJSON(0, map[string]any{"error": cleanProviderText(text, 300)}), true, true
		}
		if errorIndicated {
			if errText != "" {
				return writeJSON(0, map[string]any{"error": cleanProviderText(errText, 300)}), true, true
			}
			return writeJSON(0, map[string]any{"error": "provider_error"}), true, true
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false, false
	}
	out, err := json.Marshal(sandboxFields(body))
	if err != nil {
		return nil, false, false
	}
	return out, false, true
}

func jsonTextValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil || s == "" {
		return ""
	}
	return s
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

type createTry struct {
	ProviderAppID string `json:"provider_app_id"`
	Status        int    `json:"status"`
	Error         string `json:"error"`
}

func providerErrorField(body []byte) string {
	var probe struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	return cleanProviderText(probe.Error, 200)
}

func cleanProviderText(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsGraphic(r) {
			b.WriteRune(r)
		}
	}
	runes := []rune(b.String())
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

// A 5xx other than 503, like no answer at all, can hide a start that the runtime
// accepted: then its sender stays the payer. A status counts though the words
// after it break off.
func startRefused(status int, err error) bool {
	if status == 0 {
		return errors.Is(err, ErrRequestUnsent)
	}
	return status == http.StatusServiceUnavailable || status/100 != 2 && status < 500
}

func (b *Broker) serveSandboxAction(w http.ResponseWriter, r *http.Request) {
	answerBy := time.Now().Add(stopAnswerLimit)
	start := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start")
	stop := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop")
	if r.Method != http.MethodGet {
		r = withoutClient(r)
	}
	uc, order, body, ok := b.payerAndOrder(w, r, start, sandboxActionOf(r, start))
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	id := r.PathValue("id")
	if stop {
		b.serveUserStop(w, r, uc, id, order, answerBy)
		return
	}
	if start && order.OrderedBy != "" && uc.orderer == "" {
		writeUserError(w, http.StatusConflict, "ordered_by_app", map[string]any{"app_id": order.OrderedByApp})
		return
	}
	listing, err := b.Store.GetListing(r.Context(), order.ProviderAppID)
	if err != nil {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	var payload map[string]any
	var forwardPath string
	escapedID := url.PathEscape(id)
	switch {
	case r.Method == http.MethodGet:
		forwardPath = "/api/sandbox/" + escapedID
	case r.Method == http.MethodDelete:
		forwardPath = "/api/sandbox/" + escapedID
	default:
		forwardPath = "/api/sandbox/" + escapedID + "/" + strings.TrimPrefix(r.URL.Path, "/api/sandbox/"+id+"/")
	}
	payload = map[string]any{
		"account_id":   uc.key.AccountID,
		"principal_id": uc.key.PrincipalID,
		"key_id":       uc.key.KeyID,
	}
	if start && listing.CodeReadAt > 0 && !listing.CodeApproved {
		writeUserError(w, http.StatusForbidden, "provider_code_not_approved", nil)
		return
	}
	var before *Order // the order as this start found it
	if start {
		// Two at once would each take the other for the state to go back to.
		turn, cancel := context.WithTimeout(r.Context(), startTurnLimit)
		done, err := b.startTurns.Lock(turn, order.ID)
		cancel()
		if err != nil {
			writeUserError(w, http.StatusConflict, "start_under_way", nil)
			return
		}
		defer done()
		defer b.Store.EndStart(order.ID)
		verdict, begun, err := b.verdictToKeep(r.Context(), uc)
		if err != nil {
			writeUserError(w, http.StatusServiceUnavailable, "account_unavailable", nil)
			return
		}
		b.seedTripleVerdict(r.Context(), uc.key, verdict, begun)
		if !verdict.Serve {
			refusal := map[string]any{"reason": verdict.Reason}
			if verdict.ResetsAt != 0 {
				refusal["resets_at"] = verdict.ResetsAt
			}
			writeUserError(w, http.StatusForbidden, "verdict", refusal)
			return
		}
		cost, costOK := checkedPrecheckCost(order.CPU, order.MemGB, order.DiskGB, &order.Rate)
		payload["rate"] = order.Rate
		cover, err := func() (coverResult, error) {
			defer b.lockAccount(uc.key.AccountID)()
			if payer := verdictPayerWithLimit(verdict, uc.key.AccountID); payer != "" {
				defer b.lockAccount(payerLockName(payer))()
			}
			cover := b.scopeCover(r.Context(), uc.key.AccountID, order.ID, verdict, cost, costOK)
			if cover.Short || cover.Err != nil {
				return cover, cover.Err
			}
			now := b.Now().Unix()
			tv := TripleVerdict{AccountID: uc.key.AccountID, PrincipalID: uc.key.PrincipalID, KeyID: uc.key.KeyID, Serve: true,
				PayerID: sponsorOf(uc.key.AccountID, verdict), Scopes: verdict.Scopes, RefreshedAt: begun, WrittenAt: now, Cursor: verdict.Cursor}
			before, err = b.Store.StartOrder(r.Context(), order.ID, tv, b.stateOf(uc.key, uc.asked), uc.address, uc.grantHeldFor, uc.stops[order.ID], now)
			return cover, err
		}()
		if errors.Is(err, ErrNoGrant) {
			noGrant("start").write(w)
			return
		}
		if errors.Is(err, ErrKeyUnusable) {
			writeUserError(w, http.StatusForbidden, "key_unusable", nil)
			return
		}
		if errors.Is(err, ErrStoppedSince) {
			writeUserError(w, http.StatusConflict, "stopped_since", nil)
			return
		}
		if err != nil {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
		if cover.Short {
			writeUserError(w, http.StatusForbidden, "insufficient_balance", insufficientBalance(uc.key, verdict, cover))
			return
		}
		if before == nil {
			writeUserError(w, http.StatusNotFound, "not_found", nil)
			return
		}
		logGrantee(uc, "start", order.ID)
	}
	payloadJSON, _ := json.Marshal(payload)
	fwdBody := body
	if fwdBody == nil {
		fwdBody = []byte{}
	}
	if r.Method == http.MethodDelete {
		b.serveUserDelete(w, r, uc, id, order, listing, payloadJSON, answerBy)
		return
	}
	forward := func(ctx context.Context) (int, []byte, error) {
		return b.ProviderGateway.Forward(ctx, listing, r.Method, forwardPath, fwdBody, payloadJSON)
	}
	var status int
	var respBody []byte
	if r.Method == http.MethodPost && strings.HasSuffix(forwardPath, "/archive") {
		// At the provider a stop waits behind every archive that came before it, so there is one at a time.
		res, _ := b.callUntil(r.Context(), "archive:"+order.ID, time.Time{}, forward)
		status, respBody, err = res.status, res.body, res.err
	} else {
		status, respBody, err = forward(r.Context())
	}
	if before != nil && startRefused(status, err) {
		b.takeBack(r.Context(), before)
	}
	if err != nil {
		if errors.Is(err, errIdentityUnavailable) {
			writeUserError(w, http.StatusServiceUnavailable, "identity_unavailable", nil)
			return
		}
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	if r.Method == http.MethodGet && status >= 200 && status < 300 {
		if _, _, ok := parsedJSONBody(status, respBody); ok {
			w.WriteHeader(http.StatusOK)
			w.Write(writeJSON(0, listEntry(*order, sandboxFields(respBody))))
			return
		}
	}
	b.writeProviderActionAnswer(w, r.Context(), uc, id, order, status, respBody, r.Method != http.MethodGet)
}

// takeBack puts an order back as a refused start found it. It tries again when that fails: whoever sent the start would
// pay for the sandbox from then on.
func (b *Broker) takeBack(ctx context.Context, before *Order) {
	for wait := 50 * time.Millisecond; ; wait *= 4 {
		err := b.Store.UndoStart(ctx, before, b.Now().Unix())
		if err == nil {
			return
		}
		if wait > time.Second {
			b.alertNow(alert.KindStartNotTakenBack, "a refused start could not be taken back: whoever sent it pays for the sandbox",
				map[string]any{"sandbox": before.SandboxID, "order": before.ID, "account": before.AccountID,
					"payer_before": before.KeyID, "error": err.Error()})
			return
		}
		time.Sleep(wait)
	}
}

// answerPendingDelete answers about a sandbox that is not open: whether one of these accounts is having it deleted.
func (b *Broker) answerPendingDelete(w http.ResponseWriter, ctx context.Context, id string, accounts ...string) {
	for _, account := range accounts {
		pending, err := b.Store.PendingDeleteForAccount(ctx, account, id)
		if err != nil {
			internalError().write(w)
			return
		}
		if pending {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			w.Write(writeJSON(0, map[string]any{"id": id, "state": "deleting"}))
			return
		}
	}
	writeUserError(w, http.StatusNotFound, "not_found", nil)
}

func (b *Broker) serveUserDelete(w http.ResponseWriter, r *http.Request, uc *userContext, id string, order *Order, listing *Listing, payloadJSON []byte, answerBy time.Time) {
	rowID, _, cerr := b.Store.CloseOrderWithDelete(r.Context(), order.ID, order.ProviderAppID, order.SandboxID, payloadJSON, b.Now().Unix())
	if cerr != nil {
		if errors.Is(cerr, ErrBackwardState) {
			b.answerPendingDelete(w, r.Context(), id, uc.key.AccountID)
			return
		}
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	if rowID > 0 && b.claimDeleteInflight(rowID) {
		res, inTime := b.callUntil(r.Context(), "delete:"+strconv.FormatInt(rowID, 10), answerBy, func(ctx context.Context) (int, []byte, error) {
			defer b.releaseDeleteInflight(rowID)
			status, respBody, err := b.sendProviderDelete(ctx, listing, order.SandboxID, payloadJSON)
			if settled(status, respBody, err) {
				if ferr := b.Store.FinishProviderDelete(ctx, rowID, b.Now().Unix()); ferr != nil {
					zap.L().Warn("could not mark a provider delete done", zap.Int64("id", rowID), zap.Error(ferr))
				}
			}
			return status, respBody, err
		})
		if inTime && settled(res.status, res.body, res.err) {
			b.answerConfirmedDelete(w, r.Context(), uc.key.AccountID, id, order, res.status, res.body)
			return
		}
	}
	w.WriteHeader(http.StatusAccepted)
	w.Write(writeJSON(0, map[string]any{"id": id, "state": "deleting"}))
}

func (b *Broker) answerConfirmedDelete(w http.ResponseWriter, ctx context.Context, accountID, id string, order *Order, status int, respBody []byte) {
	out, errAnswer, ok := parsedJSONBody(status, respBody)
	if !ok {
		if status >= 200 && status < 300 {
			fresh, ferr := b.Store.GetOrder(ctx, order.ID)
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
	merged := sandboxFields(respBody)
	merged["id"] = id
	merged["cpu"], merged["memory"], merged["disk"] = order.CPU, order.MemGB, order.DiskGB
	w.WriteHeader(status)
	w.Write(writeJSON(0, merged))
}

func (b *Broker) findOrderForAccount(ctx context.Context, accountID, sandboxID string) (*Order, error) {
	orders, err := b.Store.ListOrdersByAccount(ctx, accountID, OrderOpen)
	if err != nil {
		return nil, err
	}
	for i := range orders {
		if orders[i].SandboxID == sandboxID {
			return &orders[i], nil
		}
	}
	return nil, ErrNotFound
}
