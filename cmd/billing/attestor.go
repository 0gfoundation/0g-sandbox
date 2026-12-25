package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// attestorLookupTimeout bounds one shared tapp lookup. It equals the admin
// check's budget (Handler.isAdmin) and runs detached from every caller.
const attestorLookupTimeout = 125 * time.Second

type appInstanceReader interface {
	GetAppInstance(context.Context, string) (uint64, common.Address, error)
}

var errLookupCooldown = errors.New("attestor identity lookup is in its cooldown after a failure")

type rememberedIdentity struct {
	identity   *tee.AppIdentity
	verifiedAt time.Time
}

type discoveredIdentity struct {
	identity *tee.AppIdentity
	chapter  uint64
}

// attestorIdentity is the configured attestor app's identity as discovered
// through the local tapp. Every use rechecks the live registration instance.
//
// The authorized registration instance is the app's registeredAt and owner.
// A first successful bootstrap persists it. Reusing the app name after
// removal never silently authorizes its new owner, and neither does an
// ownership transfer. Re-authorizing another instance is an explicit operator
// configuration change: ATTESTOR_INSTANCE names it and replaces the stored one.
type attestorIdentity struct {
	chainID  uint64
	registry string
	appID    string
	rdb      *redis.Client
	chain    appInstanceReader
	resolve  func(context.Context, uint64, string, string) (*tee.AppIdentity, error)
	key      string
	// authorized is ATTESTOR_INSTANCE in its stored form; empty keeps the
	// stored instance.
	authorized string

	lookups    singleflight.Group
	mu         sync.Mutex
	cached     *tee.AppIdentity
	remembered *rememberedIdentity
	lastFailed time.Time

	knownSince    time.Time
	knownLineDone bool
	knownAlertAt  time.Time
	knownErr      string

	confirmedRegisteredAt uint64
	invalidations         uint64

	now             func() time.Time
	knownMaxAge     time.Duration
	knownWaitLimit  time.Duration
	knownRetryLimit time.Duration
	lineAfter       time.Duration
	alertAfter      time.Duration
	alertEvery      time.Duration
	log             *zap.Logger
	alerter         alert.Alerter
}

// newAttestorIdentity takes authorized, the normalized ATTESTOR_INSTANCE, or
// empty to keep the stored instance.
func newAttestorIdentity(chainID uint64, registry, appID, authorized string, rdb *redis.Client, chain appInstanceReader,
	resolve func(context.Context, uint64, string, string) (*tee.AppIdentity, error)) *attestorIdentity {
	return newAppIdentity("attestor", chainID, registry, appID, authorized, rdb, chain, resolve)
}

func newAppIdentity(role string, chainID uint64, registry, appID, authorized string, rdb *redis.Client, chain appInstanceReader,
	resolve func(context.Context, uint64, string, string) (*tee.AppIdentity, error)) *attestorIdentity {
	return &attestorIdentity{
		chainID: chainID, registry: registry, appID: appID, authorized: authorized, rdb: rdb, chain: chain, resolve: resolve,
		key: fmt.Sprintf("identity:%s:%d:%s:%s:instance", role, chainID, strings.ToLower(registry), appID),
		now: time.Now, knownWaitLimit: 2 * time.Second, knownRetryLimit: 5 * time.Second,
		lineAfter: time.Minute, alertAfter: time.Hour, alertEvery: time.Hour,
	}
}

type scanMismatchLog struct {
	mu       sync.Mutex
	last     time.Time
	interval time.Duration
	log      *zap.Logger
}

func (l *scanMismatchLog) fire(appID, scanURL, pin string) {
	l.mu.Lock()
	now := time.Now()
	if !l.last.IsZero() && now.Sub(l.last) < l.interval {
		l.mu.Unlock()
		return
	}
	l.last = now
	l.mu.Unlock()
	l.log.Error("an app identity was read through a scan the operator did not pin",
		zap.String("app_id", appID), zap.String("scan", scanURL),
		zap.String("scan_public_key", pin))
}

func scanCheckedResolve(pin string, resolve func(context.Context, uint64, string, string) (*tee.AppIdentity, error),
	log *zap.Logger, alerter alert.Alerter, logInterval time.Duration) func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
	if pin == "" {
		return resolve
	}
	mismatch := &scanMismatchLog{interval: logInterval, log: log}
	var once sync.Once
	return func(ctx context.Context, chainID uint64, registry, appID string) (*tee.AppIdentity, error) {
		identity, err := resolve(ctx, chainID, registry, appID)
		if err != nil {
			return nil, err
		}
		if identity.ScanPin != pin {
			mismatch.fire(appID, identity.ScanURL, pin)
			once.Do(func() {
				alerter.Notify(ctx, alert.KindBrokerScan, alert.SeverityCritical,
					"an app identity of "+appID+" was read through a scan the operator did not pin",
					map[string]any{"app_id": appID, "scan": identity.ScanURL, "scan_public_key": pin})
			})
			return nil, fmt.Errorf("identity of %q was read through another scan (%q); SCAN_PUBLIC_KEY pins %q", appID, identity.ScanURL, pin)
		}
		return identity, nil
	}
}

