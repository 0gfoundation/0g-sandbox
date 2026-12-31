package acctbroker

import (
	"bytes"
	"github.com/0gfoundation/0g-sandbox/internal/alert"

	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ProviderInfo struct {
	BrokerAppID string
	Rate        appauth.Rate
	SealedOnly  bool
	Payout      string
	Region      string
}

type InfoClient interface {
	FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error)
	FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error)
}

type OwnerReader interface {
	AppOwner(ctx context.Context, appID string) (common.Address, error)
}

// takesReportsFrom: usage may come from every provider that was ever let in, also
// for the last minutes of an order that is closed by now; each item is held
// against its order. A report without items only says that the provider is alive,
// so every provider that has checked in may send it.
func (b *Broker) takesReportsFrom(ctx context.Context, appID string, empty bool) bool {
	l, err := b.Store.GetBriefListing(ctx, appID)
	if err == nil && (empty || !l.neverAdmitted()) {
		return true
	}
	open, err := b.Store.ProviderHasOpenOrders(ctx, appID)
	return err == nil && open
}

// namesItems is set by a list that is not empty. It looks at the text only: a
// list of two million zeros costs nothing.
type namesItems bool

func (n *namesItems) UnmarshalJSON(raw []byte) error {
	list := bytes.TrimSpace(raw)
	if string(list) == "null" {
		return nil
	}
	if list[0] != '[' || len(bytes.TrimSpace(list[1:len(list)-1])) > 0 {
		*n = true
	}
	return nil
}

// maxReportItems is more than a report of usageBodyLimit can name, an item has
// some 300 bytes. It bounds what the reading of a report costs.
const maxReportItems = 20000

type reportItems []UsageItem

func (l *reportItems) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	first, err := dec.Token()
	if err != nil || first == nil {
		return err
	}
	if first != json.Delim('[') {
		return BadRequestJSON{}
	}
	items := reportItems{}
	for dec.More() {
		if len(items) == maxReportItems {
			return BadRequestJSON{}
		}
		var item UsageItem
		if err := dec.Decode(&item); err != nil {
			return err
		}
		items = append(items, item)
	}
	*l = items
	return nil
}

func isEmptyReport(body []byte) bool {
	var report struct {
		Items namesItems `json:"items"`
	}
	return json.Unmarshal(body, &report) == nil && !bool(report.Items)
}

// verifyApp proves who sends a request before a byte of its body is read, and
// returns the body.
func (b *Broker) verifyApp(w http.ResponseWriter, r *http.Request, limit int64, trust func(appID string) bool, view *brokerAppView) (string, []byte, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	appID, _, err := appauth.Verify(r, b.AppID, trust, view, b.appNonces, b.Now())
	if err != nil {
		return appID, nil, err
	}
	body, err := io.ReadAll(r.Body)
	return appID, body, err
}

func refusedBy(view *brokerAppView, err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return view.refusal()
}

