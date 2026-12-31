package acctbroker

import (
	"context"
	"fmt"

	"go.uber.org/zap"
)

// RejudgeStoredCode compares what the providers were last seen running with the
// list this broker was started with. It runs before the port opens, so an order
// never goes to code that the new list has dropped.
func (b *Broker) RejudgeStoredCode(ctx context.Context) error {
	listings, err := b.Store.ListBriefListings(ctx)
	if err != nil {
		return err
	}
	for _, brief := range listings {
		whole, err := b.Store.GetListing(ctx, brief.AppID)
		if err != nil {
			return fmt.Errorf("judge the code of %s again: %w", brief.AppID, err)
		}
		l := *whole
		code := &codeReading{running: l.RunningCode, at: l.CodeReadAt, why: l.CodeNote}
		switch {
		case b.CodeUnchecked:
			code.name, code.why, code.approved = codeUnchecked, "", true
		case len(l.RunningCode.Nodes) > 0:
			code = b.judgeCode(l.RunningCode, l.CodeReadAt)
		case !l.CodeApproved:
			continue
		}
		w := storedAs(l)
		w.takeCode(code)
		if !code.approved {
			w.Note, w.Suspended = noteCodeNotApproved, true
		}
		w.State = StateOf(w.Admission, w.Suspended)
		if w.Code == l.Code && w.CodeNote == l.CodeNote && w.CodeApproved == l.CodeApproved && w.State == l.State {
			continue
		}
		if l.CodeApproved && !code.approved {
			zap.L().Warn("the list does not approve the code of a provider any more",
				zap.String("app", l.AppID), zap.String("code", l.Code), zap.String("why", code.why))
		}
		stored, err := b.Store.WriteCheck(ctx, l.AppID, l.Version, w)
		if err != nil {
			return fmt.Errorf("judge the code of %s again: %w", l.AppID, err)
		}
		if !stored {
			return fmt.Errorf("judge the code of %s again: its row changed before the port opened", l.AppID)
		}
		b.tellSuspended(l, w)
	}
	return nil
}
