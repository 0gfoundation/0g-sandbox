package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

var adminOwnerTTL = time.Minute

type admitBody struct {
	Owner string `json:"owner"`
}

type stopBody struct {
	Reason string `json:"reason"`
}

func (b *Broker) chainOwnerNow(ctx context.Context) (common.Address, error) {
	owner, err := b.OwnerReader.AppOwner(ctx, b.AppID)
	if err != nil {
		return common.Address{}, err
	}
	b.adminMu.Lock()
	b.adminOwner = owner
	b.adminOwnerAt = b.Now()
	b.adminMu.Unlock()
	return owner, nil
}

var errNotAdmin = errors.New("acctbroker: the wallet is not an admin")

func (b *Broker) checkAdmin(ctx context.Context, addr common.Address) error {
	for _, a := range b.AdminAddresses {
		if a == addr {
			return nil
		}
	}
	b.adminMu.Lock()
	cached, at := b.adminOwner, b.adminOwnerAt
	b.adminMu.Unlock()
	now := b.Now()
	if !at.IsZero() && now.Sub(at) >= 0 && now.Sub(at) < adminOwnerTTL {
		if cached == addr {
			return nil
		}
		return errNotAdmin
	}
	owner, err := b.chainOwnerNow(ctx)
	if err != nil {
		return err
	}
	if owner == addr {
		return nil
	}
	return errNotAdmin
}

