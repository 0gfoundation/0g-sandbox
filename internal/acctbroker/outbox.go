package acctbroker

import (
	"context"

	"go.uber.org/zap"
)

func (b *Broker) DrainOutbox(ctx context.Context, limit int) error {
	if limit <= 0 {
		limit = 100
	}
	blocked := map[string]bool{}
	var firstErr error
	for {
		pending, err := b.Store.PendingOutbox(ctx, limit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		sent := []int64{}
		var poisoned []int64
		progress := false
		for i := range pending {
			entry := pending[i]
			if len(entry.Items) == 0 {
				sent = append(sent, entry.Seq)
				continue
			}
			if blocked[entry.Items[0].AccountID] {
				continue
			}
			items := make([]UsageItemReport, 0, len(entry.Items))
			for j := range entry.Items {
				it := entry.Items[j]
				items = append(items, UsageItemReport{
					EventID:        it.EventID,
					WindowStart:    it.WindowStart,
					WindowEnd:      it.WindowEnd,
					AccountID:      it.AccountID,
					PrincipalID:    it.PrincipalID,
					KeyID:          it.KeyID,
					SKU:            it.SKU,
					Unit:           it.Unit,
					QuantityMicros: it.QuantityMicros,
					RateMicros:     it.RateMicros,
					AmountMicros:   it.AmountMicros,
					ProviderMicros: it.ProviderMicros,
					ProviderID:     it.ProviderID,
					Resource:       it.Resource,
				})
			}
			outcomes, _, err := b.Accounts.ReportUsage(ctx, items)
			if err != nil {
				zap.L().Warn("account report failed; window kept for retry",
					zap.String("provider", entry.ProviderAppID),
					zap.String("sandbox", entry.SandboxID),
					zap.Int64("window_start", entry.WindowStart),
					zap.Error(err))
				blocked[entry.Items[0].AccountID] = true
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			settled := true
			kept := false
			for _, oc := range outcomes {
				switch oc.Outcome {
				case "applied", "duplicate":
				case "held":
					zap.L().Warn("account held a usage item",
						zap.String("event_id", oc.EventID), zap.String("reason", oc.Reason))
				case "rejected", "event_id_collision":
					settled = false
					kept = true
					zap.L().Warn("account refused a usage item; kept and never re-sent unchanged",
						zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome), zap.String("reason", oc.Reason))
				default:
					settled = false
				}
			}
			if !settled {
				if kept {
					poisoned = append(poisoned, entry.Seq)
				}
				continue
			}
			sent = append(sent, entry.Seq)
			progress = true
		}
		if len(poisoned) > 0 {
			if err := b.Store.MarkOutboxPoisoned(ctx, poisoned); err != nil {
				return err
			}
		}
		if len(sent) > 0 {
			if err := b.Store.MarkOutboxSent(ctx, sent); err != nil {
				return err
			}
		}
		if !progress {
			break
		}
	}
	return firstErr
}

func (b *Broker) PollFeed(ctx context.Context) error {
	events, next, err := b.Accounts.Feed(ctx, b.feedCursor)
	if err != nil {
		return err
	}
	for _, ev := range events {
		switch ev.Type {
		case "suspension":
			if err := b.Store.SetAccountStopped(ctx, ev.AccountID, true, ev.Reason); err != nil {
				return err
			}
		case "account":
			stopped := ev.Reason != "resumed" && ev.Reason != "reactivated"
			if err := b.Store.SetAccountStopped(ctx, ev.AccountID, stopped, ev.Reason); err != nil {
				return err
			}
		case "verdict":
			verdict, err := b.Accounts.Verdict(ctx, ev.AccountID, ev.PrincipalID, ev.KeyID)
			if err == nil && !verdict.Serve {
				if err := b.Store.SetAccountStopped(ctx, ev.AccountID, true, verdict.Reason); err != nil {
					return err
				}
			}
		case "key":
			if ev.KeyID != "" {
				if _, err := b.Accounts.LookupKey(ctx, ev.KeyID); err != nil {
					zap.L().Warn("feed named a key the account no longer returns",
						zap.String("key", ev.KeyID), zap.Error(err))
				}
			}
		}
	}
	b.feedCursor = next
	return nil
}

func (b *Broker) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return b.Accounts.ReclaimCheck(ctx, accountID)
}
