package acctbroker

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"go.uber.org/zap"
)

var (
	codeGrace         = 10 * time.Minute
	suspendAfterFails = 3
)

type checkResult struct {
	note       string
	definite   bool
	passing    bool
	pendingNow bool
	good       bool
	info       *ProviderInfo
	snaps      []SnapshotSize
	code       string
	codeNote   string
	approved   bool
	running    appcode.Running
	readCode   bool
	owner      string
	urlTaken   bool
}

func (b *Broker) judgeCode(ctx context.Context, l Listing) (running appcode.Running, name string, why string, approved bool, readable bool) {
	if b.CodeUnchecked {
		stored := l.RunningCode
		return stored, codeUnchecked, "", true, true
	}
	read, err := b.CodeReader.RunningCode(ctx, l.AppID)
	if err != nil {
		if l.CodeReadAt > 0 && b.Now().Unix()-l.CodeReadAt < int64(codeGrace/time.Second) && len(l.RunningCode.Nodes) > 0 {
			read = l.RunningCode
		} else {
			return appcode.Running{}, "", "", false, false
		}
	}
	if len(read.Nodes) == 0 {
		return read, "", "no machine", false, true
	}
	verdict := b.Approved.Judge(read)
	if !verdict.Approved {
		return read, "", verdict.Why, false, true
	}
	return read, verdict.Name, "", true, true
}

func (b *Broker) checkProvider(ctx context.Context, l Listing, url string) checkResult {
	res := checkResult{}
	resolved, err := b.resolveApp(ctx, l.AppID)
	if errors.Is(err, ErrAppNotVerified) {
		res.note, res.definite = noteUnverified, true
		return res
	}
	if err != nil {
		res.note, res.passing = noteIdentityFailed, true
		return res
	}
	running, code, codeNote, approved, readable := b.judgeCode(ctx, l)
	res.running, res.code, res.codeNote, res.approved, res.readCode = running, code, codeNote, approved, readable
	if !readable {
		res.note, res.passing = noteCodeUnreadable, true
		return res
	}
	if !approved {
		res.note, res.definite = noteCodeNotApproved, true
		return res
	}
	owner, err := b.currentOwner(ctx, l.AppID)
	if err != nil {
		if errors.Is(err, ErrAppNotVerified) {
			res.note, res.definite = noteUnverified, true
			return res
		}
		res.note, res.passing = noteOwnerUnreadable, true
		return res
	}
	res.owner = strings.ToLower(owner.Hex())
	if l.Admission == AdmissionAdmitted && l.AdmissionOwner != res.owner {
		res.note, res.pendingNow = noteOwnerChanged, true
		return res
	}
	info, err := b.InfoClient.FetchInfo(ctx, url, resolved.tlsPins)
	if err != nil {
		res.note, res.passing = noteUnreachable, true
		return res
	}
	res.info, res.urlTaken = info, true
	if info.BrokerAppID != b.AppID {
		res.note, res.definite = noteOtherBroker, true
		return res
	}
	if !rateInRange(&info.Rate) {
		res.note, res.definite = notePriceRange, true
		return res
	}
	snaps, err := b.InfoClient.FetchSnapshots(ctx, url, resolved.tlsPins)
	if err != nil {
		res.note, res.passing = noteUnreachable, true
		return res
	}
	res.snaps = snaps
	res.good = true
	return res
}

func (b *Broker) checkWrite(l Listing, url string, res checkResult) CheckWrite {
	w := CheckWrite{
		URL: l.URL, Owner: l.Owner, Payout: l.Payout, Region: l.Region,
		Rate: l.Rate, SealedOnly: l.SealedOnly, BrokerAppID: l.BrokerAppID,
		Code: l.Code, CodeNote: l.CodeNote, CodeApproved: l.CodeApproved,
		RunningCode: l.RunningCode, CodeReadAt: l.CodeReadAt,
		Note: l.RefreshNote, CheckedAt: b.Now().Unix(),
	}
	if res.good && res.info != nil {
		w.Rate = res.info.Rate
		w.SealedOnly = res.info.SealedOnly
		w.BrokerAppID = res.info.BrokerAppID
		w.Payout = res.info.Payout
		w.Region = res.info.Region
	}
	if res.urlTaken {
		w.URL = url
	}
	_ = url
	if res.owner != "" {
		w.Owner = res.owner
	}
	if res.readCode {
		if res.running.Nodes != nil {
			w.RunningCode = res.running
			w.CodeReadAt = b.Now().Unix()
		}
		switch {
		case res.approved:
			w.Code, w.CodeNote, w.CodeApproved = res.code, "", true
		default:
			w.Code, w.CodeNote, w.CodeApproved = res.code, res.codeNote, false
		}
	}
	admission := l.Admission
	if admission == "" {
		admission = AdmissionPending
	}
	suspended := l.Suspended
	if res.pendingNow {
		admission = AdmissionPending
		suspended = false
		w.Note = res.note
	}
	if res.definite {
		suspended = true
	} else if res.good {
		suspended = false
	} else if res.passing {
		suspended = l.Suspended
	}
	w.Suspended = suspended
	w.State = StateOf(admission, suspended)
	if admission == AdmissionStopped {
		w.Note = l.RefreshNote
	} else if !res.pendingNow {
		w.Note = res.note
	}
	w.Snaps = res.snaps
	if res.pendingNow {
		w.Admission = admission
	}
	return w
}

