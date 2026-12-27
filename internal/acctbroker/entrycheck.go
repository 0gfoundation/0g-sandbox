package acctbroker

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"go.uber.org/zap"
)

var (
	checkTotalLimit   = 30 * time.Second
	checkSaveLimit    = 5 * time.Second
	checkEvery        = 10 * time.Minute
	codeGrace         = 10 * time.Minute
	suspendAfterFails = 3

	strangerSilence = 7 * 24 * time.Hour
	strangerAlive   = 25 * time.Minute

	// One that gives another address during every check must not keep the pass
	// over all providers from ending.
	addressesInARow = 3
)

// finding is what one check has read about a provider. What is nil or empty was
// not read, and what is stored about it stays.
type finding struct {
	note     string // empty when all of it was read and is in order
	definite bool   // the note is a fact about the provider, not a lookup that failed
	owner    string
	code     *codeReading
	info     *ProviderInfo
	snaps    []SnapshotSize
	answered bool // /api/info was read at the address that was checked
}

func (f finding) good() bool    { return f.note == "" }
func (f finding) passing() bool { return f.note != "" && !f.definite }

type codeReading struct {
	running  appcode.Running
	at       int64
	name     string
	why      string
	approved bool
}

func (b *Broker) judgeCode(running appcode.Running, at int64) *codeReading {
	v := b.Approved.Judge(running)
	return &codeReading{running: running, at: at, name: v.Name, why: v.Why, approved: v.Approved}
}

// readCode falls back on the last reading while that is younger than codeGrace.
// Its age stays what it was, so the grace ends.
func (b *Broker) readCode(ctx context.Context, l Listing) (*codeReading, error) {
	now := b.Now().Unix()
	if b.CodeUnchecked {
		return &codeReading{running: l.RunningCode, at: now, name: codeUnchecked, approved: true}, nil
	}
	running, err := b.CodeReader.RunningCode(ctx, l.AppID)
	switch {
	case err == nil:
		return b.judgeCode(running, now), nil
	case errors.Is(err, appcode.ErrTooMuch):
		return &codeReading{at: now, why: appcode.ErrTooMuch.Error()}, nil
	}
	if errors.Is(err, ErrAppNotVerified) {
		b.forgetAppIdentity(l.AppID)
	}
	if errors.Is(err, ErrAppNotVerified) || len(l.RunningCode.Nodes) == 0 || now-l.CodeReadAt >= int64(codeGrace/time.Second) {
		return nil, err
	}
	return b.judgeCode(l.RunningCode, l.CodeReadAt), nil
}

// inspect asks the scan, the registry and the provider, and stops at the first
// thing that is wrong. One that says it has moved is asked there before all else:
// customers stop and delete their sandboxes where it is now, whatever is wrong.
func (b *Broker) inspect(ctx context.Context, l Listing, url string) finding {
	var f finding
	stop := func(note string, definite bool) finding {
		f.note, f.definite = note, definite
		return f
	}
	id, err := b.resolveApp(ctx, l.AppID)
	if errors.Is(err, errLookupResting) {
		id, err = b.resolveAnew(l.AppID)
	}
	switch {
	case errors.Is(err, ErrAppNotVerified):
		return stop(noteUnverified, true)
	case err != nil:
		return stop(noteIdentityFailed, false)
	}
	ask := func() {
		f.info, err = b.InfoClient.FetchInfo(ctx, url, id.tlsPins)
		if err != nil {
			// Another machine may have another TLS key than the one that was looked up.
			if renewed, lookupErr := b.resolveAnew(l.AppID); lookupErr == nil && !slices.Equal(renewed.tlsPins, id.tlsPins) {
				id = renewed
				f.info, err = b.InfoClient.FetchInfo(ctx, url, id.tlsPins)
			}
		}
		f.answered = err == nil
	}
	moved := url != l.URL
	if moved {
		ask()
	}
	f.code, err = b.readCode(ctx, l)
	switch {
	case errors.Is(err, ErrAppNotVerified):
		return stop(noteUnverified, true)
	case err != nil:
		return stop(noteCodeUnreadable, false)
	case !f.code.approved:
		return stop(noteCodeNotApproved, true)
	}
	owner, err := b.ownerOf(ctx, l.AppID, b.ownerCacheTTL)
	switch {
	case errors.Is(err, ErrAppNotVerified):
		return stop(noteUnverified, true)
	case err != nil:
		return stop(noteOwnerUnreadable, false)
	}
	f.owner = strings.ToLower(owner.Hex())
	if !moved {
		ask()
	}
	switch {
	case !f.answered:
		return stop(noteUnreachable, false)
	case f.info.BrokerAppID != b.AppID:
		return stop(noteOtherBroker, true)
	case !rateInRange(&f.info.Rate):
		return stop(notePriceRange, true)
	}
	if f.snaps, err = b.InfoClient.FetchSnapshots(ctx, url, id.tlsPins); err != nil {
		return stop(noteUnreachable, false)
	}
	return f
}

