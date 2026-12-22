package e2e_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/alicebob/miniredis/v2"
)

const shopApp = "prov-2"

type shop struct {
	t        *testing.T
	side     *providerSide
	daytonaF *daytonaFake
	front    *httptest.Server
	addr     string
	rate     appauth.Rate
}

func (e *env) openShop(t *testing.T, rate appauth.Rate, prefix, brokerURL string) *shop {
	t.Helper()
	s := &shop{t: t, daytonaF: newDaytonaFake(), rate: rate}
	s.daytonaF.prefix = prefix
	d := httptest.NewServer(s.daytonaF)
	t.Cleanup(d.Close)
	if brokerURL == "" {
		brokerURL = e.brokerURL()
	}
	s.side = e.buildProvider(providerSpec{
		appID: shopApp, key: e.private.shopKey, rate: rate, fake: s.daytonaF,
		daytona: d.URL, redisAddr: miniredis.RunT(t).Addr(), brokerURL: brokerURL,
	})
	e.shops = append(e.shops, s.side)
	s.open("127.0.0.1:0")
	e.submitListingOf(t, shopApp, s.front.URL, rate, "2")
	return s
}

func (s *shop) open(addr string) {
	s.t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		s.t.Fatal(err)
	}
	s.front = &httptest.Server{Listener: l, Config: &http.Server{Handler: s.side.engine}}
	s.front.Start()
	s.addr = l.Addr().String()
	s.t.Cleanup(s.front.Close)
}

func (s *shop) close() {
	s.front.Close()
}

func (s *shop) setRate(rate appauth.Rate) {
	s.rate = rate
	s.side.handler.Account.Rate = acctRateOf(rate)
}

type keySwitch struct {
	*accountfake.Client
	suspended *sync.Map
}

func (k *keySwitch) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	key, err := k.Client.LookupKey(ctx, address)
	if _, ok := k.suspended.Load(strings.ToLower(address)); ok {
		key.Suspended = true
	}
	return key, err
}

func (e *env) suspendKey(address string, suspended bool) {
	if suspended {
		e.suspendedKeys.Store(strings.ToLower(address), true)
		e.brok.acc.SetStopKey(address, "key_suspended")
		return
	}
	e.suspendedKeys.Delete(strings.ToLower(address))
	e.brok.acc.SetStopKey(address, "")
}

func (e *env) pushKeyEvent(kind string) {
	e.brok.acc.PushEvent(accountfake.FeedEvent{AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr, Type: kind})
}
