package acctbroker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const (
	ListingTypeV1    = "0g-sandbox-listing-v1"
	DelistingTypeV1  = "0g-sandbox-delisting-v1"
	listingMaxWindow = 24 * time.Hour
)

type listingBody struct {
	AppID     string `json:"app_id"`
	ChainID   int64  `json:"chain_id"`
	ExpiresAt int64  `json:"expires_at"`
	Nonce     string `json:"nonce"`
	Payout    string `json:"payout"`
	Registry  string `json:"registry"`
	Type      string `json:"type"`
	URL       string `json:"url"`
}

func (b *Broker) resolveApp(ctx context.Context, appID string) (*resolvedApp, error) {
	now := b.Now()
	b.resolverMu.Lock()
	if b.resolverCache == nil {
		b.resolverCache = map[string]resolvedApp{}
	}
	if b.resolverCalls == nil {
		b.resolverCalls = map[string]*resolveCall{}
	}
	cached, cachedOK := b.resolverCache[appID]
	call, running := b.resolverCalls[appID]
	if cachedOK && cached.expiresAt.After(now) {
		if cached.expiresAt.Sub(now) < resolveBackgroundSlack && !running {
			b.startResolveLookupLocked(appID)
		}
		rc := cached
		b.resolverMu.Unlock()
		return &rc, nil
	}
	if !running {
		call = b.startResolveLookupLocked(appID)
	}
	b.resolverMu.Unlock()
	return b.waitResolveCall(appID, call)
}

func (b *Broker) startResolveLookupLocked(appID string) *resolveCall {
	call := &resolveCall{done: make(chan struct{})}
	b.resolverCalls[appID] = call
	go func() {
		lookupCtx, cancel := context.WithTimeout(context.Background(), resolveLookupLimit)
		defer cancel()
		var err error
		var entry resolvedApp
		if b.Resolver == nil {
			err = errors.New("acctbroker: no resolver configured")
		} else {
			now := b.Now()
			signer, pins, expiresAt, rerr := b.Resolver.Resolve(lookupCtx, appID)
			err = rerr
			if err == nil {
				entry = resolvedApp{signer: signer, tlsPins: pins, expiresAt: expiresAt}
				lease := b.resolverLease
				if lease > 0 && expiresAt.After(now.Add(lease)) {
					entry.expiresAt = now.Add(lease)
				}
			}
		}
		b.resolverMu.Lock()
		if err == nil {
			b.resolverCache[appID] = entry
		}
		delete(b.resolverCalls, appID)
		call.err = err
		call.resolved = entry
		b.resolverMu.Unlock()
		close(call.done)
	}()
	return call
}

func (b *Broker) waitResolveCall(appID string, call *resolveCall) (*resolvedApp, error) {
	timer := time.NewTimer(resolveWaitLimit)
	defer timer.Stop()
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		rc := call.resolved
		return &rc, nil
	case <-timer.C:
		return nil, fmt.Errorf("%w: %s", errLookupTimedOut, appID)
	}
}

func (b *Broker) SetInsecureListings(allow bool) {
	b.insecureListings = allow
}

func (b *Broker) PinsFor(ctx context.Context, appID string) ([]string, error) {
	resolved, err := b.resolveApp(ctx, appID)
	if err != nil {
		return nil, err
	}
	return resolved.tlsPins, nil
}

func (b *Broker) currentOwner(ctx context.Context, appID string) (common.Address, error) {
	now := b.Now()
	ttl := 10 * time.Minute
	b.ownerMu.Lock()
	if b.ownerCacheTTL > 0 {
		ttl = b.ownerCacheTTL
	}
	if b.ownerCache == nil {
		b.ownerCache = map[string]ownerEntry{}
	}
	cached, ok := b.ownerCache[appID]
	b.ownerMu.Unlock()
	if ok && now.Sub(cached.at) < ttl {
		return cached.owner, nil
	}
	owner, err := b.OwnerReader.AppOwner(ctx, appID)
	if err != nil {
		return common.Address{}, err
	}
	b.ownerMu.Lock()
	b.ownerCache[appID] = ownerEntry{owner: owner, at: now}
	b.ownerMu.Unlock()
	return owner, nil
}

