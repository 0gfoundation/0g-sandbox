package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

const (
	keptDecisions  = 20
	longestReason  = 200
	adminBodyLimit = 4 << 10
)

var (
	adminOwnerTTL = time.Minute
	errNotAdmin   = errors.New("acctbroker: the wallet is not an admin")
)

func (b *Broker) checkAdmin(ctx context.Context, wallet common.Address) error {
	if slices.Contains(b.AdminAddresses, wallet) {
		return nil
	}
	owner, err := b.ownerOf(ctx, b.AppID, adminOwnerTTL)
	if err != nil {
		return err
	}
	if owner != wallet {
		return errNotAdmin
	}
	return nil
}

// adminRoute serves a request that an admin's wallet has signed. The wallet needs no account.
func (b *Broker) adminRoute(serve func(w http.ResponseWriter, r *http.Request, admin string, body []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wallet, m, err := b.verifyWallet(r)
		if err != nil {
			notSigned(err).write(w)
			return
		}
		switch err := b.checkAdmin(r.Context(), wallet); {
		case errors.Is(err, errNotAdmin):
			writeUserError(w, http.StatusForbidden, "not_admin", nil)
			return
		case err != nil:
			zap.L().Warn("could not read who owns this broker", zap.Error(err))
			writeUserError(w, http.StatusServiceUnavailable, "registry_unavailable", nil)
			return
		}
		body, err := readAllLimit(r, adminBodyLimit)
		if errors.Is(err, errBodyTooLarge) {
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
			return
		}
		if err != nil {
			writeUserError(w, http.StatusBadRequest, "bad_request", nil)
			return
		}
		if !walletBodyMatches(m, body) {
			writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
			return
		}
		serve(w, r, strings.ToLower(wallet.Hex()), body)
	}
}

func (b *Broker) serveAdminProviders(w http.ResponseWriter, r *http.Request, _ string, _ []byte) {
	ctx := r.Context()
	providers, err := b.adminEntries(ctx, func(visit func(Listing)) error { return b.Store.EachListing(ctx, visit) })
	if err != nil {
		zap.L().Error("could not read the providers for an admin", zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	admins := slices.Clone(b.AdminAddresses)
	if owner, err := b.ownerOf(ctx, b.AppID, adminOwnerTTL); err == nil {
		admins = append(admins, owner)
	}
	names := []string{}
	for _, a := range admins {
		names = append(names, strings.ToLower(a.Hex()))
	}
	slices.Sort(names)
	releases := []map[string]any{}
	if b.Approved != nil {
		for _, rel := range b.Approved.Releases {
			releases = append(releases, map[string]any{"name": rel.Name, "retired": rel.Retired})
		}
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{
		"admins": slices.Compact(names), "auto_admit": b.AutoAdmit, "releases": releases, "providers": providers,
	}))
}

// adminEntries is all the broker knows about the providers that each hands over,
// those that wait for the admin first.
func (b *Broker) adminEntries(ctx context.Context, each func(visit func(Listing)) error) ([]map[string]any, error) {
	snaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	open, err := b.Store.OpenOrderCounts(ctx)
	if err != nil {
		return nil, err
	}
	decisions, err := b.Store.AllProviderDecisions(ctx, keptDecisions)
	if err != nil {
		return nil, err
	}
	waiting, others := []map[string]any{}, []map[string]any{}
	err = each(func(l Listing) {
		decided := []map[string]any{}
		for _, d := range decisions[l.AppID] {
			decided = append(decided, map[string]any{"at": d.At, "by": d.By, "action": d.Action, "reason": d.Reason, "owner": d.Owner})
		}
		entry := map[string]any{
			"app_id": l.AppID, "url": l.URL, "state": string(l.State), "note": l.ShownNote(),
			"owner": l.Owner, "payout": l.Payout, "region": l.Region, "rate": l.Rate, "sealed_only": l.SealedOnly,
			"code": l.Code, "code_note": l.CodeNote, "running_code": b.runningCodeView(l.RunningCode), "other_apps": l.RunningCode.OtherApps(),
			"snapshots":     adminSnapshots(l, snaps[l.AppID]),
			"first_seen_at": l.CreatedAt, "last_checkin_at": l.LastCheckinAt, "last_report_at": l.LastReportAt, "checked_at": l.CheckedAt,
			"open_orders": open[l.AppID], "decisions": decided,
			"admission": map[string]any{"state": string(l.Admission), "by": l.AdmissionBy, "at": l.AdmissionAt, "reason": l.AdmissionReason},
		}
		if l.State == ListingPending {
			waiting = append(waiting, entry)
		} else {
			others = append(others, entry)
		}
	})
	return append(waiting, others...), err
}

// adminSnapshots: the admin sees the prices before anybody can order at them.
func adminSnapshots(l Listing, snaps map[string]SnapshotSize) []map[string]any {
	out := []map[string]any{}
	for _, sn := range snaps {
		if !validSize(sn.CPU, sn.MemGB, sn.DiskGB) {
			continue
		}
		out = append(out, map[string]any{
			"name": sn.Name, "image_hash": sn.ImageHash, "cpu": sn.CPU, "mem_gb": sn.MemGB, "disk_gb": sn.DiskGB,
			"hourly_micros":         appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate),
			"stopped_hourly_micros": appauth.StoppedHourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &l.Rate),
		})
	}
	slices.SortFunc(out, func(x, y map[string]any) int { return strings.Compare(x["name"].(string), y["name"].(string)) })
	return out
}