type appAuthResolver struct{ a *attestorIdentity }

func newAppAuthResolver(a *attestorIdentity) appauth.Resolver { return appAuthResolver{a} }

type knownAppAuthResolver struct{ a *attestorIdentity }

func (s *attestorIdentity) KnownAppAuthResolver() appauth.Resolver { return knownAppAuthResolver{s} }

func (r knownAppAuthResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if appID != r.a.appID {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("appauth: resolver is scoped to %q", r.a.appID)
	}
	identity, err := r.a.Known(ctx)
	if err != nil {
		return common.Address{}, nil, time.Time{}, err
	}
	expires := r.a.clock()
	if identity.ExpiresAt.After(expires) {
		expires = identity.ExpiresAt
	}
	return identity.Signer, append([]string(nil), identity.TLSPins...), expires.Add(time.Minute), nil
}

func (r appAuthResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if appID != r.a.appID {
		return common.Address{}, nil, time.Time{}, fmt.Errorf("appauth: resolver is scoped to %q", r.a.appID)
	}
	identity, err := r.a.Current(ctx, 0)
	if err != nil {
		return common.Address{}, nil, time.Time{}, err
	}
	return identity.Signer, append([]string(nil), identity.TLSPins...), identity.ExpiresAt, nil
}

// storeAuthorized replaces the stored instance with ATTESTOR_INSTANCE, so the
// authorization also holds once the setting is removed. It runs at startup and
// does nothing without the setting.
func (s *attestorIdentity) storeAuthorized(ctx context.Context) error {
	if s.authorized == "" {
		return nil
	}
	return s.rdb.Set(ctx, s.key, s.authorized, 0).Err()
}

// pinned returns the authorized instance: ATTESTOR_INSTANCE when set, else the
// stored one, which the first verified instance becomes.
func (s *attestorIdentity) pinned(ctx context.Context, instance string) (string, error) {
	if s.authorized != "" {
		return s.authorized, nil
	}
	// Redis persists the authorization alongside the provider's other state.
	if err := s.rdb.SetNX(ctx, s.key, instance, 0).Err(); err != nil {
		return "", err
	}
	return s.rdb.Get(ctx, s.key).Result()
}

// Current returns the attestor identity once the live registration instance
// matches it and the authorized instance (pinned). A cached discovery is reused
// while more than minLease of its lease remains.
func (s *attestorIdentity) Current(ctx context.Context, minLease time.Duration) (*tee.AppIdentity, error) {
	return s.verifiedCurrent(ctx, minLease, false)
}

func (s *attestorIdentity) verifiedCurrent(ctx context.Context, minLease time.Duration, cooldownGated bool) (*tee.AppIdentity, error) {
	identity, chapter, err := s.discover(ctx, minLease, cooldownGated)
	if err != nil {
		return nil, err
	}
	if _, err := s.verifyInstance(ctx, identity); err != nil {
		return nil, err
	}
	s.mu.Lock()
	withdrawn := s.invalidations != chapter
	s.mu.Unlock()
	if withdrawn {
		return nil, tee.NotVerified(fmt.Errorf("attestor identity withdrawn during authorization"))
	}
	s.noteConfirmedRegisteredAt(identity.RegisteredAt)
	s.noteKnownEnd()
	return identity, nil
}

func (s *attestorIdentity) verifyInstance(ctx context.Context, identity *tee.AppIdentity) (string, error) {
	current, owner, err := s.chain.GetAppInstance(ctx, s.appID)
	if err != nil {
		return "", err
	}
	if current == 0 || owner == (common.Address{}) || current != identity.RegisteredAt {
		s.withdrawRemembered()
		return "", tee.NotVerified(fmt.Errorf("attestor registration instance changed"))
	}
	instance := strconv.FormatUint(current, 10) + ":" + strings.ToLower(owner.Hex())
	pinned, err := s.pinned(ctx, instance)
	if err != nil {
		return "", err
	}
	if pinned != instance {
		// Both values are public registry data; the log names what to authorize
		// and whether ATTESTOR_INSTANCE reached this process, since a deployment
		// whose compose does not forward it would otherwise fail silently.
		source := "stored; ATTESTOR_INSTANCE is not set in the provider's environment"
		if s.authorized != "" {
			source = "by ATTESTOR_INSTANCE"
		}
		s.withdrawRemembered()
		return "", tee.NotVerified(fmt.Errorf("attestor instance requires explicit re-authorization: live %s, authorized %s (%s)", instance, pinned, source))
	}
	if !time.Now().Before(identity.ExpiresAt) {
		return "", fmt.Errorf("attestor identity expired during authorization")
	}
	return instance, nil
}