func (b *Broker) serveUsageReport(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(appauth.AppIDHeader) != "" && r.Header.Get("X-Wallet-Address") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if b.appNonces == nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	known := func(appID string) bool { return b.takesReportsFrom(r.Context(), appID, true) }
	view := &brokerAppView{b: b, known: true}
	providerAppID, body, err := b.verifyApp(w, r, usageBodyLimit, known, view)
	if err == nil && !isEmptyReport(body) && !b.takesReportsFrom(r.Context(), providerAppID, false) {
		err = appauth.ErrUntrustedApp
	}
	if err != nil {
		status := refusedBy(view, err)
		if providerAppID == "" {
			providerAppID = r.Header.Get(appauth.AppIDHeader)
		}
		b.noteReportRefusal(r.Context(), providerAppID, status, err)
		w.WriteHeader(status)
		return
	}
	code, resp, _, _, err := b.HandleUsage(r.Context(), providerAppID, body)
	if err != nil {
		b.noteReportRefusal(r.Context(), providerAppID, http.StatusInternalServerError, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if code >= 200 && code < 300 {
		b.noteReportAccepted(r.Context(), providerAppID)
	} else {
		b.noteReportRefusal(r.Context(), providerAppID, code, nil)
	}
	w.WriteHeader(code)
	w.Write(resp)
}

var reportRefusalLogEvery = time.Minute

const (
	reportRefusalAlertAt = 3
	refusalLookupLimit   = 2 * time.Second
)

// noteReportRefusal counts one refusal a minute. Anybody can send bad reports in
// a provider's name; the provider's own accepted report starts the count again.
func (b *Broker) noteReportRefusal(ctx context.Context, appID string, status int, reportErr error) {
	if appID == "" {
		return
	}
	lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalLookupLimit)
	defer cancel()
	listing, err := b.Store.GetBriefListing(lookup, appID)
	if err != nil {
		return
	}
	if listing.State == ListingStopped || listing.State == ListingPending {
		if open, err := b.Store.ProviderHasOpenOrders(lookup, appID); err != nil || !open {
			return
		}
	}
	errText := http.StatusText(status)
	if reportErr != nil {
		errText = reportErr.Error()
	}
	now := b.Now()
	b.reportRefusalMu.Lock()
	if b.reportRefusalLogged == nil {
		b.reportRefusalLogged = map[string]time.Time{}
	}
	if b.reportRefusalStreak == nil {
		b.reportRefusalStreak = map[string]int{}
	}
	if last, seen := b.reportRefusalLogged[appID]; seen && now.Sub(last) < reportRefusalLogEvery {
		b.reportRefusalMu.Unlock()
		return
	}
	b.reportRefusalLogged[appID] = now
	streak := b.reportRefusalStreak[appID] + 1
	b.reportRefusalStreak[appID] = streak
	b.reportRefusalMu.Unlock()
	zap.L().Warn("provider usage report refused",
		zap.String("app", appID), zap.Int("status", status), zap.String("error", errText))
	if streak == reportRefusalAlertAt {
		b.alertNow(alert.KindProviderReportsRefused, "a listed provider's usage reports keep being refused",
			map[string]any{"app": appID, "status": status, "error": errText})
	}
}

func (b *Broker) noteReportAccepted(ctx context.Context, appID string) {
	b.reportRefusalMu.Lock()
	delete(b.reportRefusalStreak, appID)
	b.reportRefusalMu.Unlock()
	if err := b.Store.TouchReport(ctx, appID, b.Now().Unix()); err != nil {
		zap.L().Warn("could not store the time of a report", zap.String("app", appID), zap.Error(err))
	}
}

type resolvedApp struct {
	signer    common.Address
	tlsPins   []string
	expiresAt time.Time
}

type resolveCall struct {
	done     chan struct{}
	err      error
	resolved resolvedApp
	void     bool
}

var (
	errLookupTimedOut = errors.New("acctbroker: the app identity lookup did not answer in time")
	errLookupResting  = errors.New("acctbroker: the app identity rests after a lookup that failed")

	resolveWaitLimit       = 10 * time.Second
	resolveLookupLimit     = 125 * time.Second
	resolveBackgroundSlack = 100 * time.Second
)

// brokerAppView resolves the sender of one request and keeps whether it could
// not: that is no answer about the sender, so the request is refused with 503.
type brokerAppView struct {
	b           *Broker
	noLookup    bool
	notVerified bool
	known       bool
}

func (v *brokerAppView) refusal() int {
	if v.noLookup {
		return http.StatusServiceUnavailable
	}
	return http.StatusUnauthorized
}

func (v *brokerAppView) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	var resolved *resolvedApp
	var err error
	if v.known {
		resolved, err = v.b.knownApp(ctx, appID)
	} else {
		resolved, err = v.b.resolveApp(ctx, appID)
	}
	if err != nil {
		v.notVerified = errors.Is(err, ErrAppNotVerified)
		v.noLookup = !v.notVerified
		return common.Address{}, nil, time.Time{}, err
	}
	return resolved.signer, resolved.tlsPins, resolved.expiresAt, nil
}

