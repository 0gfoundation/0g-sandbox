package acctbroker

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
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
	strangerLaneLimit        = 4
	strangerWait             = 2 * time.Second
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

func (b *Broker) serveCheckin(w http.ResponseWriter, r *http.Request) {
	body, err := readAllLimit(r, checkinBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	appID := r.Header.Get(appauth.AppIDHeader)
	if err != nil || r.Header.Get("X-Wallet-Address") != "" || !validAppIDForm(appID) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	url, status := b.acceptCheckin(r, appID, body)
	switch status {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(status)
		w.Write(writeJSON(status, map[string]any{"error": "busy"}))
		return
	default:
		w.WriteHeader(status)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	l, err := b.Store.GetBriefListing(ctx, appID)
	if err == nil && !b.checkedJustNow(l, url) {
		b.checkNow(ctx, appID, url)
		l, err = b.Store.GetBriefListing(ctx, appID)
	}
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{
		"app_id": l.AppID, "state": string(l.State), "note": l.ShownNote(), "code": l.Code,
	}))
}

// checkedJustNow: one that checks in all the time costs the scan and the registry
// no more than one that does it now and then.
func (b *Broker) checkedJustNow(l *Listing, url string) bool {
	age := b.Now().Unix() - l.CheckedAt
	return url == l.URL && age >= 0 && age < int64(b.checkinRest/time.Second)
}

// acceptCheckin proves who sends a check-in and keeps its time. Anybody can send
// one in any app's name, so an app that is not known yet passes the registry
// first, and only a few of those are looked up at once.
func (b *Broker) acceptCheckin(r *http.Request, appID string, body []byte) (string, int) {
	ctx := r.Context()
	newOwner := ""
	if _, err := b.Store.GetBriefListing(ctx, appID); isNotFound(err) {
		if b.refusedLately(appID) {
			return "", http.StatusUnauthorized
		}
		leave, ok := b.enterAsStranger(ctx)
		if !ok {
			return "", http.StatusTooManyRequests
		}
		defer leave()
		var status int
		if newOwner, status = b.ownerOfStranger(ctx, appID); status != http.StatusOK {
			return "", status
		}
	} else if err != nil {
		return "", http.StatusInternalServerError
	}
	view := &brokerAppView{b: b}
	anyApp := func(string) bool { return true }
	if _, _, err := appauth.Verify(cloneRequest(r, body), b.AppID, anyApp, view, b.appNonces, b.Now()); err != nil {
		return "", view.refusal()
	}
	var sub checkinBody
	if strictDecode(body, &sub) != nil || sub.URL == "" {
		return "", http.StatusBadRequest
	}
	if !b.insecureListings && validateProviderURL(sub.URL) != nil {
		return "", http.StatusBadRequest
	}
	now := b.Now().Unix()
	if newOwner != "" {
		if _, err := b.Store.MakeRoomForStranger(ctx, appID, maxNeverAdmitted); err != nil {
			zap.L().Warn("could not make room for a stranger", zap.String("app", appID), zap.Error(err))
		}
		if err := b.Store.AddListing(ctx, &Listing{AppID: appID, URL: sub.URL, Owner: newOwner,
			State: ListingPending, Admission: AdmissionPending, BrokerAppID: b.AppID, CreatedAt: now, UpdatedAt: now}); err != nil {
			zap.L().Error("could not store a new provider", zap.String("app", appID), zap.Error(err))
			return "", http.StatusInternalServerError
		}
	}
	if err := b.Store.TouchCheckin(ctx, appID, now); err != nil {
		zap.L().Warn("could not store the check-in time", zap.String("app", appID), zap.Error(err))
	}
	return sub.URL, http.StatusOK
}

func (b *Broker) enterAsStranger(ctx context.Context) (leave func(), ok bool) {
	b.strangerMu.Lock()
	if b.strangerLane == nil {
		b.strangerLane = make(chan struct{}, strangerLaneLimit)
	}
	lane := b.strangerLane
	b.strangerMu.Unlock()
	wait := time.NewTimer(strangerWait)
	defer wait.Stop()
	select {
	case lane <- struct{}{}:
		return func() { <-lane }, true
	case <-wait.C:
	case <-ctx.Done():
	}
	return nil, false
}

func (b *Broker) ownerOfStranger(ctx context.Context, appID string) (string, int) {
	owner, err := b.ownerOf(ctx, appID, 0)
	switch {
	case errors.Is(err, ErrAppNotVerified):
		b.rememberRefusal(appID)
		return "", http.StatusUnauthorized
	case err != nil:
		zap.L().Warn("could not look up an app that checked in", zap.String("app", appID), zap.Error(err))
		return "", http.StatusServiceUnavailable
	}
	return strings.ToLower(owner.Hex()), http.StatusOK
}

func (b *Broker) refusedLately(appID string) bool {
	b.strangerMu.Lock()
	defer b.strangerMu.Unlock()
	at, refused := b.strangerRefused[appID]
	return refused && b.Now().Sub(at) < strangerRefusalTTL
}

// rememberRefusal keeps at most strangerRefusalMaxMemory of them. One that is
// forgotten early costs another lookup, no more.
func (b *Broker) rememberRefusal(appID string) {
	now := b.Now()
	b.strangerMu.Lock()
	defer b.strangerMu.Unlock()
	if len(b.strangerRefused) >= strangerRefusalMaxMemory {
		maps.DeleteFunc(b.strangerRefused, func(_ string, at time.Time) bool { return now.Sub(at) >= strangerRefusalTTL })
	}
	for id := range b.strangerRefused {
		if len(b.strangerRefused) < strangerRefusalMaxMemory {
			break
		}
		delete(b.strangerRefused, id)
	}
	if b.strangerRefused == nil {
		b.strangerRefused = map[string]time.Time{}
	}
	b.strangerRefused[appID] = now
}

func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}