// storedAs is the row as it stands, for a write that changes a part of it.
func storedAs(l Listing) CheckWrite {
	return CheckWrite{
		URL: l.URL, Owner: l.Owner, Payout: l.Payout, Region: l.Region,
		Rate: l.Rate, SealedOnly: l.SealedOnly, BrokerAppID: l.BrokerAppID,
		Code: l.Code, CodeNote: l.CodeNote, CodeApproved: l.CodeApproved,
		RunningCode: l.RunningCode, CodeReadAt: l.CodeReadAt,
		Note: l.RefreshNote, CheckedAt: l.CheckedAt,
		State: l.State, Suspended: l.Suspended, Admission: l.Admission,
	}
}

func (w *CheckWrite) takeCode(c *codeReading) {
	w.Code, w.CodeNote, w.CodeApproved = c.name, c.why, c.approved
	w.RunningCode, w.CodeReadAt = c.running, c.at
}

// afterCheck is the row as a check leaves it. A url is what the provider says
// it has moved to. fails counts the checks in a row that could not look, this
// one included.
func (b *Broker) afterCheck(l Listing, url string, f finding, fails int) CheckWrite {
	w := storedAs(l)
	w.Note, w.CheckedAt = f.note, b.Now().Unix()
	if f.code != nil {
		w.takeCode(f.code)
	}
	if f.owner != "" {
		w.Owner = f.owner
		if l.Admission == AdmissionAdmitted && !strings.EqualFold(l.AdmissionOwner, f.owner) {
			w.Admission = AdmissionPending
			b.forgetAppIdentity(l.AppID)
		}
	}
	if f.answered && url != "" {
		w.URL = url
	}
	switch {
	case f.good():
		w.Rate, w.SealedOnly, w.BrokerAppID = f.info.Rate, f.info.SealedOnly, f.info.BrokerAppID
		w.Payout, w.Region = f.info.Payout, f.info.Region
		w.Snaps, w.SnapsRead = f.snaps, true
		w.Suspended = false
	case f.definite || fails >= suspendAfterFails:
		w.Suspended = true
	}
	w.State = StateOf(w.Admission, w.Suspended)
	return w
}

// checkNow checks one provider, unless a check of it is under way. With a url
// the provider is asked there, and the url is kept when it answered.
func (b *Broker) checkNow(ctx context.Context, appID, url string) {
	b.check(ctx, appID, url, true)
}

// checkAndWait is checkNow for one who needs what the check finds, so it also
// waits for a check that is under way.
func (b *Broker) checkAndWait(ctx context.Context, appID string) {
	underWay := b.check(ctx, appID, "", true)
	if underWay == nil {
		return
	}
	limit := time.NewTimer(checkTotalLimit)
	defer limit.Stop()
	select {
	case <-underWay.done:
	case <-limit.C:
	}
}

// refreshPrice looks at a provider that has just refused a create at the stored
// price. When it cannot look, that does not count: a few creates in one minute
// would take the provider off the market.
func (b *Broker) refreshPrice(ctx context.Context, appID string) {
	b.check(ctx, appID, "", false)
}

// check does nothing and names the other one when a check is under way.
func (b *Broker) check(ctx context.Context, appID, url string, failureCounts bool) (underWay *runningCheck) {
	c, mine := b.claimCheck(appID, url)
	if !mine {
		return c
	}
	defer b.releaseCheck(appID)
	for n := range addressesInARow {
		l, err := b.Store.GetListing(ctx, appID)
		if err != nil {
			zap.L().Warn("could not read a provider that was to be checked", zap.String("app", appID), zap.Error(err))
			return nil
		}
		if n > 0 && url == l.URL {
			return nil
		}
		b.checkRow(ctx, *l, url, failureCounts)
		if url = b.urlLeftMeanwhile(c); url == "" {
			return nil
		}
	}
	return nil
}

func (b *Broker) checkRow(ctx context.Context, l Listing, url string, failureCounts bool) {
	where := l.URL
	if url != "" {
		where = url
	}
	limited, done := context.WithTimeout(ctx, checkTotalLimit)
	f := b.inspect(limited, l, where)
	done()
	if f.passing() && (!failureCounts || ctx.Err() != nil) {
		return
	}
	b.storeFinding(context.WithoutCancel(ctx), l, url, f)
}

type runningCheck struct {
	url  string        // the address that the provider has given in the meantime
	done chan struct{} // closed at the end
}