type ownerEntry struct {
	owner common.Address
	at    time.Time
}

type Broker struct {
	Store               Store
	AppID               string
	Resolver            appauth.Resolver
	OwnerReader         OwnerReader
	InfoClient          InfoClient
	Accounts            AccountClient
	Alerter             alert.Alerter
	PassDeadline        time.Duration
	MaxItemAge          int64 // seconds the account service takes a usage item for
	ChargeRetryAfter    time.Duration
	AccountStaleSecs    int64 // seconds a stored verdict is believed for
	IdentityMaxAgeSecs  int64 // seconds a verified identity still counts when no current one can be brought
	identity            *identityBook
	identityOnce        sync.Once
	lastKeysMu          sync.Mutex
	lastKeysLoaded      bool
	lastKeysTold        sync.Once
	walletsAnswered     atomic.Bool
	walletsAnsweredKept atomic.Bool // the store has it too
	walletsTold         atomic.Int64
	lastKeysRows        map[string]heardKey
	lastKeysTurn        [64]sync.Mutex
	lastKeysNamed       map[string]feedWord // what the feed named lately
	accountCalls        atomic.Int64        // about an address, numbered in the order they begin
	UsageKeepDays       int
	Now                 func() time.Time
	Key                 *ecdsa.PrivateKey
	SignerAddress       common.Address
	ProviderGateway     ProviderGateway
	ReportItemsPerCall  int
	ReportCallsAtOnce   int
	CodeReader          CodeReader
	Approved            *appcode.List
	CodeUnchecked       bool
	AutoAdmit           bool
	AdminAddresses      []common.Address
	userNonces          appauth.NonceStore
	appNonces           appauth.NonceStore
	orderIDs            func() string
	insecureListings    bool
	refreshBackoff      refreshBackoff
	listingStateMu      sync.Mutex
	listingFailMu       sync.Mutex
	listingFails        map[string]int
	listingInFlight     sync.Map
	reportLocks         sync.Map
	resending           sync.RWMutex
	heldAlertsMu        sync.Mutex
	heldAlerts          map[string]int64
	waitingAlertsMu     sync.Mutex
	waitingAlerts       map[string]time.Time
	unansweredMu        sync.Mutex
	imageMismatchMu     sync.Mutex
	imageMismatchAt     map[string]int64
	unanswered          map[string]time.Time
	deleteInflightMu    sync.Mutex
	deleteInflight      map[int64]bool
	actionInflight      sync.Map
	passLimsMu          sync.Mutex
	passLims            map[string]*deleteLimiter
	reportRefusalMu     sync.Mutex
	reportRefusalLogged map[string]time.Time
	reportRefusalStreak map[string]int
	strangerMu          sync.Mutex
	strangerRefused     map[string]time.Time
	strangerLane        chan struct{}
	checksMu            sync.Mutex
	checks              map[string]*runningCheck
	waitsMu             sync.Mutex
	waitsAlerted        map[string]bool

	reportTurnsMu         sync.Mutex
	reportTurns           map[string]reportTurn
	reportCalls           int64
	reportPasses          int64
	chargesWaitingAlerted time.Time
	unreachableToldMu     sync.Mutex
	feedToldAt            time.Time
	lookupsToldAt         time.Time
	acctLocks             turns.Turns
	startTurns            turns.Turns
	enterMu               sync.Mutex
	enterPlaces           map[string]int
	enterTotal            int
	granteeApps           []string
	grantRequests         grantRequests

	resolverMu    sync.Mutex
	resolverCache map[string]resolvedApp
	resolverCalls map[string]*resolveCall
	ownerMu       sync.Mutex
	ownerCache    map[string]ownerEntry
	ownerCacheTTL time.Duration
	checkinRest   time.Duration
	resolverLease time.Duration
}

func (b *Broker) SetAlerter(a alert.Alerter) {
	b.Alerter = a
}

const (
	MaxItemAgeDefault       = 7 * 86400
	AccountStaleSecsDefault = 86400
)

