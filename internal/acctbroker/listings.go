package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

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

func (b *Broker) claimCheck(appID string) bool {
	_, loaded := b.checkInFlight.LoadOrStore(appID, struct{}{})
	return !loaded
}

func (b *Broker) releaseCheck(appID string) {
	b.checkInFlight.Delete(appID)
}

var strangerSilence = 7 * 24 * time.Hour

func (b *Broker) refreshPass(ctx context.Context, only map[string]bool) error {
	full := only == nil
	if full {
		if _, err := b.Store.DropSilentStrangers(ctx, b.Now().Add(-strangerSilence).Unix()); err != nil {
			zap.L().Warn("could not drop silent strangers", zap.Error(err))
		}
	}
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return err
	}
	neverAdmitted, err := b.Store.NeverAdmittedAppIDs(ctx)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	live := make(chan struct{}, refreshMaxConcurrency)
	strangers := make(chan struct{}, strangerLaneLimit)
	for _, l := range listings {
		if only != nil && !only[l.AppID] {
			continue
		}
		if !b.claimCheck(l.AppID) {
			continue
		}
		l := l
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer b.releaseCheck(l.AppID)
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a listing refresh worker panicked",
						zap.String("app", l.AppID), zap.Any("panic", r))
				}
			}()
			if neverAdmitted[l.AppID] {
				strangers <- struct{}{}
				defer func() { <-strangers }()
			} else {
				live <- struct{}{}
				defer func() { <-live }()
			}
			b.runCheckWithRetry(ctx, l, l.URL)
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
		if l.State == ListingSuspended || l.Suspended {
			failing[l.AppID] = true
		}
	}
	return b.refreshPass(ctx, failing)
}

func (b *Broker) refreshChangedPrice(ctx context.Context, l Listing) {
	if !b.claimCheck(l.AppID) {
		return
	}
	defer b.releaseCheck(l.AppID)
	b.runCheckWithRetry(ctx, l, l.URL)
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
		ImageHash    string `json:"image_hash"`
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
		Owner       string           `json:"owner"`
		Region      string           `json:"region"`
		Code        string           `json:"code"`
		Snapshots   []publicSnapshot `json:"snapshots"`
	}
	out := []publicListing{}
	for _, l := range listings {
		if l.State != ListingListed && l.State != ListingSuspended {
			continue
		}
		entry := publicListing{AppID: l.AppID, URL: l.URL, State: string(l.State), Rate: l.Rate, SealedOnly: l.SealedOnly,
			RefreshNote: l.RefreshNote, Owner: l.Owner, Region: l.Region, Code: l.Code, Snapshots: []publicSnapshot{}}
		if l.State != ListingListed {
			out = append(out, entry)
			continue
		}
		for _, sn := range snaps[l.AppID] {
			if !validSize(sn.CPU, sn.MemGB, sn.DiskGB) {
				continue
			}
			entry.Snapshots = append(entry.Snapshots, publicSnapshot{Name: sn.Name, ImageHash: sn.ImageHash, CPU: sn.CPU, MemGB: sn.MemGB, DiskGB: sn.DiskGB,
				HourlyMicros: appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate)})
		}
		out = append(out, entry)
	}
	return writeJSON(http.StatusOK, map[string]any{"listings": out}), nil
}
