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

// instanceReadLimit bounds one shared read of the registry: everybody who asks
// meanwhile waits for it.
var instanceReadLimit = 10 * time.Second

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

// instanceWord is what the registry said about the app, and the second in which
// it was asked.
type instanceWord struct {
	registeredAt uint64
	owner        common.Address
	asked        int64
	err          error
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
	lastErr    error

	instanceReads singleflight.Group
	instance      instanceWord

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
	return s.verifiedCurrent(ctx, minLease, true)
}

func (s *attestorIdentity) verifiedCurrent(ctx context.Context, minLease time.Duration, cooldownGated bool) (*tee.AppIdentity, error) {
	identity, chapter, err := s.discover(ctx, minLease, cooldownGated)
	if err != nil {
		return nil, err
	}
	if err := s.verifyInstance(ctx, identity); err != nil {
		return nil, err
	}
	s.mu.Lock()
	withdrawn := s.invalidations != chapter
	if !withdrawn {
		s.confirmedRegisteredAt = identity.RegisteredAt
	}
	s.mu.Unlock()
	if withdrawn {
		return nil, tee.NotVerified(fmt.Errorf("attestor identity withdrawn during authorization"))
	}
	s.noteKnownEnd()
	return identity, nil
}

func (s *attestorIdentity) verifyInstance(ctx context.Context, identity *tee.AppIdentity) error {
	current, owner, err := s.liveInstance(ctx)
	if err != nil {
		return err
	}
	if current == 0 || owner == (common.Address{}) || current != identity.RegisteredAt {
		s.forgetRefused()
		return tee.NotVerified(fmt.Errorf("attestor registration instance changed"))
	}
	instance := strconv.FormatUint(current, 10) + ":" + strings.ToLower(owner.Hex())
	pinned, err := s.pinned(ctx, instance)
	if err != nil {
		return err
	}
	if pinned != instance {
		// Both values are public registry data; the log names what to authorize
		// and whether ATTESTOR_INSTANCE reached this process, since a deployment
		// whose compose does not forward it would otherwise fail silently.
		source := "stored; ATTESTOR_INSTANCE is not set in the provider's environment"
		if s.authorized != "" {
			source = "by ATTESTOR_INSTANCE"
		}
		s.forgetRefused()
		return tee.NotVerified(fmt.Errorf("attestor instance requires explicit re-authorization: live %s, authorized %s (%s)", instance, pinned, source))
	}
	if !time.Now().Before(identity.ExpiresAt) {
		return fmt.Errorf("attestor identity expired during authorization")
	}
	return nil
}

