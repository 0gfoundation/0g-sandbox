package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

func (b *Broker) resolveApp(ctx context.Context, appID string) (*resolvedApp, error) {
	now := b.Now()
	book := b.identityBook()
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
		if cached.expiresAt.Sub(now) < resolveBackgroundSlack && !running && !book.coolingDown(appID, now) {
			b.startResolveLookupLocked(appID)
		}
		rc := cached
		b.resolverMu.Unlock()
		return &rc, nil
	}
	if book.coolingDown(appID, now) {
		b.resolverMu.Unlock()
		if err := book.lastFailedErr(appID); err != nil {
			return nil, fmt.Errorf("%w: %w", errLookupResting, err)
		}
		return nil, fmt.Errorf("%w: %s", errLookupResting, appID)
	}
	if !running {
		call = b.startResolveLookupLocked(appID)
	}
	b.resolverMu.Unlock()
	return b.waitResolveCall(appID, call, resolveWaitLimit)
}

// resolveAnew looks an app up again although the last answer still holds.
func (b *Broker) resolveAnew(appID string) (*resolvedApp, error) {
	b.resolverMu.Lock()
	call, running := b.resolverCalls[appID]
	if !running {
		call = b.startResolveLookupLocked(appID)
	}
	b.resolverMu.Unlock()
	return b.waitResolveCall(appID, call, resolveWaitLimit)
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
		withdrawn := call.void
		if withdrawn && err == nil {
			err = fmt.Errorf("%w: the app was withdrawn while it was looked up", ErrAppNotVerified)
		}
		var due bool
		if err == nil {
			b.resolverCache[appID] = entry
			due = b.takeIdentity(appID, entry, b.Now())
		} else {
			if notVerifiedWord(err) {
				delete(b.resolverCache, appID)
			}
			b.identityBook().markFailed(appID, err, b.Now())
		}
		delete(b.resolverCalls, appID)
		call.err = err
		call.resolved = entry
		b.resolverMu.Unlock()
		close(call.done)
		if err != nil {
			if notVerifiedWord(err) && !withdrawn {
				b.forgetAppIdentity(appID)
			}
		} else {
			b.endServe(appID, b.Now())
			if due {
				b.flushIdentityRow(appID)
			}
		}
	}()
	return call
}

func (b *Broker) waitResolveCall(appID string, call *resolveCall, limit time.Duration) (*resolvedApp, error) {
	timer := time.NewTimer(limit)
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

var (
	ownerLookupLimit = 10 * time.Second
	errNoRegistry    = errors.New("acctbroker: RPC_URL and TAPP_REGISTRY are not set, so nobody can say who owns an app")
)

// ownerOf is who owns the app in the registry, read at most maxAge ago.
func (b *Broker) ownerOf(ctx context.Context, appID string, maxAge time.Duration) (common.Address, error) {
	now := b.Now()
	b.ownerMu.Lock()
	known, ok := b.ownerCache[appID]
	b.ownerMu.Unlock()
	if age := now.Sub(known.at); ok && age >= 0 && age < maxAge {
		return known.owner, nil
	}
	if b.OwnerReader == nil {
		return common.Address{}, errNoRegistry
	}
	ctx, done := context.WithTimeout(ctx, ownerLookupLimit)
	defer done()
	owner, err := b.OwnerReader.AppOwner(ctx, appID)
	if err != nil {
		if notVerifiedWord(err) {
			b.forgetAppIdentity(appID)
		}
		return common.Address{}, err
	}
	b.ownerMu.Lock()
	defer b.ownerMu.Unlock()
	if newer := b.ownerCache[appID]; newer.at.After(now) {
		return newer.owner, nil
	}
	if b.ownerCache == nil {
		b.ownerCache = map[string]ownerEntry{}
	}
	b.ownerCache[appID] = ownerEntry{owner: owner, at: now}
	return owner, nil
}

const maxRateMicros = 1_000_000_000

func rateInRange(r *appauth.Rate) bool {
	return r.CPUKSecMicros >= 0 && r.CPUKSecMicros <= maxRateMicros &&
		r.MemGBKSecMicros >= 0 && r.MemGBKSecMicros <= maxRateMicros &&
		r.DiskGBKMinMicros >= 0 && r.DiskGBKMinMicros <= maxRateMicros
}

// knownSigner is the app signer the broker looked up last, "" before that.
func (b *Broker) knownSigner(appID string) string {
	b.resolverMu.Lock()
	defer b.resolverMu.Unlock()
	known, ok := b.resolverCache[appID]
	if !ok {
		return ""
	}
	return strings.ToLower(known.signer.Hex())
}

// ListPublicListings names every provider an admin has let in once, whatever
// its state is now: sandboxes made there before may still run.
func (b *Broker) ListPublicListings(ctx context.Context) ([]byte, error) {
	listings, err := b.Store.ListBriefListings(ctx)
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
		Stopped      int64  `json:"stopped_hourly_micros"`
	}
	type publicListing struct {
		AppID       string           `json:"app_id"`
		URL         string           `json:"url"`
		Signer      string           `json:"signer"`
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
		if l.Admission != AdmissionAdmitted && l.AdmissionOwner == "" {
			continue
		}
		entry := publicListing{AppID: l.AppID, URL: l.URL, Signer: b.knownSigner(l.AppID), State: string(l.State), Rate: l.Rate, SealedOnly: l.SealedOnly,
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
				HourlyMicros: appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate),
				Stopped:      appauth.StoppedHourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate)})
		}
		out = append(out, entry)
	}
	return writeJSON(http.StatusOK, map[string]any{"listings": out}), nil
}
