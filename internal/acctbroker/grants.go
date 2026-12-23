package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const grantBodyLimit = 4 << 10

const grantMaxValidAhead = 366 * 86400

func grantActionKnown(a string) bool {
	return a == "create" || a == "start" || a == "stop" || a == "delete"
}

type grantBody struct {
	Actions    []string `json:"actions"`
	ValidUntil int64    `json:"valid_until"`
}

func parseGrantBody(raw []byte, now int64) (grantBody, error) {
	var p grantBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("the grant body is not a grant: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return p, fmt.Errorf("unexpected data after the grant object")
	}
	if len(p.Actions) == 0 {
		return p, fmt.Errorf("actions must not be empty")
	}
	seen := make(map[string]bool, len(p.Actions))
	for _, a := range p.Actions {
		if !grantActionKnown(a) {
			return p, fmt.Errorf("unknown action %q", a)
		}
		if seen[a] {
			return p, fmt.Errorf("duplicate action %q", a)
		}
		seen[a] = true
	}
	if p.ValidUntil == 0 {
		return p, fmt.Errorf("valid_until is required")
	}
	if p.ValidUntil <= now {
		return p, fmt.Errorf("valid_until must be in the future")
	}
	if p.ValidUntil > now+grantMaxValidAhead {
		return p, fmt.Errorf("valid_until must be at most 366 days ahead")
	}
	return p, nil
}

func (b *Broker) SetGranteeApps(apps []string) {
	b.granteeApps = apps
}

func (b *Broker) GranteeApps() []string {
	return b.granteeApps
}

func (b *Broker) granteeAppID(ctx context.Context, grantee string) (string, bool, int) {
	signers := map[string]string{}
	unanswered := false
	for _, appID := range b.granteeApps {
		resolved, err := b.resolveApp(ctx, appID)
		if err != nil {
			if !errors.Is(err, ErrAppNotVerified) {
				unanswered = true
			}
			continue
		}
		signers[strings.ToLower(resolved.signer.Hex())] = appID
	}
	if appID, ok := signers[strings.ToLower(grantee)]; ok {
		return appID, true, 0
	}
	if unanswered {
		return "", false, http.StatusServiceUnavailable
	}
	return "", false, http.StatusForbidden
}

func writeGrantJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(writeJSON(status, v))
}

func (b *Broker) serveGrantCreate(w http.ResponseWriter, r *http.Request) {
	addr, m, err := b.verifyWallet(r)
	if errors.Is(err, appauth.ErrMixedAuth) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	key, err := b.readKeyUsability(r.Context(), strings.ToLower(addr.Hex()))
	if err != nil {
		if errors.Is(err, errKeyMarkUnwritten) {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
		if errors.Is(err, ErrKeyUnknown) {
			writeUserError(w, http.StatusForbidden, "unknown_key", nil)
			return
		}
		writeUserError(w, http.StatusServiceUnavailable, "account_unavailable", nil)
		return
	}
	if !keyUsableNow(key, b.Now().Unix()) {
		writeUserError(w, http.StatusForbidden, "key_not_usable", nil)
		return
	}
	body, err := readAllLimit(r, grantBodyLimit)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
			return
		}
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if !walletBodyMatches(m, body) {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	now := b.Now().Unix()
	parsed, perr := parseGrantBody(body, now)
	if perr != nil {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": perr.Error()})
		return
	}
	var signed grantBody
	if serr := strictDecode(m.Payload, &signed); serr != nil ||
		!sameActions(signed.Actions, parsed.Actions) || signed.ValidUntil != parsed.ValidUntil {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_request", "field": "payload"})
		return
	}
	grantee := m.ResourceID
	if !common.IsHexAddress(grantee) {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": "grantee must be an address"})
		return
	}
	granteeAddr := common.HexToAddress(grantee)
	if granteeAddr == (common.Address{}) {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": "grantee must not be the zero address"})
		return
	}
	if strings.EqualFold(grantee, addr.Hex()) {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": "grantee must not be the signer"})
		return
	}
	appID, ok, status := b.granteeAppID(r.Context(), grantee)
	if !ok {
		if status == http.StatusServiceUnavailable {
			writeUserError(w, http.StatusServiceUnavailable, "registry_unavailable", nil)
			return
		}
		writeUserError(w, http.StatusForbidden, "grantee_not_allowed", nil)
		return
	}
	owner := strings.ToLower(addr.Hex())
	grant := Grant{
		Owner: owner, Grantee: strings.ToLower(grantee), AppID: appID,
		Actions: parsed.Actions, ValidUntil: parsed.ValidUntil, CreatedAt: now,
	}
	if err := b.Store.PutGrant(r.Context(), grant); err != nil {
		zap.L().Error("could not store a grant", zap.String("owner", owner), zap.String("app", appID), zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	writeGrantJSON(w, http.StatusOK, grant)
}

func sameActions(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (b *Broker) serveGrantList(w http.ResponseWriter, r *http.Request) {
	addr, m, err := b.verifyWallet(r)
	if errors.Is(err, appauth.ErrMixedAuth) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	if !walletBodyMatches(m, nil) {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	owner := strings.ToLower(addr.Hex())
	all, err := b.Store.GrantsOfOwner(r.Context(), owner)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	now := b.Now().Unix()
	live := []Grant{}
	for _, g := range all {
		if g.Ended(now) {
			continue
		}
		live = append(live, g)
	}
	writeGrantJSON(w, http.StatusOK, map[string]any{"grants": live})
}

func (b *Broker) serveGrantRevoke(w http.ResponseWriter, r *http.Request) {
	addr, m, err := b.verifyWallet(r)
	if errors.Is(err, appauth.ErrMixedAuth) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	grantee := r.PathValue("grantee")
	if m.ResourceID != grantee {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	if !common.IsHexAddress(grantee) {
		writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": "grantee must be an address"})
		return
	}
	if !walletBodyMatches(m, nil) {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	revoked, err := b.Store.DeleteGrant(r.Context(), strings.ToLower(addr.Hex()), grantee)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	writeGrantJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (b *Broker) serveGrantLookup(w http.ResponseWriter, r *http.Request) {
	addr, m, err := b.verifyWallet(r)
	if errors.Is(err, appauth.ErrMixedAuth) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	if !walletBodyMatches(m, nil) {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	owner := r.PathValue("owner")
	grantee := r.PathValue("grantee")
	if !common.IsHexAddress(owner) || !common.IsHexAddress(grantee) {
		writeGrantJSON(w, http.StatusNotFound, map[string]any{"error": "no grant"})
		return
	}
	caller := strings.ToLower(addr.Hex())
	if caller != strings.ToLower(owner) && caller != strings.ToLower(grantee) {
		writeGrantJSON(w, http.StatusNotFound, map[string]any{"error": "no grant"})
		return
	}
	g, err := b.Store.GetGrant(r.Context(), owner, grantee)
	if err != nil || g == nil || g.Ended(b.Now().Unix()) {
		writeGrantJSON(w, http.StatusNotFound, map[string]any{"error": "no grant"})
		return
	}
	writeGrantJSON(w, http.StatusOK, g)
}

func (b *Broker) grantAllows(ctx context.Context, owner, grantee, action string, now int64) bool {
	g, err := b.Store.GetGrant(ctx, owner, grantee)
	if err != nil || g == nil {
		return false
	}
	if g.Ended(now) {
		return false
	}
	if action == "" {
		return true
	}
	for _, a := range g.Actions {
		if a == action {
			return true
		}
	}
	return false
}
