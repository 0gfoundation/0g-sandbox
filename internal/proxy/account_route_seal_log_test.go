package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func observedAcctLogger() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.InfoLevel)
	return zap.New(core), logs
}

func TestAccountSealedCreateLogsItsIssuerFailureWithTheOrderID(t *testing.T) {
	f := newSealedAccountFixture(t)
	log, logs := observedAcctLogger()
	f.h.log = log
	f.h.SealIssuer = func(context.Context) (SealIssuer, error) { return SealIssuer{}, errors.New("chain read failed") }
	body := []byte(`{"snapshot":"sealed","sealed":true}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-log1"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the sealed create must be refused, got %d %s", w.Code, w.Body.String())
	}
	found := false
	for _, e := range logs.All() {
		if e.Message == "sealed issuer authentication failed" && e.ContextMap()["order_id"] == "o-log1" {
			found = true
		}
	}
	if !found {
		t.Fatal("the account route must log the issuer failure with the order id")
	}
}

func TestAccountSealedCreateLogsItsSealInjectionFailureWithTheOrderID(t *testing.T) {
	f := newSealedAccountFixture(t)
	log, logs := observedAcctLogger()
	f.h.log = log
	f.h.SealIssuer = func(context.Context) (SealIssuer, error) { return SealIssuer{}, nil }
	body := []byte(`{"snapshot":"sealed","sealed":true}`)
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-log2"))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("the create with an unusable issuer must fail, got %d %s", w.Code, w.Body.String())
	}
	found := false
	for _, e := range logs.All() {
		if e.Message == "InjectSeal failed" && e.ContextMap()["order_id"] == "o-log2" {
			found = true
		}
	}
	if !found {
		t.Fatal("the account route must log the seal injection failure with the order id")
	}
}