func NewBroker(store Store, appID string, resolver appauth.Resolver, owners OwnerReader, info InfoClient, accounts AccountClient, now func() time.Time) *Broker {
	return &Broker{
		Store: store, AppID: appID,
		Resolver:           resolver,
		OwnerReader:        owners,
		InfoClient:         info,
		Accounts:           accounts,
		MaxItemAge:         MaxItemAgeDefault,
		ReportItemsPerCall: 200,
		Now:                now,
		resolverCache:      map[string]resolvedApp{},
		ownerCache:         map[string]ownerEntry{},
		ownerCacheTTL:      checkEvery / 2,
		checkinRest:        20 * time.Second,
		resolverLease:      10 * time.Minute,
	}
}

func writeJSON(status int, v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func statusBody(status int) []byte {
	return writeJSON(status, map[string]any{"status": status})
}

func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return BadRequestJSON{}
	}
	return nil
}

type BadRequestJSON struct{}

func (BadRequestJSON) Error() string { return "bad json" }

func NewTeeResolver(chainID int64, registry string) *teeResolver {
	return &teeResolver{chainID: chainID, registry: registry, resolve: tee.ResolveAppIdentity}
}

var _ appauth.Resolver = (*teeResolver)(nil)

type teeResolver struct {
	chainID  int64
	registry string
	resolve  func(ctx context.Context, chainID uint64, registry, appID string) (*tee.AppIdentity, error)
	last     sync.Map // app id → *tee.AppIdentity
}

func (t *teeResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	id, err := t.lookUp(ctx, appID)
	if err != nil {
		return common.Address{}, nil, time.Time{}, err
	}
	return id.Signer, id.TLSPins, id.ExpiresAt, nil
}

func (t *teeResolver) lookUp(ctx context.Context, appID string) (*tee.AppIdentity, error) {
	id, err := t.resolve(ctx, uint64(t.chainID), t.registry, appID)
	if err != nil {
		if status.Code(err) == codes.NotFound || errors.Is(err, tee.ErrNotVerified) {
			t.last.Delete(appID)
			return nil, fmt.Errorf("%w: %v", ErrAppNotVerified, err)
		}
		return nil, err
	}
	t.last.Store(appID, id)
	return id, nil
}

func (b *Broker) SetKeys(key *ecdsa.PrivateKey, signer common.Address) {
	b.Key = key
	b.SignerAddress = signer
}

func (b *Broker) SetNonces(appNs, userNs appauth.NonceStore) {
	b.appNonces = appNs
	b.userNonces = userNs
}

func (b *Broker) SetOrderIDs(fn func() string) {
	b.orderIDs = fn
}

func (b *Broker) SetGateway(gw ProviderGateway) {
	b.ProviderGateway = gw
}

func NewUserNonceStore(store *SQLiteStore) appauth.NonceStore {
	return &userNonceStore{store: store}
}

type userNonceStore struct {
	store *SQLiteStore
}

func (n *userNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	return sqliteNonceUse(n.store, `INSERT INTO user_nonces(nonce, expires_at) VALUES (?,?)`, ctx, nonce, until)
}

type appNonceStore struct {
	store *SQLiteStore
}

func NewAppNonceStore(store *SQLiteStore) appauth.NonceStore {
	return &appNonceStore{store: store}
}

func (n *appNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	return sqliteNonceUse(n.store, `INSERT INTO app_nonces(nonce, expires_at) VALUES (?,?)`, ctx, nonce, until)
}

func sqliteNonceUse(store *SQLiteStore, insertQuery string, ctx context.Context, nonce string, until time.Time) (bool, error) {
	store.queries.Add(1)
	_, err := store.db.ExecContext(ctx, insertQuery, nonce, until.Unix())
	if err != nil && strings.Contains(err.Error(), "constraint") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	store.queries.Add(1)
	store.db.ExecContext(ctx, `DELETE FROM user_nonces WHERE expires_at < strftime('%s','now')`)
	store.db.ExecContext(ctx, `DELETE FROM app_nonces WHERE expires_at < strftime('%s','now')`)
	return true, nil
}