// claimCheck begins a check, or names the one that is under way. A url given
// then is left for that one: a provider that has just moved must not wait for
// its next check-in because the check of its old address still hangs.
func (b *Broker) claimCheck(appID, url string) (c *runningCheck, mine bool) {
	b.checksMu.Lock()
	defer b.checksMu.Unlock()
	if c = b.checks[appID]; c != nil {
		if url != "" {
			c.url = url
		}
		return c, false
	}
	if b.checks == nil {
		b.checks = map[string]*runningCheck{}
	}
	c = &runningCheck{done: make(chan struct{})}
	b.checks[appID] = c
	return c, true
}

func (b *Broker) urlLeftMeanwhile(c *runningCheck) string {
	b.checksMu.Lock()
	defer b.checksMu.Unlock()
	url := c.url
	c.url = ""
	return url
}

func (b *Broker) releaseCheck(appID string) {
	b.checksMu.Lock()
	defer b.checksMu.Unlock()
	close(b.checks[appID].done)
	delete(b.checks, appID)
}

func (b *Broker) storeFinding(ctx context.Context, l Listing, url string, f finding) {
	ctx, done := context.WithTimeout(ctx, checkSaveLimit)
	defer done()
	fails := 0
	if f.passing() {
		fails = b.lookupFailures(l.AppID) + 1
	}
	oldSnaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		oldSnaps = nil
	}
	for {
		w := b.afterCheck(l, url, f, fails)
		stored, err := b.Store.WriteCheck(ctx, l.AppID, l.Version, w)
		if err != nil {
			zap.L().Warn("could not store a check", zap.String("app", l.AppID), zap.Error(err))
			return
		}
		if stored {
			b.setLookupFailures(l.AppID, fails)
			b.tellAdmin(ctx, l, w, f)
			b.tellPriceRaise(l, w, oldSnaps[l.AppID])
			return
		}
		// An admin has decided in the meantime. What was read holds for the new row
		// too, but not the owner: the admission has asked for it after this check.
		fresh, err := b.Store.GetListing(ctx, l.AppID)
		if err != nil {
			zap.L().Warn("a provider went away during its check", zap.String("app", l.AppID), zap.Error(err))
			return
		}
		if fresh.AdmissionOwner != l.AdmissionOwner {
			f.owner = fresh.AdmissionOwner
		}
		l = *fresh
	}
}

func (b *Broker) lookupFailures(appID string) int {
	b.listingFailMu.Lock()
	defer b.listingFailMu.Unlock()
	return b.listingFails[appID]
}

func (b *Broker) setLookupFailures(appID string, fails int) {
	b.listingFailMu.Lock()
	defer b.listingFailMu.Unlock()
	if fails == 0 {
		delete(b.listingFails, appID)
		return
	}
	if b.listingFails == nil {
		b.listingFails = map[string]int{}
	}
	b.listingFails[appID] = fails
}

func (b *Broker) tellSuspended(before Listing, after CheckWrite) {
	if before.Admission == AdmissionAdmitted && after.Suspended && !before.Suspended {
		b.alertNow(alert.KindListingSuspended, "a provider was suspended",
			map[string]any{"app": before.AppID, "note": after.Note, "code_note": after.CodeNote, "event": after.moment()})
	}
}

// moment tells one change from the next of the same kind, so that the second of
// an hour is reported too.
func (w CheckWrite) moment() string { return strconv.FormatInt(w.CheckedAt, 10) }

// tellAdmin raises the alerts of one check. A provider that nobody has let in
// can only say that it waits.
func (b *Broker) tellAdmin(ctx context.Context, before Listing, after CheckWrite, f finding) {
	appID, wasIn := before.AppID, before.Admission == AdmissionAdmitted
	b.tellSuspended(before, after)
	if wasIn && f.code != nil && before.CodeReadAt > 0 {
		if others := strings.Join(newOtherApps(before.RunningCode, f.code.running), ", "); others != "" {
			b.alertNow(alert.KindProviderOtherApp, "a machine of a provider started another app",
				map[string]any{"app": appID, "other": others, "event": after.moment()})
		}
	}
	if after.Admission != AdmissionPending {
		b.waits(appID, false)
		return
	}
	if b.AutoAdmit && f.good() {
		if _, err := b.Store.AdmitWaiting(ctx, appID, after.Owner, b.Now().Unix()); err != nil {
			zap.L().Warn("could not admit a provider by itself", zap.String("app", appID), zap.Error(err))
		}
		return
	}
	if (wasIn || f.good()) && b.waits(appID, true) {
		details := map[string]any{"app": appID, "owner": after.Owner, "code": after.Code, "event": after.moment()}
		if wasIn || before.AdmissionOwner != "" {
			details["note"] = noteOwnerChanged
		}
		b.alertNow(alert.KindProviderWaits, "a provider is waiting for the admin to admit it", details)
	}
}

