package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestARefreshThatUsesUpItsTimeCountsAsAFailure(t *testing.T) {
	setLimit(t, &checkTotalLimit, 100*time.Millisecond)
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].hangListed.Store(true)
	for i := 0; i < 3; i++ {
		f.refresh()
	}
	if l := f.listing("prov-a"); l.State != ListingSuspended || l.RefreshNote != "provider unreachable" {
		t.Fatalf("after three refreshes without an answer: %s, %q", l.State, l.RefreshNote)
	}
}

func TestAShutdownDuringARefreshIsNoFailure(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].hangListed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.br.RefreshListings(ctx); err != nil {
		t.Fatal(err)
	}
	if note := f.listing("prov-a").RefreshNote; note != "" {
		t.Fatalf("a refresh cut off by the shutdown left the note %q", note)
	}
	if n := f.br.listingFails["prov-a"]; n != 0 {
		t.Fatalf("a refresh cut off by the shutdown counts %d failures", n)
	}
}

type errResolver struct{ err error }

func (r errResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, nil, time.Time{}, r.err
}

func TestAnAppTappNoLongerFindsIsSuspendedAtOnce(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.br.Resolver = errResolver{fmt.Errorf("lookup: %w", ErrAppNotVerified)}
	f.refresh()
	if l := f.listing("prov-a"); l.State != ListingSuspended || l.RefreshNote != "app no longer verified" {
		t.Fatalf("after one definite answer: %s, %q", l.State, l.RefreshNote)
	}
}

func TestOnlyNotFoundOfTappSaysTheAppIsNotVerified(t *testing.T) {
	for code, want := range map[codes.Code]bool{codes.NotFound: true, codes.Unavailable: false, codes.DeadlineExceeded: false, codes.Aborted: false, codes.DataLoss: false} {
		r := NewTeeResolver(16602, "0x1")
		r.resolve = func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
			return nil, fmt.Errorf("tee: ResolveAppIdentity: %w", status.Error(code, "x"))
		}
		_, _, _, err := r.Resolve(context.Background(), "prov-a")
		if err == nil || errors.Is(err, ErrAppNotVerified) != want {
			t.Errorf("%s: %v", code, err)
		}
	}
}

func TestAChangedPriceIsStoredAtOnceAndTheUserLooksAgain(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.rate = appauth.Rate{CPUKSecMicros: 150, MemGBKSecMicros: 120, DiskGBKMinMicros: 110}
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(1)
	named := createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" })
	code, body := f.call(t, http.MethodPost, "/api/sandbox", named, nil)
	if code != http.StatusConflict || !strings.Contains(string(body), `"error":"rate_mismatch"`) || !strings.Contains(string(body), `"tried":[{"provider_app_id":"prov-1"`) {
		t.Fatalf("create at a changed price: %d %s", code, body)
	}
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil || l.Rate != f.prov1.rate {
		t.Fatalf("the stored price is %+v, %v", l.Rate, err)
	}
	code, body = f.call(t, http.MethodPost, "/api/sandbox", named, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"cpu_ksec_micros":150`) {
		t.Fatalf("the next create: %d %s", code, body)
	}
}

func TestAFailedPriceLookupAfterAMismatchIsNoFailedRefresh(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.br.InfoClient = &fakeInfo{fail: true}
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(4)
	for i := 0; i < 4; i++ {
		if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil); code != http.StatusConflict {
			t.Fatalf("create %d: %d %s", i+1, code, body)
		}
	}
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil || l.State != ListingListed {
		t.Fatalf("four creates of one minute took the provider off the market: %s, %v", l.State, err)
	}
}
