package acctbroker

import (
	"context"

	"go.uber.org/zap"
)

func (b *Broker) RejudgeStoredCode(ctx context.Context) error {
	listings, err := b.Store.ListListings(ctx)
	if err != nil {
		return err
	}
	for _, l := range listings {
		if l.State == ListingRemoved {
			continue
		}
		if len(l.RunningCode.Nodes) == 0 {
			continue
		}
		w := CheckWrite{
			URL: l.URL, Owner: l.Owner, Payout: l.Payout, Region: l.Region,
			Rate: l.Rate, SealedOnly: l.SealedOnly, BrokerAppID: l.BrokerAppID,
			RunningCode: l.RunningCode, CodeReadAt: l.CodeReadAt, Note: l.RefreshNote,
			State: l.State, Suspended: l.Suspended, CheckedAt: l.CheckedAt, Snaps: []SnapshotSize{},
		}
		if b.CodeUnchecked {
			w.Code, w.CodeApproved, w.CodeNote = codeUnchecked, true, ""
			w.State = StateOf(l.Admission, l.Suspended)
			if l.Code != codeUnchecked {
				if _, err := b.Store.WriteCheck(ctx, l.AppID, l.Version, w); err != nil {
					zap.L().Warn("could not store unchecked code at startup", zap.String("app", l.AppID), zap.Error(err))
				}
			}
			continue
		}
		verdict := b.Approved.Judge(l.RunningCode)
		w.RunningCode = l.RunningCode
		w.CodeReadAt = l.CodeReadAt
		if verdict.Approved {
			w.Code, w.CodeApproved, w.CodeNote = verdict.Name, true, ""
			w.State = l.State
			if l.Code != verdict.Name || !l.CodeApproved {
				if _, err := b.Store.WriteCheck(ctx, l.AppID, l.Version, w); err != nil {
					zap.L().Warn("could not store the approved code at startup", zap.String("app", l.AppID), zap.Error(err))
				}
			}
			continue
		}
		w.Code, w.CodeApproved, w.CodeNote = "", false, verdict.Why
		w.Suspended = true
		w.State = StateOf(l.Admission, true)
		w.Note = noteCodeNotApproved
		if l.Admission == AdmissionStopped {
			w.State = ListingStopped
			w.Suspended = l.Suspended
			w.Note = l.RefreshNote
		}
		if _, err := b.Store.WriteCheck(ctx, l.AppID, l.Version, w); err != nil {
			zap.L().Warn("could not suspend a provider whose code is not approved at startup",
				zap.String("app", l.AppID), zap.Error(err))
		}
	}
	return nil
}
