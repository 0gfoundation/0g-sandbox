package acctbroker

import (
	"context"
	"errors"
)

func (b *Broker) trustsApp(appID string) bool {
	l, err := b.Store.GetListing(context.Background(), appID)
	return err == nil && l.State == ListingListed
}

func (b *Broker) SetTrustedApp(string) {}

func (b *Broker) RebuildTrust(context.Context) error { return nil }

func isRefusal(err error) bool { return errors.Is(err, ErrAppNotVerified) }