func (b *Broker) serveAdmin(w http.ResponseWriter, r *http.Request, handler func(w http.ResponseWriter, r *http.Request, admin string)) {
	body, err := readAllLimit(r, userBodyLimit)
	if err != nil {
		if err == errBodyTooLarge {
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
			return
		}
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	addr, _, err := b.AuthenticateUser(r, body)
	if errors.Is(err, appauth.ErrMixedAuth) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	if err := b.checkAdmin(r.Context(), addr); err != nil {
		if errors.Is(err, errNotAdmin) {
			writeUserError(w, http.StatusForbidden, "not_admin", nil)
			return
		}
		writeUserError(w, http.StatusServiceUnavailable, "registry_unavailable", nil)
		return
	}
	handler(w, r, strings.ToLower(addr.Hex()))
}

func (b *Broker) serveAdminProviders(w http.ResponseWriter, r *http.Request) {
	b.serveAdmin(w, r, func(w http.ResponseWriter, r *http.Request, admin string) {
		b.serveAdminProvidersInner(w, r, admin)
	})
}

func (b *Broker) serveAdminProvidersInner(w http.ResponseWriter, r *http.Request, admin string) {
	listings, err := b.Store.ListListings(r.Context())
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	var snaps map[string]map[string]SnapshotSize
	if len(listings) > 0 {
		snaps, err = b.Store.AllProviderSnapshots(r.Context())
		if err != nil {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
	}
	openCounts, err := b.Store.OpenOrderCounts(r.Context())
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	allDecisions, err := b.Store.AllProviderDecisions(r.Context(), 20)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	admins := []string{}
	seen := map[string]bool{}
	for _, a := range b.AdminAddresses {
		low := strings.ToLower(a.Hex())
		admins = append(admins, low)
		seen[low] = true
	}
	b.adminMu.Lock()
	cachedOwner := b.adminOwner
	cachedAt := b.adminOwnerAt
	b.adminMu.Unlock()
	now := b.Now()
	if (!cachedAt.IsZero() && now.Sub(cachedAt) < adminOwnerTTL) || b.OwnerReader == nil {
		low := strings.ToLower(cachedOwner.Hex())
		if low != "" && !seen[low] {
			admins = append(admins, low)
		}
	}
	sort.Slice(admins, func(i, j int) bool { return admins[i] < admins[j] })
	out := []map[string]any{}
	for _, l := range listings {
		out = append(out, b.adminEntry(r.Context(), l, snaps[l.AppID], openCounts[l.AppID], allDecisions[l.AppID]))
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := out[i]["state"].(string) == string(ListingPending), out[j]["state"].(string) == string(ListingPending)
		if ti != tj {
			return ti
		}
		ai, _ := out[i]["app_id"].(string)
		aj, _ := out[j]["app_id"].(string)
		return ai < aj
	})
	releases := []map[string]any{}
	if b.Approved != nil {
		for _, rl := range b.Approved.Releases {
			releases = append(releases, map[string]any{"name": rl.Name, "retired": rl.Retired})
		}
	}
	w.Write(writeJSON(http.StatusOK, map[string]any{
		"admins": admins, "auto_admit": b.AutoAdmit, "releases": releases, "providers": out,
	}))
}

func (b *Broker) adminEntry(ctx context.Context, l Listing, snaps map[string]SnapshotSize, openOrders int64, decisions []Decision) map[string]any {
	entry := map[string]any{
		"app_id":          l.AppID,
		"url":             l.URL,
		"state":           string(l.State),
		"note":            l.RefreshNote,
		"owner":           l.Owner,
		"payout":          l.Payout,
		"region":          l.Region,
		"rate":            l.Rate,
		"sealed_only":     l.SealedOnly,
		"code":            l.Code,
		"running_code":    b.runningCodeView(l),
		"other_apps":      l.RunningCode.OtherApps(),
		"snapshots":       adminSnapshots(l, snaps),
		"first_seen_at":   l.CreatedAt,
		"last_checkin_at": l.LastCheckinAt,
		"last_report_at":  l.LastReportAt,
		"checked_at":      l.CheckedAt,
		"open_orders":     openOrders,
		"admission": map[string]any{
			"state": string(l.Admission), "by": l.AdmissionBy, "at": l.AdmissionAt,
			"reason": l.AdmissionReason,
		},
		"decisions": decisionViews(decisions),
	}
	if !l.CodeApproved && l.Code != "" {
		entry["code_note"] = l.CodeNote
	} else if l.CodeNote != "" {
		entry["code_note"] = l.CodeNote
	}
	return entry
}

func adminSnapshots(l Listing, snaps map[string]SnapshotSize) []map[string]any {
	out := []map[string]any{}
	for _, sn := range snaps {
		if !validSize(sn.CPU, sn.MemGB, sn.DiskGB) {
			continue
		}
		out = append(out, map[string]any{
			"name": sn.Name, "image_hash": sn.ImageHash, "cpu": sn.CPU, "mem_gb": sn.MemGB, "disk_gb": sn.DiskGB,
			"hourly_micros": hourlyMicrosOf(sn, l),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

func hourlyMicrosOf(sn SnapshotSize, l Listing) any {
	if l.State != ListingListed {
		return 0
	}
	return costMicrosPerHour(sn, l)
}

func costMicrosPerHour(sn SnapshotSize, l Listing) int64 {
	total, _ := checkedMinutesCost(sn.CPU, sn.MemGB, sn.DiskGB, 60, &l.Rate)
	return total
}

func (b *Broker) runningCodeView(l Listing) []map[string]any {
	releaseOf := map[string]string{}
	if b.Approved != nil {
		for _, seen := range b.Approved.Judge(l.RunningCode).Newest {
			releaseOf[seen.Node] = seen.Release
		}
	}
	if b.CodeUnchecked {
		for _, n := range l.RunningCode.Nodes {
			releaseOf[n.Signer] = codeUnchecked
		}
	}
	out := []map[string]any{}
	for _, n := range l.RunningCode.Nodes {
		if len(n.Starts) == 0 {
			continue
		}
		newest := n.Starts[0]
		for _, s := range n.Starts[1:] {
			if s.At > newest.At {
				newest = s
			}
		}
		out = append(out, map[string]any{
			"node": n.Signer, "at": newest.At, "result": newest.Result, "proven": newest.Proven,
			"release": releaseOf[n.Signer], "compose_hash": newest.ComposeHash,
			"images": newest.Images, "files": newest.Files,
		})
	}
	return out
}

func decisionViews(ds []Decision) []map[string]any {
	out := []map[string]any{}
	for _, d := range ds {
		out = append(out, map[string]any{
			"at": d.At, "by": d.By, "action": d.Action, "reason": d.Reason, "owner": d.Owner,
		})
	}
	return out
}

func (b *Broker) serveAdmit(w http.ResponseWriter, r *http.Request) {
	b.serveAdmin(w, r, func(w http.ResponseWriter, r *http.Request, admin string) {
		b.serveAdmitInner(w, r, admin)
	})
}

func (b *Broker) serveAdmitInner(w http.ResponseWriter, r *http.Request, admin string) {
	body, err := readAllLimit(r, userBodyLimit)
	if err != nil {
		if err == errBodyTooLarge {
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
			return
		}
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	var sub admitBody
	if strictDecode(body, &sub) != nil || sub.Owner == "" || !common.IsHexAddress(sub.Owner) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	appID := r.PathValue("app_id")
	ctx := r.Context()
	l, err := b.Store.GetListing(ctx, appID)
	if err != nil {
		writeUserError(w, http.StatusNotFound, "not_found", nil)
		return
	}
	if !l.CodeApproved && !b.CodeUnchecked {
		writeUserError(w, http.StatusConflict, "code_not_approved", nil)
		return
	}
	var owner common.Address
	if b.OwnerReader != nil {
		owner, err = b.OwnerReader.AppOwner(ctx, appID)
		if err != nil {
			if errors.Is(err, ErrAppNotVerified) {
				writeUserError(w, http.StatusNotFound, "not_found", nil)
				return
			}
			writeUserError(w, http.StatusServiceUnavailable, "registry_unavailable", nil)
			return
		}
		if strings.ToLower(owner.Hex()) != strings.ToLower(sub.Owner) {
			writeUserError(w, http.StatusConflict, "owner_changed", nil)
			return
		}
	}
	applied := false
	if l.Admission != AdmissionAdmitted {
		applied, err = b.Store.AdmitListing(ctx, appID, admin, strings.ToLower(owner.Hex()), b.Now().Unix())
		if err != nil {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
	}
	if applied {
		b.clearWaiting(appID)
		fresh, err := b.Store.GetListing(ctx, appID)
		if err == nil {
			b.applyTrust(*fresh)
		}
	}
	fresh, err := b.Store.GetListing(ctx, appID)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	b.answerAdminEntry(w, ctx, *fresh)
}

func (b *Broker) applyTrust(l Listing) {
	if l.State == ListingListed {
		b.SetTrustedApp(l.AppID)
	} else {
		b.UnsetTrustedApp(l.AppID)
	}
}

func (b *Broker) answerAdminEntry(w http.ResponseWriter, ctx context.Context, l Listing) {
	allSnaps, err := b.Store.AllProviderSnapshots(ctx)
	if err != nil {
		allSnaps = map[string]map[string]SnapshotSize{}
	}
	open := int64(0)
	if counts, err := b.Store.OpenOrderCounts(ctx); err == nil {
		open = counts[l.AppID]
	}
	decisions, _ := b.Store.ProviderDecisions(ctx, l.AppID, 20)
	entry := b.adminEntry(ctx, l, allSnaps[l.AppID], open, decisions)
	w.Write(writeJSON(http.StatusOK, entry))
}

func (b *Broker) serveStop(w http.ResponseWriter, r *http.Request) {
	b.serveAdmin(w, r, func(w http.ResponseWriter, r *http.Request, admin string) {
		b.serveStopInner(w, r, admin)
	})
}

func (b *Broker) serveStopInner(w http.ResponseWriter, r *http.Request, admin string) {
	body, err := readAllLimit(r, userBodyLimit)
	if err != nil {
		if err == errBodyTooLarge {
			writeUserError(w, http.StatusRequestEntityTooLarge, "too_large", nil)
			return
		}
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	var sub stopBody
	if strictDecode(body, &sub) != nil {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if !validStopReason(sub.Reason) {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	appID := r.PathValue("app_id")
	ctx := r.Context()
	if _, err := b.Store.GetListing(ctx, appID); err != nil {
		writeUserError(w, http.StatusNotFound, "not_found", nil)
		return
	}
	applied := false
	if l, err := b.Store.GetListing(ctx, appID); err == nil && l.Admission != AdmissionStopped {
		applied, err = b.Store.StopListing(ctx, appID, admin, sub.Reason, b.Now().Unix())
		if err != nil {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
	}
	if applied {
		b.clearWaiting(appID)
		fresh, err := b.Store.GetListing(ctx, appID)
		if err == nil {
			b.applyTrust(*fresh)
		}
	}
	fresh, err := b.Store.GetListing(ctx, appID)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	b.answerAdminEntry(w, ctx, *fresh)
}

func validStopReason(reason string) bool {
	if len(reason) < 1 || len(reason) > 200 {
		return false
	}
	for _, c := range reason {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}
