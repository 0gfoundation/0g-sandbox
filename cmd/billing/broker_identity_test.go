package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
)

func TestBrokerAppAuthResolver(t *testing.T) {
	ctx := context.Background()
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444")}
	resolve := func(_ context.Context, id uint64, registry, app string) (*tee.AppIdentity, error) {
		if app != "the-broker" {
			t.Fatalf("wrong app scope %q", app)
		}
		return &tee.AppIdentity{AppID: app, Signer: signer, RegisteredAt: chain.epoch, TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Minute)}, nil
	}

	rdb := newTestRedis(t)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "the-broker", "", rdb, chain, resolve)
	clock := newMoveClock()
	identity.now = clock.Now
	resolver := newAppAuthResolver(identity)

	gotSigner, pins, _, err := resolver.Resolve(ctx, "the-broker")
	if err != nil || gotSigner != signer {
		t.Fatalf("resolve: %v %v", gotSigner, err)
	}
	if len(pins) != 1 || pins[0] != "aabb" {
		t.Errorf("tls pins: %v", pins)
	}
	if _, _, _, err := resolver.Resolve(ctx, "other-app"); err == nil {
		t.Error("resolver must answer only for the configured broker app id")
	}

	chain.epoch = 200
	clock.Move(2 * time.Second)
	if _, _, _, err := resolver.Resolve(ctx, "the-broker"); err == nil {
		t.Error("instance change must refuse")
	}

	chain.epoch = 100
	chain.err = errors.New("rpc down")
	clock.Move(2 * time.Second)
	if _, _, _, err := resolver.Resolve(ctx, "the-broker"); err == nil {
		t.Error("resolver error must refuse")
	}
}

func TestBrokerInstanceAuthorizedPin(t *testing.T) {
	ctx := context.Background()
	owner := common.HexToAddress("0x4444444444444444444444444444444444444444")
	live := fmt.Sprintf("100:%s", strings.ToLower(owner.Hex()))
	mismatch := fmt.Sprintf("999:%s", strings.ToLower(owner.Hex()))
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	chain := &instanceStub{epoch: 100, owner: owner}
	resolve := func(_ context.Context, _ uint64, _ string, app string) (*tee.AppIdentity, error) {
		return &tee.AppIdentity{AppID: app, Signer: signer, RegisteredAt: chain.epoch, ExpiresAt: time.Now().Add(time.Minute)}, nil
	}
	rdb := newTestRedis(t)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "the-broker", live, rdb, chain, resolve)
	if err := identity.storeAuthorized(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "the-broker"); err != nil {
		t.Fatalf("authorized instance refused: %v", err)
	}
	wrong := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "the-broker", mismatch, rdb, chain, resolve)
	if err := wrong.storeAuthorized(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := newAppAuthResolver(wrong).Resolve(ctx, "the-broker"); err == nil {
		t.Error("a different BROKER_INSTANCE must refuse the live instance")
	}
}

func TestAttestorKeyUnchangedForAttestorRole(t *testing.T) {
	identity := newAttestorIdentity(16602, "0x3333333333333333333333333333333333333333", "attestor", "", nil, &instanceStub{}, nil)
	want := "identity:attestor:16602:0x3333333333333333333333333333333333333333:attestor:instance"
	if identity.key != want {
		t.Fatalf("attestor pin key changed: %s", identity.key)
	}
}