var checkSaveLimit = 5 * time.Second

func (b *Broker) runCheckWithRetry(parent context.Context, l Listing, url string) {
	ctx, cancel := context.WithTimeout(parent, checkTotalLimit)
	defer cancel()
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(parent), checkSaveLimit)
	defer saveCancel()
	override := url != l.URL
	for attempt := 0; attempt < 3; attempt++ {
		res := b.checkProvider(ctx, l, url)
		if res.passing && parent.Err() != nil {
			return
		}
		applied, err := b.Store.WriteCheck(saveCtx, l.AppID, l.Version, b.checkWrite(l, url, res))
		if err != nil {
			zap.L().Warn("could not store a check outcome", zap.String("app", l.AppID), zap.Error(err))
			return
		}
		if !applied {
			fresh, err := b.Store.GetListing(saveCtx, l.AppID)
			if err != nil {
				return
			}
			l = *fresh
			if !override {
				url = fresh.URL
			}
			continue
		}
		b.afterCheck(saveCtx, l, res)
		fresh, err := b.Store.GetListing(saveCtx, l.AppID)
		if err == nil && fresh.State == ListingListed {
			b.SetTrustedApp(l.AppID)
		} else if err == nil {
			b.UnsetTrustedApp(l.AppID)
		}
		return
	}
	zap.L().Warn("a check could not store its outcome; the row kept changing", zap.String("app", l.AppID))
}

func (b *Broker) afterCheck(ctx context.Context, l Listing, res checkResult) {
	if b.passingStreak(l.AppID, res.passing) >= suspendAfterFails && !l.Suspended && l.Admission != AdmissionStopped {
		suspend := l
		if fresh, err := b.Store.GetListing(ctx, l.AppID); err == nil {
			suspend = *fresh
		}
		w := b.checkWrite(suspend, suspend.URL, checkResult{note: res.note, passing: true, definite: true,
			running: res.running, readCode: true, approved: res.approved, code: res.code, codeNote: res.codeNote})
		if applied, err := b.Store.WriteCheck(ctx, l.AppID, suspend.Version, w); applied {
			b.alertSuspendedOnce(l.AppID, res.note)
		} else if err != nil {
			zap.L().Warn("could not store the third failure", zap.String("app", l.AppID), zap.Error(err))
		}
		return
	}
	if res.passing {
		return
	}
	b.forgetListingFailures(l.AppID)
	switch {
	case res.pendingNow:
		b.alertWaitsOnce(l.AppID, l.Owner, res.code, true)
	case res.definite:
		if l.Suspended {
			return
		}
		b.alertSuspendedOnce(l.AppID, res.note)
	}
	if res.good && l.Admission == AdmissionPending && l.Admission != AdmissionStopped {
		if b.AutoAdmit && res.approved {
			owner := res.owner
			if owner == "" {
				owner = l.Owner
			}
			if applied, err := b.Store.AdmitListing(ctx, l.AppID, "auto", owner, b.Now().Unix()); err != nil {
				zap.L().Warn("auto admit failed", zap.String("app", l.AppID), zap.Error(err))
			} else if applied {
				b.clearWaiting(l.AppID)
			}
		} else {
			b.alertWaitsOnce(l.AppID, l.Owner, res.code, false)
		}
	}
	b.noteNewOtherApps(l, res.running)
}

func (b *Broker) forgetListingFailures(appID string) {
	b.listingFailMu.Lock()
	defer b.listingFailMu.Unlock()
	delete(b.listingFails, appID)
}

func (b *Broker) passingStreak(appID string, passing bool) int {
	b.listingFailMu.Lock()
	defer b.listingFailMu.Unlock()
	if passing {
		if b.listingFails == nil {
			b.listingFails = map[string]int{}
		}
		b.listingFails[appID]++
		return b.listingFails[appID]
	}
	delete(b.listingFails, appID)
	return 0
}

func (b *Broker) alertSuspendedOnce(appID, note string) {
	b.alertNow(alert.KindListingSuspended, "a provider was suspended", map[string]any{"app": appID, "note": note})
}

func (b *Broker) alertWaitsOnce(appID, owner, code string, anotherOwner bool) {
	b.waitsMu.Lock()
	if b.waitsAlerted == nil {
		b.waitsAlerted = map[string]bool{}
	}
	if b.waitsAlerted[appID] {
		b.waitsMu.Unlock()
		return
	}
	b.waitsAlerted[appID] = true
	b.waitsMu.Unlock()
	details := map[string]any{"app": appID, "owner": owner, "code": code}
	if anotherOwner {
		details["note"] = noteOwnerChanged
	}
	b.alertNow(alert.KindProviderWaits, "a provider is waiting for the admin to admit it", details)
}

func (b *Broker) clearWaiting(appID string) {
	b.waitsMu.Lock()
	delete(b.waitsAlerted, appID)
	b.waitsMu.Unlock()
}

func (b *Broker) noteNewOtherApps(l Listing, running appcode.Running) {
	if running.Nodes == nil || l.CodeReadAt == 0 {
		return
	}
	known := map[string]bool{}
	for _, n := range l.RunningCode.Nodes {
		for _, o := range n.Others {
			known[o] = true
		}
	}
	for _, other := range running.OtherApps() {
		if known[other] {
			continue
		}
		b.alertNow(alert.KindProviderOtherApp, "a machine of a provider started another app",
			map[string]any{"app": l.AppID, "other": other})
	}
}