const maxRateMicros = 1_000_000_000

func rateInRange(r *appauth.Rate) bool {
	return r.CPUKSecMicros >= 0 && r.CPUKSecMicros <= maxRateMicros &&
		r.MemGBKSecMicros >= 0 && r.MemGBKSecMicros <= maxRateMicros &&
		r.DiskGBKMinMicros >= 0 && r.DiskGBKMinMicros <= maxRateMicros
}

func recoverOwner(body []byte, sigHex string) (common.Address, error) {
	sig, err := hex.DecodeString(strings.TrimPrefix(sigHex, "0x"))
	if err != nil || len(sig) != 65 {
		return common.Address{}, errors.New("acctbroker: bad owner signature")
	}
	return appauth.Recover(body, sig)
}

func (b *Broker) HandleListingSubmit(ctx context.Context, body []byte, ownerSig string) []byte {
	now := b.Now()
	var sub listingBody
	if err := strictDecode(body, &sub); err != nil {
		return statusBody(http.StatusBadRequest)
	}
	if sub.Type != ListingTypeV1 {
		return statusBody(http.StatusBadRequest)
	}
	if sub.ChainID != b.ChainID || !strings.EqualFold(sub.Registry, b.Registry) {
		return statusBody(http.StatusBadRequest)
	}
	if !b.insecureListings {
		if err := validateProviderURL(sub.URL); err != nil {
			return statusBody(http.StatusBadRequest)
		}
	}
	if sub.ExpiresAt <= now.Unix() || sub.ExpiresAt > now.Add(listingMaxWindow).Unix() {
		return statusBody(http.StatusBadRequest)
	}
	owner, err := b.OwnerReader.AppOwner(ctx, sub.AppID)
	if err != nil {
		return statusBody(http.StatusBadGateway)
	}
	signer, err := recoverOwner(body, ownerSig)
	if err != nil || signer != owner {
		return statusBody(http.StatusUnauthorized)
	}
	resolved, err := b.resolveApp(ctx, sub.AppID)
	if err != nil {
		return statusBody(http.StatusBadGateway)
	}
	info, err := b.InfoClient.FetchInfo(ctx, sub.URL, resolved.tlsPins)
	if err != nil {
		return statusBody(http.StatusBadGateway)
	}
	snaps, err := b.InfoClient.FetchSnapshots(ctx, sub.URL, resolved.tlsPins)
	if err != nil {
		return statusBody(http.StatusBadGateway)
	}
	if note, err := b.Store.ReplaceProviderSnapshots(ctx, sub.AppID, snaps); err != nil {
		return statusBody(http.StatusInternalServerError)
	} else if err := b.Store.SetListingRefreshNote(ctx, sub.AppID, note); err != nil {
		zap.L().Warn("could not store the listing refresh note", zap.String("app", sub.AppID), zap.Error(err))
	}
	fresh, err := b.Store.ConsumeListingNonce(ctx, sub.Nonce, sub.ExpiresAt)
	if err != nil {
		return statusBody(http.StatusInternalServerError)
	}
	if !fresh {
		return statusBody(http.StatusBadRequest)
	}
	prev, err := b.Store.GetListing(ctx, sub.AppID)
	firstListed := int64(0)
	if err == nil && prev.FirstListedAt > 0 {
		firstListed = prev.FirstListedAt
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return statusBody(http.StatusInternalServerError)
	}
	if firstListed == 0 {
		firstListed = now.Unix()
	}
	state := ListingListed
	if info.BrokerAppID != b.AppID || !rateInRange(&info.Rate) {
		state = ListingSuspended
	}
	l := &Listing{
		AppID: sub.AppID, URL: sub.URL, Registry: sub.Registry, Payout: sub.Payout,
		ChainID: sub.ChainID, Owner: strings.ToLower(owner.Hex()), Nonce: sub.Nonce,
		ExpiresAt: sub.ExpiresAt, State: state, Rate: info.Rate,
		SealedOnly: info.SealedOnly, BrokerAppID: info.BrokerAppID,
		FirstListedAt: firstListed, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if _, err := b.storeListing(sub.AppID, state == ListingListed, func() (bool, error) {
		return true, b.Store.UpsertListing(ctx, l)
	}); err != nil {
		return statusBody(http.StatusInternalServerError)
	}
	b.forgetListingFailures(sub.AppID)
	if info.BrokerAppID != b.AppID {
		return statusBody(http.StatusForbidden)
	}
	return statusBody(http.StatusOK)
}

func (b *Broker) HandleDelisting(ctx context.Context, appID string, body []byte, ownerSig string) ([]byte, error) {
	now := b.Now()
	var sub listingBody
	if err := strictDecode(body, &sub); err != nil {
		return statusBody(http.StatusBadRequest), nil
	}
	if sub.Type != DelistingTypeV1 || sub.AppID != appID || sub.ChainID != b.ChainID || !strings.EqualFold(sub.Registry, b.Registry) {
		return statusBody(http.StatusBadRequest), nil
	}
	if sub.ExpiresAt <= now.Unix() || sub.ExpiresAt > now.Add(listingMaxWindow).Unix() {
		return statusBody(http.StatusBadRequest), nil
	}
	owner, err := b.OwnerReader.AppOwner(ctx, appID)
	if err != nil {
		return statusBody(http.StatusBadGateway), nil
	}
	signer, err := recoverOwner(body, ownerSig)
	if err != nil || signer != owner {
		return statusBody(http.StatusUnauthorized), nil
	}
	fresh, err := b.Store.ConsumeListingNonce(ctx, sub.Nonce, sub.ExpiresAt)
	if err != nil {
		return statusBody(http.StatusInternalServerError), err
	}
	if !fresh {
		return statusBody(http.StatusBadRequest), nil
	}
	if _, err := b.storeListing(appID, false, func() (bool, error) {
		return true, b.Store.SetListingState(ctx, appID, ListingRemoved)
	}); err != nil {
		return statusBody(http.StatusInternalServerError), err
	}
	return statusBody(http.StatusOK), nil
}

const (
	refreshNoteResolver     = "resolver failed"
	refreshNoteOwnerUnread  = "owner unreadable"
	refreshNoteUnreachable  = "provider unreachable"
	refreshNoteOwnerChanged = "owner changed"
	refreshNoteUnverified   = "app no longer verified"
	refreshNoteOtherBroker  = "broker_app_id is not this broker"
	refreshNoteRateRange    = "rate out of range"
)

var listingWorkerTimeout = 20 * time.Second

func (b *Broker) storeListing(appID string, trusted bool, store func() (bool, error)) (bool, error) {
	b.listingStateMu.Lock()
	defer b.listingStateMu.Unlock()
	applied, err := store()
	if err != nil || !applied {
		return applied, err
	}
	if trusted {
		b.SetTrustedApp(appID)
	} else {
		b.UnsetTrustedApp(appID)
	}
	return true, nil
}

func (b *Broker) forgetListingFailures(appID string) {
	b.listingFailMu.Lock()
	defer b.listingFailMu.Unlock()
	delete(b.listingFails, appID)
}

func (b *Broker) recordListingFailure(ctx context.Context, l Listing, note string) {
	b.listingFailMu.Lock()
	if b.listingFails == nil {
		b.listingFails = map[string]int{}
	}
	b.listingFails[l.AppID]++
	streak := b.listingFails[l.AppID]
	b.listingFailMu.Unlock()
	if err := b.Store.UpdateListingNote(ctx, l.AppID, l.Nonce, note); err != nil {
		zap.L().Warn("could not store the listing refresh note", zap.String("app", l.AppID), zap.Error(err))
		return
	}
	if streak < 3 {
		return
	}
	b.suspendListing(ctx, l, note)
}

func (b *Broker) suspendListing(ctx context.Context, l Listing, note string) {
	alreadySuspended := false
	if current, err := b.Store.GetListing(ctx, l.AppID); err == nil {
		alreadySuspended = current.State == ListingSuspended
	}
	applied, err := b.storeListing(l.AppID, false, func() (bool, error) {
		return b.Store.UpdateListingOutcome(ctx, l.AppID, l.Nonce, ListingSuspended, note, b.Now().Unix())
	})
	if err != nil {
		zap.L().Error("could not suspend a listing", zap.String("app", l.AppID), zap.String("note", note), zap.Error(err))
		return
	}
	if applied && !alreadySuspended {
		b.alertNow(alert.KindListingSuspended, "a provider's listing was suspended",
			map[string]any{"app": l.AppID, "note": note})
	}
}

type listingCheck struct {
	state ListingState
	note  string
	info  *ProviderInfo
	snaps []SnapshotSize
}

func (b *Broker) checkListing(ctx context.Context, l Listing) listingCheck {
	ctx, cancel := context.WithTimeout(ctx, listingWorkerTimeout)
	defer cancel()
	resolved, err := b.resolveApp(ctx, l.AppID)
	if errors.Is(err, ErrAppNotVerified) {
		return listingCheck{state: ListingSuspended, note: refreshNoteUnverified}
	}
	if err != nil {
		return listingCheck{note: refreshNoteResolver}
	}
	owner, err := b.currentOwner(ctx, l.AppID)
	if errors.Is(err, ErrAppNotVerified) {
		return listingCheck{state: ListingSuspended, note: refreshNoteUnverified}
	}
	if err != nil {
		return listingCheck{note: refreshNoteOwnerUnread}
	}
	if strings.ToLower(owner.Hex()) != l.Owner {
		return listingCheck{state: ListingSuspended, note: refreshNoteOwnerChanged}
	}
	info, err := b.InfoClient.FetchInfo(ctx, l.URL, resolved.tlsPins)
	if err != nil {
		zap.L().Info("listing /api/info failed", zap.String("app", l.AppID), zap.Error(err))
		return listingCheck{note: refreshNoteUnreachable}
	}
	if info.BrokerAppID != b.AppID {
		return listingCheck{state: ListingSuspended, note: refreshNoteOtherBroker}
	}
	if !rateInRange(&info.Rate) {
		return listingCheck{state: ListingSuspended, note: refreshNoteRateRange}
	}
	snaps, err := b.InfoClient.FetchSnapshots(ctx, l.URL, resolved.tlsPins)
	if err != nil {
		zap.L().Info("listing snapshot list failed", zap.String("app", l.AppID), zap.Error(err))
		return listingCheck{note: refreshNoteUnreachable}
	}
	return listingCheck{state: ListingListed, info: info, snaps: snaps}
}

func (b *Broker) recordListingAnswer(ctx context.Context, l Listing, c listingCheck) {
	b.forgetListingFailures(l.AppID)
	if c.state != ListingListed {
		b.suspendListing(ctx, l, c.note)
		return
	}
	applied, err := b.storeListing(l.AppID, true, func() (bool, error) {
		applied, _, err := b.Store.UpdateListingRefreshed(ctx, l.AppID, l.Nonce, c.info.Rate, c.info.SealedOnly, c.info.BrokerAppID, ListingListed, c.snaps, b.Now().Unix())
		return applied, err
	})
	if err != nil {
		zap.L().Error("could not store a listing refresh update", zap.String("app", l.AppID), zap.Error(err))
	} else if !applied {
		zap.L().Info("a listing changed while it was being refreshed; the newer data stays", zap.String("app", l.AppID))
	}
}

func (b *Broker) refreshOneListing(ctx context.Context, l Listing) {
	c := b.checkListing(ctx, l)
	if ctx.Err() != nil {
		return
	}
	saveCtx := context.WithoutCancel(ctx)
	if c.state == "" {
		b.recordListingFailure(saveCtx, l, c.note)
		return
	}
	b.recordListingAnswer(saveCtx, l, c)
}

func (b *Broker) refreshChangedPrice(ctx context.Context, l Listing) {
	if !b.claimListingRefresh(l.AppID) {
		return
	}
	defer b.releaseListingRefresh(l.AppID)
	if c := b.checkListing(ctx, l); c.state != "" {
		b.recordListingAnswer(context.WithoutCancel(ctx), l, c)
	}
}

func (b *Broker) claimListingRefresh(appID string) bool {
	_, loaded := b.listingInFlight.LoadOrStore(appID, struct{}{})
	return !loaded
}

func (b *Broker) releaseListingRefresh(appID string) {
	b.listingInFlight.Delete(appID)
}

func (b *Broker) refreshPass(ctx context.Context, only map[string]bool) error {
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshMaxConcurrency)
	for _, l := range listings {
		if l.State == ListingRemoved {
			continue
		}
		if only != nil && !only[l.AppID] {
			continue
		}
		if !b.claimListingRefresh(l.AppID) {
			continue
		}
		l := l
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer b.releaseListingRefresh(l.AppID)
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a listing refresh worker panicked",
						zap.String("app", l.AppID), zap.Any("panic", r))
				}
			}()
			b.refreshOneListing(ctx, l)
		}()
	}
	wg.Wait()
	return nil
}

