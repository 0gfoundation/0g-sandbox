package acctbroker

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const checkinBodyLimit = 4 << 10

const (
	noteIdentityFailed  = "identity lookup failed"
	noteUnverified      = "app no longer verified"
	noteCodeUnreadable  = "code unreadable"
	noteCodeNotApproved = "code not approved"
	noteOwnerUnreadable = "owner unreadable"
	noteUnreachable     = "provider unreachable"
	noteOtherBroker     = "it works for another broker"
	notePriceRange      = "price out of range"
	noteOwnerChanged    = "the app has another owner now"
	codeUnchecked       = "unchecked"
)

var (
	checkTotalLimit          = 30 * time.Second
	strangerLaneLimit        = 4
	strangerRefusalMaxMemory = 1000
	strangerRefusalTTL       = time.Minute
	maxNeverAdmitted         = 200
)

type checkinBody struct {
	URL string `json:"url"`
}

func validAppIDForm(appID string) bool {
	if len(appID) < 1 || len(appID) > 128 {
		return false
	}
	for _, c := range appID {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func (b *Broker) strangerGate(ctx context.Context, appID string) (common.Address, int) {
	now := b.Now()
	b.strangerMu.Lock()
	if b.strangerRefused == nil {
		b.strangerRefused = map[string]time.Time{}
	}
	if at, seen := b.strangerRefused[appID]; seen && now.Sub(at) < strangerRefusalTTL {
		b.strangerMu.Unlock()
		return common.Address{}, http.StatusUnauthorized
	}
	if len(b.strangerRefused) > strangerRefusalMaxMemory {
		for id, at := range b.strangerRefused {
			if now.Sub(at) >= strangerRefusalTTL {
				delete(b.strangerRefused, id)
			}
		}
	}
	b.strangerMu.Unlock()

	if !b.claimStrangerLane() {
		return common.Address{}, http.StatusTooManyRequests
	}
	defer b.releaseStrangerLane()
	owner, err := b.OwnerReader.AppOwner(ctx, appID)
	if err != nil {
		b.strangerMu.Lock()
		b.strangerRefused[appID] = now
		b.strangerMu.Unlock()
		return common.Address{}, http.StatusUnauthorized
	}
	return owner, 0
}

func (b *Broker) claimStrangerLane() bool {
	b.strangerMu.Lock()
	if b.strangerLane == nil {
		b.strangerLane = make(chan struct{}, strangerLaneLimit)
	}
	b.strangerMu.Unlock()
	select {
	case b.strangerLane <- struct{}{}:
		return true
	default:
		return false
	}
}

func (b *Broker) releaseStrangerLane() {
	b.strangerMu.Lock()
	lane := b.strangerLane
	b.strangerMu.Unlock()
	if lane == nil {
		return
	}
	<-lane
}

func (b *Broker) serveCheckin(w http.ResponseWriter, r *http.Request) {
	body, err := readAllLimit(r, checkinBodyLimit)
	if err != nil {
		if err == errBodyTooLarge {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	appID := r.Header.Get(appauth.AppIDHeader)
	if appID != "" && r.Header.Get("X-Wallet-Address") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !validAppIDForm(appID) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, err = b.Store.GetListing(r.Context(), appID)
	known := err == nil
	if err != nil && !isNotFound(err) {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	owner := common.Address{}
	if !known {
		var status int
		owner, status = b.strangerGate(r.Context(), appID)
		if status == http.StatusUnauthorized {
			w.WriteHeader(status)
			return
		}
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(status)
			w.Write(writeJSON(status, map[string]any{"error": "busy"}))
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	view := &brokerAppView{b: b}
	trustAll := func(string) bool { return true }
	verifiedAppID, _, err := appauth.Verify(cloneRequest(r, body), b.AppID, trustAll, view, b.appNonces, b.Now())
	if err != nil {
		status := http.StatusUnauthorized
		if view.timedOut {
			status = http.StatusServiceUnavailable
		}
		w.WriteHeader(status)
		return
	}
	var sub checkinBody
	if strictDecode(body, &sub) != nil || sub.URL == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !b.insecureListings {
		if err := validateProviderURL(sub.URL); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	now := b.Now().Unix()
	l, err := b.Store.GetListing(r.Context(), verifiedAppID)
	if err != nil {
		if !isNotFound(err) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := b.Store.MakeRoomForStranger(r.Context(), verifiedAppID, maxNeverAdmitted); err != nil {
			zap.L().Warn("could not make room for a stranger", zap.String("app", verifiedAppID), zap.Error(err))
		}
		l = &Listing{AppID: verifiedAppID, URL: sub.URL, Owner: strings.ToLower(owner.Hex()),
			State: ListingPending, Admission: AdmissionPending, BrokerAppID: b.AppID,
			CreatedAt: now, UpdatedAt: now}
		if err := b.Store.UpsertListing(r.Context(), l); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		l, err = b.Store.GetListing(r.Context(), verifiedAppID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	if err := b.Store.TouchCheckin(r.Context(), verifiedAppID, now); err != nil {
		zap.L().Warn("could not store the check-in time", zap.String("app", verifiedAppID), zap.Error(err))
	}
	if _, underWay := b.checkInFlight.LoadOrStore(verifiedAppID, struct{}{}); !underWay {
		inner, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), checkTotalLimit)
		b.runCheckWithRetry(inner, *l, sub.URL)
		cancel()
		b.checkInFlight.Delete(verifiedAppID)
		l, err = b.Store.GetListing(context.WithoutCancel(r.Context()), verifiedAppID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else {
		fresh, ferr := b.Store.GetListing(r.Context(), verifiedAppID)
		if ferr == nil {
			l = fresh
		}
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{
		"app_id": l.AppID, "state": string(l.State), "note": l.RefreshNote, "code": l.Code,
	}))
}

func isNotFound(err error) bool {
	return err == ErrNotFound
}