func (s *attestorIdentity) Known(ctx context.Context) (*tee.AppIdentity, error) {
	if s.knownMaxAge <= 0 {
		return s.Current(ctx, 0)
	}
	if s.rememberedNow() == nil {
		return s.verifiedCurrent(ctx, 0, true)
	}
	limited, cancel := context.WithTimeout(ctx, s.knownWaitLimit)
	defer cancel()
	var asked chan registryWord
	if cached, _ := s.cachedFor(0); cached == nil {
		asked = make(chan registryWord, 1)
		go func() { asked <- s.askRegistry(limited) }()
	}
	identity, err := s.verifiedCurrent(limited, 0, true)
	if err == nil || errors.Is(err, tee.ErrNotVerified) {
		return identity, err
	}
	word := registryWord{err: err}
	if asked != nil {
		word = <-asked
	}
	last := s.rememberedNow()
	if last == nil {
		return nil, err
	}
	if err := s.registryAgrees(word, last.identity); err != nil {
		return nil, err
	}
	s.noteKnownServe(ctx, last, err)
	return last.identity, nil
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

type registryWord struct {
	registeredAt uint64
	owner        common.Address
	pinned       string
	err          error
}

func (s *attestorIdentity) askRegistry(ctx context.Context) registryWord {
	var w registryWord
	if w.registeredAt, w.owner, w.err = s.liveInstance(ctx); w.err != nil || w.registeredAt == 0 {
		return w
	}
	if w.pinned = s.authorized; w.pinned == "" {
		w.pinned, w.err = s.rdb.Get(ctx, s.key).Result()
	}
	return w
}

// registryAgrees says whether the last verified identity may be gone by. A registry that cannot be read is no word
// about the app: then the identity counts when this process has seen its registration confirmed.
func (s *attestorIdentity) registryAgrees(w registryWord, identity *tee.AppIdentity) error {
	if w.err == nil {
		live := strconv.FormatUint(w.registeredAt, 10) + ":" + strings.ToLower(w.owner.Hex())
		if w.registeredAt != 0 && w.registeredAt == identity.RegisteredAt && live == w.pinned {
			return nil
		}
		s.forgetRefused()
		return tee.NotVerified(fmt.Errorf("the registry names instance %s, authorized is %q, last verified %d", live, w.pinned, identity.RegisteredAt))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.confirmedRegisteredAt != 0 && s.confirmedRegisteredAt == identity.RegisteredAt {
		return nil
	}
	return fmt.Errorf("the registration of the last verified identity cannot be checked: %w", w.err)
}

func (s *attestorIdentity) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// forgetRefused is for the registry's no. The identity that is still current stays for its lease: every use of it asks
// the registry again, and a refusal costs no new lookup.
func (s *attestorIdentity) forgetRefused() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remembered = nil
	s.confirmedRegisteredAt = 0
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

func (s *attestorIdentity) rememberedNow() *rememberedIdentity {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remembered == nil || now.Sub(s.remembered.verifiedAt) > s.knownMaxAge {
		return nil
	}
	rem := *s.remembered
	return &rem
}

// discover shares one tapp lookup among concurrent callers instead of
// serializing them behind a lock. The lookup runs on its own context, bounded
// by attestorLookupTimeout, so no caller's deadline or cancellation reaches
// another; each caller waits only as long as its own context allows.
func (s *attestorIdentity) discover(ctx context.Context, minLease time.Duration, cooldownGated bool) (*tee.AppIdentity, uint64, error) {
	if cached, chapter := s.cachedFor(minLease); cached != nil {
		return cached, chapter, nil
	}
	if cooldownGated {
		if err := s.inCooldown(); err != nil {
			return nil, 0, err
		}
	}
	lookup := s.lookups.DoChan("resolve", func() (any, error) {
		// A lookup that finished since the check above already serves this caller.
		if cached, chapter := s.cachedFor(minLease); cached != nil {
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
		s.lastFailed, s.lastErr = time.Time{}, nil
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

// liveInstance asks the registry, one read at a time. An answer serves whoever
// asks in the second in which its read began, and those who waited for it unless
// they came in a later second: they ask once more. A read that failed serves only
// those who waited for it.
func (s *attestorIdentity) liveInstance(ctx context.Context) (uint64, common.Address, error) {
	asked := s.clock().Unix()
	for tries := 1; ; tries++ {
		if word := s.instanceOf(asked); word != nil {
			return word.registeredAt, word.owner, nil
		}
		flight := s.instanceReads.DoChan("instance", func() (any, error) {
			now := s.clock().Unix()
			if word := s.instanceOf(now); word != nil {
				return *word, nil
			}
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), instanceReadLimit)
			defer cancel()
			word := instanceWord{asked: now}
			if word.registeredAt, word.owner, word.err = s.chain.GetAppInstance(readCtx, s.appID); word.err == nil {
				s.mu.Lock()
				s.instance = word
				s.mu.Unlock()
			}
			return word, nil
		})
		select {
		case result := <-flight:
			word := result.Val.(instanceWord)
			// The second one began after the question, whatever a clock that was set back says.
			if word.err != nil || word.asked >= asked || tries > 1 {
				return word.registeredAt, word.owner, word.err
			}
		case <-ctx.Done():
			return 0, common.Address{}, ctx.Err()
		}
	}
}

func (s *attestorIdentity) instanceOf(second int64) *instanceWord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.instance.asked != second || s.instance == (instanceWord{}) {
		return nil
	}
	word := s.instance
	return &word
}

func (s *attestorIdentity) inCooldown() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastFailed.IsZero() || s.clock().Sub(s.lastFailed) >= s.knownRetryLimit {
		return nil
	}
	return fmt.Errorf("%w: %w", errLookupCooldown, s.lastErr)
}

func (s *attestorIdentity) noteFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFailed, s.lastErr = s.clock(), err
	if errors.Is(err, tee.ErrNotVerified) {
		s.cached = nil
		s.remembered = nil
		s.invalidations++
	}
}

func (s *attestorIdentity) cachedFor(minLease time.Duration) (*tee.AppIdentity, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil && time.Until(s.cached.ExpiresAt) > minLease {
		return s.cached, s.invalidations
	}
	return nil, 0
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