// runningCodeView is the newest start of each machine as the scan measured it,
// also when it belongs to no release.
func (b *Broker) runningCodeView(running appcode.Running) []map[string]any {
	newest := (&appcode.List{}).Judge(running).Newest
	if b.Approved != nil {
		newest = b.Approved.Judge(running).Newest
	}
	out := []map[string]any{}
	for _, s := range newest {
		release := s.Release
		if b.CodeUnchecked {
			release = codeUnchecked
		}
		out = append(out, map[string]any{
			"node": s.Node, "at": s.Start.At, "result": s.Start.Result, "proven": s.Start.Proven, "release": release,
			"compose_hash": s.Start.ComposeHash, "images": s.Start.Images, "files": s.Start.Files,
		})
	}
	return out
}

// answerAdminEntry answers with the provider as it is after the decision.
func (b *Broker) answerAdminEntry(ctx context.Context, w http.ResponseWriter, appID string) {
	entries, err := b.adminEntries(ctx, func(visit func(Listing)) error {
		l, err := b.Store.GetListing(ctx, appID)
		if err == nil {
			visit(*l)
		}
		return err
	})
	if err != nil {
		zap.L().Error("could not read a provider for an admin", zap.String("app", appID), zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	w.Write(writeJSON(http.StatusOK, entries[0]))
}

// providerOf reads the provider that an admin's request names, or answers.
func (b *Broker) providerOf(w http.ResponseWriter, r *http.Request) *Listing {
	l, err := b.Store.GetListing(r.Context(), r.PathValue("app_id"))
	switch {
	case isNotFound(err):
		writeUserError(w, http.StatusNotFound, "not_found", nil)
		return nil
	case err != nil:
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return nil
	}
	return l
}

// codeReadLongAgo: one that has fallen silent is not checked any more, and may run
// other code than days ago.
func (b *Broker) codeReadLongAgo(l *Listing) bool {
	return b.Now().Unix()-l.CodeReadAt >= int64(codeGrace/time.Second)
}

// serveAdmit lets a provider in, for the owner that the admin saw: the registry
// is asked at this moment, so nobody who took the app over since gets in.
func (b *Broker) serveAdmit(w http.ResponseWriter, r *http.Request, admin string, body []byte) {
	var sub struct {
		Owner string `json:"owner"`
	}
	if strictDecode(body, &sub) != nil || !common.IsHexAddress(sub.Owner) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	l := b.providerOf(w, r)
	if l == nil {
		return
	}
	seen := l
	ctx := context.WithoutCancel(r.Context())
	if b.codeReadLongAgo(l) {
		b.checkAndWait(ctx, l.AppID)
		if l = b.providerOf(w, r); l == nil {
			return
		}
	}
	switch {
	case b.codeReadLongAgo(l):
		writeUserError(w, http.StatusConflict, "code_not_approved", map[string]any{"note": noteCodeUnreadable})
		return
	case !l.CodeApproved:
		writeUserError(w, http.StatusConflict, "code_not_approved", map[string]any{"note": l.CodeNote})
		return
	}
	owner, err := b.ownerOf(r.Context(), l.AppID, 0)
	switch {
	case errors.Is(err, ErrAppNotVerified):
		writeUserError(w, http.StatusNotFound, "not_found", nil)
		return
	case err != nil:
		zap.L().Warn("could not read a provider's owner for an admission", zap.String("app", l.AppID), zap.Error(err))
		writeUserError(w, http.StatusServiceUnavailable, "registry_unavailable", nil)
		return
	case owner != common.HexToAddress(sub.Owner):
		// The list shall name the new owner when the admin looks again.
		go b.checkNow(ctx, l.AppID, "")
		writeUserError(w, http.StatusConflict, "owner_changed", map[string]any{"owner": strings.ToLower(owner.Hex())})
		return
	}
	stored, err := b.Store.AdmitListing(ctx, seen, admin, strings.ToLower(owner.Hex()), b.Now().Unix())
	if err != nil {
		zap.L().Error("could not store an admission", zap.String("app", l.AppID), zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	if !stored {
		if l = b.providerOf(w, r); l == nil {
			return
		}
		if l.Admission != AdmissionAdmitted || !strings.EqualFold(l.AdmissionOwner, owner.Hex()) {
			writeUserError(w, http.StatusConflict, "decided_meanwhile", nil)
			return
		}
	}
	b.waits(l.AppID, false)
	b.answerAdminEntry(ctx, w, l.AppID)
}

// serveStop ends new orders at a provider. What runs there goes on.
func (b *Broker) serveStop(w http.ResponseWriter, r *http.Request, admin string, body []byte) {
	var sub struct {
		Reason string `json:"reason"`
	}
	if strictDecode(body, &sub) != nil || !validStopReason(sub.Reason) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	l := b.providerOf(w, r)
	if l == nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if _, err := b.Store.StopListing(ctx, l.AppID, admin, sub.Reason, b.Now().Unix()); err != nil {
		zap.L().Error("could not store a stop", zap.String("app", l.AppID), zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	b.waits(l.AppID, false)
	b.answerAdminEntry(ctx, w, l.AppID)
}

func validStopReason(reason string) bool {
	return strings.TrimSpace(reason) != "" && utf8.RuneCountInString(reason) <= longestReason && !strings.ContainsFunc(reason, unicode.IsControl)
}

// serveUsageResend makes the charged minutes since a moment wait again, for an
// operator whose account service was restored from a backup.
// resendUsage begins when the pass that is under way has ended, and no other one
// begins before it is done.
func (b *Broker) resendUsage(ctx context.Context, since int64) (int64, error) {
	b.resending.Lock()
	defer b.resending.Unlock()
	return b.Store.ResendUsage(ctx, since)
}

func (b *Broker) serveUsageResend(w http.ResponseWriter, r *http.Request, admin string, body []byte) {
	var sub struct {
		Since  int64  `json:"since"`
		Reason string `json:"reason"`
	}
	if strictDecode(body, &sub) != nil || !validStopReason(sub.Reason) {
		writeUserError(w, http.StatusBadRequest, "bad_request", map[string]any{"field": "reason"})
		return
	}
	now := b.Now().Unix()
	if sub.Since <= 0 || sub.Since > now || b.MaxItemAge > 0 && sub.Since < now-b.MaxItemAge {
		writeUserError(w, http.StatusBadRequest, "bad_request", map[string]any{"field": "since"})
		return
	}
	minutes, err := b.resendUsage(r.Context(), sub.Since)
	zap.L().Info("usage sent again", zap.String("admin", admin), zap.String("reason", sub.Reason),
		zap.Int64("since", sub.Since), zap.Int64("minutes", minutes))
	if err != nil {
		zap.L().Error("the resend came to an early end", zap.String("admin", admin), zap.Error(err))
		writeUserError(w, http.StatusInternalServerError, "internal_error", map[string]any{"minutes": minutes})
		return
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{"minutes": minutes}))
}
