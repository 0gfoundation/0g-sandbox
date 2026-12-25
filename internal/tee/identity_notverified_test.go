package tee

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/0gfoundation/0g-sandbox/internal/tee/tapp_service"
)

const notVerifiedRegistry = "0x1111111111111111111111111111111111111111"
const notVerifiedSigner = "0x2222222222222222222222222222222222222222"
const notVerifiedNode = "0x3333333333333333333333333333333333333333"

func notVerifiedResponse(mutate func(*tapp_service.ResolveAppIdentityResponse)) *tapp_service.ResolveAppIdentityResponse {
	now := time.Now()
	resp := &tapp_service.ResolveAppIdentityResponse{Success: true, ChainId: 16602, RegistryAddress: notVerifiedRegistry,
		AppId: "attestor", RegisteredAt: 100, ScanUrl: "https://scan.example", ScanPublicKey: "0x" + strings.Repeat("ab", 32),
		Nodes: []*tapp_service.ResolvedAppNodeIdentity{{
			NodeSigner: notVerifiedNode, AppSigner: notVerifiedSigner, TlsSpkiSha256: "0x" + strings.Repeat("11", 32),
			CheckedAt: now.Unix(), ExpiresAt: now.Unix() + 120, ImageEnv: "prod",
		}}}
	if mutate != nil {
		mutate(resp)
	}
	return resp
}

func TestAppIdentityFromResponseMarksOnlyWordAboutTheApp(t *testing.T) {
	now := time.Now()
	rows := []struct {
		name   string
		mutate func(*tapp_service.ResolveAppIdentityResponse)
		marked bool
	}{
		{"node on a non-production image", func(r *tapp_service.ResolveAppIdentityResponse) { r.Nodes[0].ImageEnv = "dev" }, true},
		{"nodes disagree about the signer", func(r *tapp_service.ResolveAppIdentityResponse) {
			r.Nodes = append(r.Nodes, &tapp_service.ResolvedAppNodeIdentity{NodeSigner: notVerifiedNode, AppSigner: notVerifiedNode,
				TlsSpkiSha256: r.Nodes[0].TlsSpkiSha256, CheckedAt: now.Unix(), ExpiresAt: now.Unix() + 120, ImageEnv: "prod"})
		}, true},
		{"answer for another chain", func(r *tapp_service.ResolveAppIdentityResponse) { r.ChainId = 16661 }, false},
		{"answer for another app", func(r *tapp_service.ResolveAppIdentityResponse) { r.AppId = "someone-else" }, false},
		{"answer for another registry", func(r *tapp_service.ResolveAppIdentityResponse) {
			r.RegistryAddress = "0x" + strings.Repeat("99", 20)
		}, false},
		{"answer without an instance", func(r *tapp_service.ResolveAppIdentityResponse) { r.RegisteredAt = 0 }, false},
		{"a lease that is over", func(r *tapp_service.ResolveAppIdentityResponse) { r.Nodes[0].ExpiresAt = now.Unix() - 1 }, false},
		{"no node with an app signer yet", func(r *tapp_service.ResolveAppIdentityResponse) { r.Nodes[0].AppSigner = "" }, false},
		{"invalid app TLS pin", func(r *tapp_service.ResolveAppIdentityResponse) { r.Nodes[0].TlsSpkiSha256 = "0102" }, false},
		{"invalid stable app signer", func(r *tapp_service.ResolveAppIdentityResponse) { r.Nodes[0].AppSigner = "not-an-address" }, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			_, err := appIdentityFromResponse(notVerifiedResponse(row.mutate), 16602, notVerifiedRegistry, "attestor", now)
			if err == nil {
				t.Fatal("invalid identity accepted")
			}
			if marked := errors.Is(err, ErrNotVerified); marked != row.marked {
				t.Fatalf("errors.Is(err, ErrNotVerified) = %v, want %v: %v", marked, row.marked, err)
			}
		})
	}
}

type notVerifiedTapp struct {
	tapp_service.UnimplementedTappServiceServer
	err   error
	resp  *tapp_service.ResolveAppIdentityResponse
	delay time.Duration
}

func (f *notVerifiedTapp) ResolveAppIdentity(ctx context.Context, _ *tapp_service.ResolveAppIdentityRequest) (*tapp_service.ResolveAppIdentityResponse, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func serveNotVerifiedTapp(t *testing.T, fake *notVerifiedTapp) {
	t.Helper()
	dir, err := os.MkdirTemp("", "tapp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "tapp.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	tapp_service.RegisterTappServiceServer(srv, fake)
	go srv.Serve(lis) //nolint:errcheck
	t.Cleanup(srv.Stop)
	t.Setenv("BACKEND_TAPP_SOCKET", sock)
}

func TestResolveAppIdentityMarksOnlyWordAboutTheApp(t *testing.T) {
	rows := []struct {
		name   string
		fake   *notVerifiedTapp
		ctx    context.Context
		marked bool
	}{
		{"grpc NotFound of the lookup", &notVerifiedTapp{err: status.Error(codes.NotFound, "no verified nodes")}, context.Background(), true},
		{"no connection to the lookup", &notVerifiedTapp{resp: notVerifiedResponse(nil)}, context.Background(), false},
		{"a timeout of the lookup", &notVerifiedTapp{delay: time.Second}, func() context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}(), false},
		{"another grpc status of the lookup", &notVerifiedTapp{err: status.Error(codes.PermissionDenied, "denied")}, context.Background(), false},
		{"an internal grpc status", &notVerifiedTapp{err: status.Error(codes.Internal, "boom")}, context.Background(), false},
		{"an answer for another chain", &notVerifiedTapp{resp: notVerifiedResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
			r.ChainId = 16661
		})}, context.Background(), false},
		{"no node with an app signer yet", &notVerifiedTapp{resp: notVerifiedResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
			r.Nodes[0].AppSigner = ""
		})}, context.Background(), false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if row.name == "no connection to the lookup" {
				sock := filepath.Join(t.TempDir(), "not-listening.sock")
				t.Setenv("BACKEND_TAPP_SOCKET", sock)
			} else {
				serveNotVerifiedTapp(t, row.fake)
			}
			_, err := ResolveAppIdentity(row.ctx, 16602, notVerifiedRegistry, "attestor")
			if err == nil {
				t.Fatal("invalid lookup accepted")
			}
			if marked := errors.Is(err, ErrNotVerified); marked != row.marked {
				t.Fatalf("errors.Is(err, ErrNotVerified) = %v, want %v: %v", marked, row.marked, err)
			}
		})
	}
}

func TestNotVerifiedWrapKeepsTextAndChain(t *testing.T) {
	inner := errors.New("tee: expired or non-production identity")
	wrapped := NotVerified(inner)
	if wrapped.Error() != inner.Error() {
		t.Fatalf("text changed: %q", wrapped.Error())
	}
	if !errors.Is(wrapped, ErrNotVerified) || !errors.Is(wrapped, inner) {
		t.Fatalf("mark lost: %v", wrapped)
	}
	if NotVerified(nil) != nil {
		t.Fatal("nil must pass through")
	}
}
