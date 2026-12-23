package acctbroker

import (
	"errors"
	"net/http"

	"go.uber.org/zap"
)

func orderContext(o *Order) *userContext {
	return &userContext{
		address:    o.KeyID,
		key:        Key{AccountID: o.AccountID, PrincipalID: o.PrincipalID, KeyID: o.KeyID, Products: []string{"sandbox"}},
		granteeApp: o.OrderedByApp,
		forKey:     o.ForKey,
	}
}

func (b *Broker) userAndOrderFor(w http.ResponseWriter, r *http.Request, caller string, m walletMessage) (*userContext, *Order, []byte, bool) {
	id := r.PathValue("id")
	start := r.Method == http.MethodPost && r.URL.Path == "/api/sandbox/"+id+"/start"
	known, err := b.Store.GranteeKnown(r.Context(), caller)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return nil, nil, nil, false
	}
	if known {
		order, ferr := b.Store.FindOrderByOrderer(r.Context(), caller, id)
		if ferr != nil && !errors.Is(ferr, ErrNotFound) {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return nil, nil, nil, false
		}
		if order == nil {
			if r.Method == http.MethodDelete {
				pending, perr := b.Store.PendingDeleteOfOrderer(r.Context(), caller, id)
				if perr == nil && pending {
					w.WriteHeader(http.StatusAccepted)
					w.Write(writeJSON(0, map[string]any{"id": id, "state": "deleting"}))
					return nil, nil, nil, false
				}
			}
			writeUserError(w, http.StatusNotFound, "not_found", nil)
			return nil, nil, nil, false
		}
		if start {
			act, ref, ok := b.actingFor(r.Context(), caller, order.KeyID, "start")
			if !ok {
				writeRefusal(w, ref)
				return nil, nil, nil, false
			}
			if act.uc.key.AccountID != order.AccountID {
				writeUserError(w, http.StatusForbidden, "no_grant", map[string]any{"action": "start"})
				return nil, nil, nil, false
			}
			act.uc.granteeApp = order.OrderedByApp
			zap.L().Info("a grantee acted for a key",
				zap.String("app", order.OrderedByApp), zap.String("action", "start"),
				zap.String("order", order.ID), zap.String("key", act.uc.address))
			body, ok := b.holdUserBody(w, r, &m, userBodyLimit)
			if !ok {
				return nil, nil, nil, false
			}
			return act.uc, order, body, true
		}
		body, ok := b.holdUserBody(w, r, &m, userBodyLimit)
		if !ok {
			return nil, nil, nil, false
		}
		return orderContext(order), order, body, true
	}
	key, kerr := b.readKeyUsability(r.Context(), caller)
	if kerr != nil {
		if errors.Is(kerr, errKeyMarkUnwritten) {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return nil, nil, nil, false
		}
		if errors.Is(kerr, ErrKeyUnknown) {
			writeUserError(w, http.StatusForbidden, "unknown_key", nil)
			return nil, nil, nil, false
		}
		writeUserError(w, http.StatusServiceUnavailable, "account_unavailable", nil)
		return nil, nil, nil, false
	}
	if !keyUsableNow(key, b.Now().Unix()) {
		writeUserError(w, http.StatusForbidden, "key_not_usable", nil)
		return nil, nil, nil, false
	}
	body, ok := b.holdUserBody(w, r, &m, userBodyLimit)
	if !ok {
		return nil, nil, nil, false
	}
	order, ferr := b.findOrderForAccount(r.Context(), key.AccountID, id)
	if ferr != nil {
		if errors.Is(ferr, ErrNotFound) {
			if r.Method == http.MethodDelete {
				b.answerPendingDelete(w, r.Context(), key.AccountID, id)
				return nil, nil, nil, false
			}
			writeUserError(w, http.StatusNotFound, "not_found", nil)
			return nil, nil, nil, false
		}
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return nil, nil, nil, false
	}
	return &userContext{address: caller, key: key}, order, body, true
}
