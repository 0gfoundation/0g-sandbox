package acctbroker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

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
	b.resolverMu.Unlock()

	if cachedOK && cached.expiresAt.After(now) {
		if cached.expiresAt.Sub(now) < resolveBackgroundSlack && !running {
			b.startResolveLookup(appID)
		}
		rc := cached
		return &rc, nil
	}
	if !running {
		call = b.startResolveLookup(appID)
	}
	return b.waitResolveCall(appID, call)
}

func (b *Broker) startResolveLookup(appID string) *resolveCall {
	call := &resolveCall{done: make(chan struct{})}
	b.resolverMu.Lock()
	b.resolverCalls[appID] = call
	b.resolverMu.Unlock()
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
	if b.ownerCacheTTL == 0 {
		b.ownerCacheTTL = 10 * time.Minute
	}
	b.ownerMu.Lock()
	if b.ownerCache == nil {
		b.ownerCache = map[string]ownerEntry{}
	}
	cached, ok := b.ownerCache[appID]
	ttl := b.ownerCacheTTL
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
	if err := b.Store.UpsertListing(ctx, l); err != nil {
		return statusBody(http.StatusInternalServerError)
	}
	if state == ListingListed {
		b.SetTrustedApp(sub.AppID)
		return statusBody(http.StatusOK)
	}
	b.UnsetTrustedApp(sub.AppID)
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
	if err := b.Store.SetListingState(ctx, appID, ListingRemoved); err != nil {
		return statusBody(http.StatusInternalServerError), err
	}
	b.UnsetTrustedApp(appID)
	return statusBody(http.StatusOK), nil
}

func (b *Broker) RefreshListings(ctx context.Context) error {
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return err
	}
	for _, l := range listings {
		if l.State == ListingRemoved {
			continue
		}
		ok := true
		refreshNote := ""
		if _, err := b.resolveApp(ctx, l.AppID); err != nil {
			ok = false
			refreshNote = "resolver failed"
		}
		if ok {
			owner, err := b.currentOwner(ctx, l.AppID)
			if err != nil || strings.ToLower(owner.Hex()) != l.Owner {
				ok = false
				refreshNote = "owner changed or unreadable"
			}
		}
		if ok {
			resolved, err := b.resolveApp(ctx, l.AppID)
			if err != nil {
				ok = false
			} else if info, err := b.InfoClient.FetchInfo(ctx, l.URL, resolved.tlsPins); err != nil {
				ok = false
				refreshNote = "info failed: " + err.Error()
			} else {
				snaps, err := b.InfoClient.FetchSnapshots(ctx, l.URL, resolved.tlsPins)
				if err != nil {
					ok = false
					refreshNote = "snapshot list failed: " + err.Error()
				} else {
					note, err := b.Store.ReplaceProviderSnapshots(ctx, l.AppID, snaps)
					if err != nil {
						ok = false
						refreshNote = "snapshot list failed: " + err.Error()
					} else {
						refreshNote = note
					}
				}
				if ok {
					l.Rate = info.Rate
					l.SealedOnly = info.SealedOnly
					l.BrokerAppID = info.BrokerAppID
					l.UpdatedAt = b.Now().Unix()
					if err := b.Store.UpsertListing(ctx, &l); err != nil {
						zap.L().Error("could not store a listing refresh update", zap.String("app", l.AppID), zap.Error(err))
					}
					if info.BrokerAppID != b.AppID || !rateInRange(&info.Rate) {
						ok = false
						refreshNote = "info rejected: broker_app_id or rate out of range"
					}
				}
			}
		}
		if err := b.Store.SetListingRefreshNote(ctx, l.AppID, refreshNote); err != nil {
			zap.L().Warn("could not store the listing refresh note", zap.String("app", l.AppID), zap.Error(err))
		}
		target := ListingListed
		if !ok {
			target = ListingSuspended
		}
		if l.State != target {
			if err := b.Store.SetListingState(ctx, l.AppID, target); err != nil {
				return err
			}
		}
		if target == ListingListed {
			b.SetTrustedApp(l.AppID)
		} else {
			b.UnsetTrustedApp(l.AppID)
		}
	}
	return nil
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
		if l.State != ListingListed {
			continue
		}
		entry := publicListing{AppID: l.AppID, URL: l.URL, State: string(l.State), Rate: l.Rate, SealedOnly: l.SealedOnly, RefreshNote: l.RefreshNote}
		for _, sn := range snaps[l.AppID] {
			entry.Snapshots = append(entry.Snapshots, publicSnapshot{Name: sn.Name, CPU: sn.CPU, MemGB: sn.MemGB, DiskGB: sn.DiskGB,
				HourlyMicros: appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate)})
		}
		out = append(out, entry)
	}
	return writeJSON(http.StatusOK, map[string]any{"listings": out}), nil
}