// waits notes whether a provider waits for the admin and tells whether that is new.
func (b *Broker) waits(appID string, waiting bool) bool {
	b.waitsMu.Lock()
	defer b.waitsMu.Unlock()
	if !waiting {
		delete(b.waitsAlerted, appID)
		return false
	}
	if b.waitsAlerted[appID] {
		return false
	}
	if b.waitsAlerted == nil {
		b.waitsAlerted = map[string]bool{}
	}
	b.waitsAlerted[appID] = true
	return true
}

func newOtherApps(before, now appcode.Running) []string {
	known := before.OtherApps()
	return slices.DeleteFunc(now.OtherApps(), func(app string) bool { return slices.Contains(known, app) })
}

// neverAdmitted: no admin has decided anything about this provider yet.
func (l Listing) neverAdmitted() bool {
	return l.Admission == AdmissionPending && l.AdmissionOwner == ""
}

func (l Listing) failing() bool {
	return l.Suspended || l.RefreshNote != ""
}

// RefreshListings checks every provider that an admin has decided about.
func (b *Broker) RefreshListings(ctx context.Context) error {
	return b.checkAll(ctx, refreshMaxConcurrency, func(l Listing) bool { return !l.neverAdmitted() })
}

// RefreshFailingListings checks those of them again whose last check failed.
func (b *Broker) RefreshFailingListings(ctx context.Context) error {
	return b.checkAll(ctx, refreshMaxConcurrency, func(l Listing) bool {
		return !l.neverAdmitted() && l.Admission != AdmissionStopped && l.failing()
	})
}

// RefreshStrangers checks the providers that wait for their first admission, a
// few at a time, so that one that hangs holds up nobody else. It leaves alone
// those that no longer check in, and drops them after a week.
func (b *Broker) RefreshStrangers(ctx context.Context) error {
	now := b.Now()
	if _, err := b.Store.DropSilentStrangers(ctx, now.Add(-strangerSilence).Unix()); err != nil {
		zap.L().Warn("could not drop silent strangers", zap.Error(err))
	}
	return b.checkAll(ctx, strangerLaneLimit, func(l Listing) bool {
		alive := l.LastCheckinAt > now.Add(-strangerAlive).Unix()
		return l.neverAdmitted() && alive && (l.failing() || l.CheckedAt <= now.Add(-checkEvery).Unix())
	})
}

func (b *Broker) checkAll(ctx context.Context, atOnce int, due func(Listing) bool) error {
	listings, err := b.Store.ListBriefListings(ctx)
	if err != nil {
		return err
	}
	b.forgetDropped(listings)
	slices.SortStableFunc(listings, func(x, y Listing) int { return int(x.CheckedAt - y.CheckedAt) })
	places := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for _, l := range listings {
		if !due(l) {
			continue
		}
		places <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-places }()
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a check of a provider panicked", zap.String("app", l.AppID), zap.Any("panic", r))
				}
			}()
			b.checkNow(ctx, l.AppID, "")
		}()
	}
	wg.Wait()
	return nil
}

// forgetDropped clears what is remembered about providers without a row.
func (b *Broker) forgetDropped(listings []Listing) {
	dropped := func(appID string) bool {
		return !slices.ContainsFunc(listings, func(l Listing) bool { return l.AppID == appID })
	}
	b.listingFailMu.Lock()
	maps.DeleteFunc(b.listingFails, func(appID string, _ int) bool { return dropped(appID) })
	b.listingFailMu.Unlock()
	b.waitsMu.Lock()
	maps.DeleteFunc(b.waitsAlerted, func(appID string, _ bool) bool { return dropped(appID) })
	b.waitsMu.Unlock()
}

func (b *Broker) tellPriceRaise(before Listing, after CheckWrite, oldSnaps map[string]SnapshotSize) {
	if before.State != ListingListed || after.State != ListingListed {
		return
	}
	raised := []map[string]any{}
	for _, sn := range after.Snaps {
		old, ok := oldSnaps[sn.Name]
		if !ok {
			continue
		}
		was := appauth.HourlyCost(old.CPU, old.MemGB, old.DiskGB, &before.Rate)
		now := appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &after.Rate)
		if now <= was || now*2 < was*3 {
			continue
		}
		raised = append(raised, map[string]any{"snapshot": sn.Name, "was_micros": was, "now_micros": now})
	}
	if len(raised) == 0 {
		return
	}
	b.alertWarn(alert.KindProviderPriceRaised, "a listed provider has raised its price",
		map[string]any{"app": before.AppID, "snapshots": raised, "event": after.moment()})
}