func (s *attestorIdentity) Known(ctx context.Context) (*tee.AppIdentity, error) {
	if s.knownMaxAge <= 0 {
		return s.Current(ctx, 0)
	}
	start := time.Now()
	rem := s.rememberedSnapshot()
	if rem == nil || s.clock().Sub(rem.verifiedAt) > s.knownMaxAge {
		return s.verifiedCurrent(ctx, 0, true)
	}
	deadline := start.Add(s.knownWaitLimit)
	regCtx, cancelReg := context.WithDeadline(ctx, deadline)
	defer cancelReg()
	regDone := make(chan error, 1)
	go func() {
		regDone <- s.checkRemembered(regCtx, rem)
	}()
	lookupCtx, cancelLookup := context.WithDeadline(ctx, deadline)
	defer cancelLookup()
	identity, err := s.verifiedCurrent(lookupCtx, 0, true)
	if err == nil {
		return identity, nil
	}
	if errors.Is(err, tee.ErrNotVerified) {
		return nil, err
	}
	regErr := <-regDone
	serve := s.rememberedSnapshot()
	if serve == nil || s.clock().Sub(serve.verifiedAt) > s.knownMaxAge {
		if regErr != nil {
			return nil, regErr
		}
		return nil, err
	}
	if serve.identity == rem.identity {
		if regErr != nil {
			s.withdrawRemembered()
			return nil, regErr
		}
	} else {
		recheckCtx, cancelRe := context.WithDeadline(ctx, deadline)
		defer cancelRe()
		if rerr := s.checkRemembered(recheckCtx, serve); rerr != nil {
			s.withdrawRemembered()
			return nil, rerr
		}
	}
	s.noteKnownServe(ctx, serve, err)
	return serve.identity, nil
}

func (s *attestorIdentity) noteKnownServe(ctx context.Context, rem *rememberedIdentity, cause error) {
	now := s.clock()
	s.mu.Lock()
	if cause != nil {
		s.knownErr = cause.Error()
	}
	if s.knownSince.IsZero() {
		s.knownSince = now
	}
	age := now.Sub(s.knownSince)
	log, alerter := s.log, s.alerter
	lineAfter, alertAfter, alertEvery, maxAge := s.lineAfter, s.alertAfter, s.alertEvery, s.knownMaxAge
	appID := s.appID
	emitLine := false
	if log != nil && !s.knownLineDone && age >= lineAfter {
		s.knownLineDone = true
		emitLine = true
	}
	emitAlert := false
	if alerter != nil && age >= alertAfter && !now.Before(s.knownAlertAt) {
		s.knownAlertAt = now.Add(alertEvery)
		emitAlert = true
	}
	lastErr := s.knownErr
	s.mu.Unlock()
	if emitLine {
		log.Warn("the provider begins to go by the last verified identity",
			zap.String("app", appID), zap.String("error", lastErr))
	}
	if emitAlert {
		alerter.Notify(ctx, alert.KindIdentityUnverified, alert.SeverityWarning,
			"the broker's identity has gone unverified for longer than an hour",
			map[string]any{"app": appID, "last_error": lastErr,
				"day_over_at": rem.verifiedAt.Add(maxAge).Unix()})
	}
}

func (s *attestorIdentity) checkRemembered(ctx context.Context, rem *rememberedIdentity) error {
	s.mu.Lock()
	confirmed := s.confirmedRegisteredAt
	s.mu.Unlock()
	current, owner, err := s.chain.GetAppInstance(ctx, s.appID)
	if err == nil && current != 0 && owner != (common.Address{}) {
		if current != rem.identity.RegisteredAt {
			return tee.NotVerified(fmt.Errorf("attestor registration instance changed: live %d, remembered %d", current, rem.identity.RegisteredAt))
		}
		instance := strconv.FormatUint(current, 10) + ":" + strings.ToLower(owner.Hex())
		pinned := s.authorized
		if pinned == "" {
			stored, serr := s.rdb.Get(ctx, s.key).Result()
			if serr == nil {
				pinned = stored
			} else if errors.Is(serr, redis.Nil) {
				return tee.NotVerified(fmt.Errorf("attestor instance requires explicit re-authorization: live %s, nothing is pinned", instance))
			}
			err = serr
		}
		if err == nil {
			if pinned != instance {
				return tee.NotVerified(fmt.Errorf("attestor instance requires explicit re-authorization: live %s, authorized %s", instance, pinned))
			}
			return nil
		}
	}
	if rem.identity.RegisteredAt == confirmed && confirmed != 0 {
		return nil
	}
	return tee.NotVerified(fmt.Errorf("attestor registration instance %d was never confirmed by this process", rem.identity.RegisteredAt))
}

