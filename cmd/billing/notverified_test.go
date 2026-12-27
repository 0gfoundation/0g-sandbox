package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/0gfoundation/0g-sandbox/internal/tee/tapp_service"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type currentFakeTapp struct {
	tapp_service.UnimplementedTappServiceServer
	err  error
	resp *tapp_service.ResolveAppIdentityResponse
}

func (f *currentFakeTapp) ResolveAppIdentity(context.Context, *tapp_service.ResolveAppIdentityRequest) (*tapp_service.ResolveAppIdentityResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func serveCurrentFakeTapp(t *testing.T, fake *currentFakeTapp) func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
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
	return tee.ResolveAppIdentity
}

const currentRegistry = "0x3333333333333333333333333333333333333333"
const currentOwnerHex = "0x4444444444444444444444444444444444"

func currentResponse(mutate func(*tapp_service.ResolveAppIdentityResponse)) *tapp_service.ResolveAppIdentityResponse {
	now := time.Now()
	resp := &tapp_service.ResolveAppIdentityResponse{Success: true, ChainId: 16602, RegistryAddress: currentRegistry,
		AppId: "broker", RegisteredAt: 100,
		Nodes: []*tapp_service.ResolvedAppNodeIdentity{{
			NodeSigner: "0x3333333333333333333333333333333333333333", AppSigner: "0x1111111111111111111111111111111111111111",
			TlsSpkiSha256: "0x" + strings.Repeat("11", 32), CheckedAt: now.Unix(), ExpiresAt: now.Unix() + 120, ImageEnv: "prod",
		}}}
	if mutate != nil {
		mutate(resp)
	}
	return resp
}

func currentIdentityFor(t *testing.T, chain *instanceStub, authorized string, resolve func(context.Context, uint64, string, string) (*tee.AppIdentity, error)) (*attestorIdentity, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redisClientAt(mr)
	identity := newAppIdentity("broker", 16602, currentRegistry, "broker", authorized, rdb, chain, resolve)
	if err := identity.storeAuthorized(context.Background()); err != nil {
		t.Fatal(err)
	}
	return identity, mr
}

func TestCurrentMarksOnlyWordAboutTheApp(t *testing.T) {
	rows := []struct {
		name   string
		build  func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis)
		marked bool
	}{
		{"grpc NotFound of the lookup", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{err: status.Error(codes.NotFound, "no verified nodes")}))
		}, true},
		{"node on a non-production image", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
					r.Nodes[0].ImageEnv = "dev"
				})}))
		}, true},
		{"nodes disagree about the signer", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
					r.Nodes = append(r.Nodes, &tapp_service.ResolvedAppNodeIdentity{
						NodeSigner: "0x3333333333333333333333333333333333333333", AppSigner: "0x5555555555555555555555555555555555555555",
						TlsSpkiSha256: r.Nodes[0].TlsSpkiSha256, CheckedAt: r.Nodes[0].CheckedAt, ExpiresAt: r.Nodes[0].ExpiresAt, ImageEnv: "prod"})
				})}))
		}, true},
		{"registration instance other than the live one", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 200, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(nil)}))
		}, true},
		{"app the registry no longer has", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 0, owner: common.Address{}}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(nil)}))
		}, true},
		{"instance other than the pinned one", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)},
				"100:"+strings.ToLower("0x5555555555555555555555555555555555555555"),
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(nil)}))
		}, true},
		{"another grpc status of the lookup", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{err: status.Error(codes.Unavailable, "tapp away")}))
		}, false},
		{"no node with an app signer yet", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
					r.Nodes[0].AppSigner = ""
				})}))
		}, false},
		{"a lease that is over", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "",
				serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(func(r *tapp_service.ResolveAppIdentityResponse) {
					r.Nodes[0].ExpiresAt = time.Now().Unix() - 1
				})}))
		}, false},
		{"an answer through another scan than the pinned one", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
				return &tee.AppIdentity{AppID: "broker", Signer: common.HexToAddress("0x1111111111111111111111111111111111111111"),
					RegisteredAt: 100, ExpiresAt: time.Now().Add(time.Minute), ScanURL: "https://scan-x", ScanPin: "bb"}, nil
			}
			wrapped := scanCheckedResolve("aa", resolve, zap.NewNop(), alert.Nop{}, time.Minute)
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)}, "", wrapped)
		}, false},
		{"the registry cannot be read", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			return currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex), err: errors.New("rpc down")},
				"", serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(nil)}))
		}, false},
		{"redis cannot be read", func(t *testing.T) (*attestorIdentity, *miniredis.Miniredis) {
			identity, mr := currentIdentityFor(t, &instanceStub{epoch: 100, owner: common.HexToAddress(currentOwnerHex)},
				"", serveCurrentFakeTapp(t, &currentFakeTapp{resp: currentResponse(nil)}))
			mr.Close()
			return identity, mr
		}, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			identity, _ := row.build(t)
			_, err := identity.Current(context.Background(), 0)
			if err == nil {
				t.Fatal("invalid identity accepted")
			}
			if marked := errors.Is(err, tee.ErrNotVerified); marked != row.marked {
				t.Fatalf("errors.Is(err, ErrNotVerified) = %v, want %v: %v", marked, row.marked, err)
			}
		})
	}
}

func redisClientAt(mr *miniredis.Miniredis) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: mr.Addr()})
}