func (b *Broker) RefreshListings(ctx context.Context) error {
	return b.refreshPass(ctx, nil)
}

func (b *Broker) RefreshFailingListings(ctx context.Context) error {
	b.listingFailMu.Lock()
	failing := make(map[string]bool, len(b.listingFails))
	for appID := range b.listingFails {
		failing[appID] = true
	}
	b.listingFailMu.Unlock()
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return err
	}
	for _, l := range listings {
		if l.State == ListingSuspended {
			failing[l.AppID] = true
		}
	}
	return b.refreshPass(ctx, failing)
}

func (b *Broker) ListPublicListings(ctx context.Context) ([]byte, error) {
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return nil, err
	}
	snaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	type publicSnapshot struct {
		Name         string `json:"name"`
		CPU          int64  `json:"cpu"`
		MemGB        int64  `json:"mem_gb"`
		DiskGB       int64  `json:"disk_gb"`
		HourlyMicros int64  `json:"hourly_micros"`
	}
	type publicListing struct {
		AppID       string           `json:"app_id"`
		URL         string           `json:"url"`
		State       string           `json:"state"`
		Rate        appauth.Rate     `json:"rate"`
		SealedOnly  bool             `json:"sealed_only"`
		RefreshNote string           `json:"refresh_note"`
		Snapshots   []publicSnapshot `json:"snapshots"`
	}
	out := []publicListing{}
	for _, l := range listings {
		if l.State != ListingListed && l.State != ListingSuspended {
			continue
		}
		entry := publicListing{AppID: l.AppID, URL: l.URL, State: string(l.State), Rate: l.Rate, SealedOnly: l.SealedOnly,
			RefreshNote: l.RefreshNote, Snapshots: []publicSnapshot{}}
		if l.State != ListingListed {
			out = append(out, entry)
			continue
		}
		for _, sn := range snaps[l.AppID] {
			if !validSize(sn.CPU, sn.MemGB, sn.DiskGB) {
				continue
			}
			entry.Snapshots = append(entry.Snapshots, publicSnapshot{Name: sn.Name, CPU: sn.CPU, MemGB: sn.MemGB, DiskGB: sn.DiskGB,
				HourlyMicros: appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate)})
		}
		out = append(out, entry)
	}
	return writeJSON(http.StatusOK, map[string]any{"listings": out}), nil
}
