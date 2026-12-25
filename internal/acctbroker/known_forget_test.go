package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEveryNotVerifiedWordIsErrAppNotVerified(t *testing.T) {
	rows := []struct {
		name string
		err  error
		want bool
	}{
		{"tapp says not found", status.Error(codes.NotFound, "no app"), true},
		{"a node runs no production image", tee.NotVerified(errors.New("tee: expired or non-production identity")), true},
		{"the nodes disagree about the signer", tee.NotVerified(errors.New("tee: current nodes disagree about the stable app signer")), true},
		{"tapp cannot be reached", status.Error(codes.Unavailable, "down"), false},
		{"the lookup times out", status.Error(codes.DeadlineExceeded, "late"), false},
		{"the answer names another app", errors.New("tee: identity response does not match app/chain/registry/instance"), false},
	}
	for _, row := range rows {
		r := NewTeeResolver(16602, "0x1")
		r.resolve = func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
			return nil, row.err
		}
		_, _, _, err := r.Resolve(context.Background(), "prov-a")
		if got := errors.Is(err, ErrAppNotVerified); got != row.want {
			t.Errorf("%s: err = %v, ErrAppNotVerified = %t, want %t", row.name, err, got, row.want)
		}
	}
}

func TestTeeResolverForgetsItsLastWordWhenTheAppIsANo(t *testing.T) {
	signer := common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")
	r := NewTeeResolver(16602, "0x1")
	good := &tee.AppIdentity{AppID: "prov-a", Signer: signer, ExpiresAt: time.Now().Add(time.Hour)}
	fail := error(nil)
	r.resolve = func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		if fail != nil {
			return nil, fail
		}
		return good, nil
	}
	if _, _, _, err := r.Resolve(context.Background(), "prov-a"); err != nil {
		t.Fatal(err)
	}
	fail = tee.NotVerified(errors.New("tee: current nodes disagree about the stable app signer"))
	if _, _, _, err := r.Resolve(context.Background(), "prov-a"); !errors.Is(err, ErrAppNotVerified) {
		t.Fatalf("resolve: %v", err)
	}
	if _, ok := r.last.Load("prov-a"); ok {
		t.Fatal("the not-verified answer left the app's identity in the resolver's memory")
	}
}

func TestWhoeverFindsANotVerifiedWordForgetsTheIdentity(t *testing.T) {
	notVerified := fmt.Errorf("%w: the word about the app", ErrAppNotVerified)
	rows := []struct {
		name    string
		arrange func(f *knownOutage)
		trigger func(f *knownOutage)
	}{
		{"a lookup that fails", func(f *knownOutage) {},
			func(f *knownOutage) {
				if _, err := f.br.resolveAnew("prov-1"); !errors.Is(err, ErrAppNotVerified) {
					f.t.Fatalf("resolveAnew: %v", err)
				}
			}},
		{"the code reader", func(f *knownOutage) {
			f.code.err = notVerified
		}, func(f *knownOutage) {
			f.br.checkAndWait(context.Background(), "prov-1")
		}},
		{"the registry: the app is gone", func(f *knownOutage) {
			f.registry.errs = map[string]error{"prov-1": notVerified}
		}, func(f *knownOutage) {
			f.br.checkAndWait(context.Background(), "prov-1")
		}},
		{"the registry names another owner", func(f *knownOutage) {
			f.registry.owners["prov-1"] = common.HexToAddress("0x9123456789abcdef9123456789abcdef91234567")
		}, func(f *knownOutage) {
			f.br.checkAndWait(context.Background(), "prov-1")
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := newKnownOutage(t)
			if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
				t.Fatalf("warm report: %d", code)
			}
			row.arrange(f)
			f.res.failWith("prov-1", notVerified)
			row.trigger(f)
			if signer := f.br.knownSigner("prov-1"); signer != "" {
				t.Fatalf("the app's identity %s is still remembered", signer)
			}
			if stops := f.prov.stops.Load(); stops != 0 {
				t.Fatalf("a stop of the app reached the provider %d times", stops)
			}
			f.userCall(t, http.MethodPost, "/api/sandbox/sbx-1/stop", nil)
			if stops := f.prov.stops.Load(); stops != 0 {
				t.Fatalf("a stop of the app reached the provider %d times", stops)
			}
			if code := f.postReport(f.br.Now().Unix()/60*60-120, false); code != http.StatusUnauthorized {
				t.Fatalf("next report: %d, want 401", code)
			}
		})
	}
}