func (s *attestorIdentity) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

func (s *attestorIdentity) noteConfirmedRegisteredAt(registeredAt uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmedRegisteredAt = registeredAt
}

func (s *attestorIdentity) withdrawRemembered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cached = nil
	s.remembered = nil
	s.invalidations++
}

func (s *attestorIdentity) noteKnownEnd() {
	now := s.clock()
	s.mu.Lock()
	if s.knownSince.IsZero() {
		s.mu.Unlock()
		return
	}
	since, lineDone, log, appID := s.knownSince, s.knownLineDone, s.log, s.appID
	s.knownSince = time.Time{}
	s.knownLineDone = false
	s.knownAlertAt = time.Time{}
	s.knownErr = ""
	s.mu.Unlock()
	if lineDone && log != nil {
		log.Warn("the episode of the last verified identity ends",
			zap.String("app", appID), zap.Duration("lasted", now.Sub(since)))
	}
}

func (s *attestorIdentity) rememberedSnapshot() *rememberedIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remembered == nil {
		return nil
	}
	rem := *s.remembered
	return &rem
}

// discovered shares one tapp lookup among concurrent callers instead of
// serializing them behind a lock. The lookup runs on its own context, bounded
// by attestorLookupTimeout, so no caller's deadline or cancellation reaches
// another; each caller waits only as long as its own context allows.
func (s *attestorIdentity) discover(ctx context.Context, minLease time.Duration, cooldownGated bool) (*tee.AppIdentity, uint64, error) {
	if cached := s.cachedFor(minLease); cached != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return cached, s.invalidations, nil
	}
	if cooldownGated && s.inCooldown() {
		return nil, 0, errLookupCooldown
	}
	lookup := s.lookups.DoChan("resolve", func() (any, error) {
		// A lookup that finished since the check above already serves this caller.
		if cached := s.cachedFor(minLease); cached != nil {
			s.mu.Lock()
			chapter := s.invalidations
			s.mu.Unlock()
			return discoveredIdentity{identity: cached, chapter: chapter}, nil
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attestorLookupTimeout)
		defer cancel()
		identity, err := s.resolve(lookupCtx, s.chainID, s.registry, s.appID)
		if err != nil {
			s.noteFailure(err)
			return nil, err
		}
		if identity == nil || !time.Now().Before(identity.ExpiresAt) {
			err := fmt.Errorf("attestor identity expired during discovery")
			s.noteFailure(err)
			return nil, err
		}
		s.mu.Lock()
		s.cached = identity
		s.remembered = &rememberedIdentity{identity: identity, verifiedAt: s.clock()}
		s.lastFailed = time.Time{}
		chapter := s.invalidations
		s.mu.Unlock()
		return discoveredIdentity{identity: identity, chapter: chapter}, nil
	})
	select {
	case result := <-lookup:
		if result.Err != nil {
			return nil, 0, result.Err
		}
		found := result.Val.(discoveredIdentity)
		return found.identity, found.chapter, nil
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}

func (s *attestorIdentity) inCooldown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.lastFailed.IsZero() && s.clock().Sub(s.lastFailed) < s.knownRetryLimit
}

func (s *attestorIdentity) noteFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFailed = s.clock()
	if errors.Is(err, tee.ErrNotVerified) {
		s.cached = nil
		s.remembered = nil
		s.invalidations++
	}
}

func (s *attestorIdentity) cachedFor(minLease time.Duration) *tee.AppIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil && time.Until(s.cached.ExpiresAt) > minLease {
		return s.cached
	}
	return nil
}

// IsAppSigner authorizes the attestor's stable app signer as an application
// admin (Handler.AppAdmin).
func (s *attestorIdentity) IsAppSigner(ctx context.Context, wallet string) (bool, error) {
	if !common.IsHexAddress(wallet) {
		return false, nil
	}
	identity, err := s.Current(ctx, 0)
	if err != nil {
		return false, err
	}
	return common.HexToAddress(wallet) == identity.Signer, nil
}

// TLSPins is the pin source of GET /api/attestor-tls.
func (s *attestorIdentity) TLSPins(ctx context.Context, minLease time.Duration) ([]string, time.Time, error) {
	identity, err := s.Current(ctx, minLease)
	if err != nil {
		return nil, time.Time{}, err
	}
	return append([]string(nil), identity.TLSPins...), identity.ExpiresAt, nil
}
