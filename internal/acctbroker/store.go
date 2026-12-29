package acctbroker

import (
	"context"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
)

type ListingState string

type SnapshotSize struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	CPU       int64  `json:"cpu"`
	MemGB     int64  `json:"mem"`
	DiskGB    int64  `json:"disk"`
	ImageHash string `json:"image_hash"`
}

const (
	ListingPending   ListingState = "pending"
	ListingListed    ListingState = "listed"
	ListingSuspended ListingState = "suspended"
	ListingStopped   ListingState = "stopped"
)

type ListingAdmission string

const (
	AdmissionPending  ListingAdmission = "pending"
	AdmissionAdmitted ListingAdmission = "admitted"
	AdmissionStopped  ListingAdmission = "stopped"
)

func StateOf(admission ListingAdmission, suspended bool) ListingState {
	switch admission {
	case AdmissionStopped:
		return ListingStopped
	}
	if suspended {
		return ListingSuspended
	}
	if admission == AdmissionPending {
		return ListingPending
	}
	return ListingListed
}

type OrderState string

const (
	OrderPlacing   OrderState = "placing"
	OrderOpen      OrderState = "open"
	OrderClosed    OrderState = "closed"
	OrderAbandoned OrderState = "abandoned"
)

type Listing struct {
	AppID         string
	URL           string
	Payout        string
	Owner         string
	State         ListingState
	Rate          appauth.Rate
	SealedOnly    bool
	BrokerAppID   string
	FirstListedAt int64
	CreatedAt     int64
	UpdatedAt     int64
	RefreshNote   string

	Admission       ListingAdmission
	AdmissionBy     string
	AdmissionAt     int64
	AdmissionReason string
	AdmissionOwner  string
	Suspended       bool
	Code            string
	CodeNote        string
	CodeApproved    bool
	RunningCode     appcode.Running
	CodeReadAt      int64
	Region          string
	LastCheckinAt   int64
	LastReportAt    int64
	CheckedAt       int64
	Version         int64
}

// ShownNote says why the state is what it is. RefreshNote alone is what the
// last check found.
func (l Listing) ShownNote() string {
	switch {
	case l.State == ListingStopped:
		return l.AdmissionReason
	case l.RefreshNote == "" && l.State == ListingPending && l.AdmissionOwner != "":
		return noteOwnerChanged
	}
	return l.RefreshNote
}

type Decision struct {
	ID     int64
	AppID  string
	At     int64
	By     string
	Action string
	Reason string
	Owner  string
}

type CheckWrite struct {
	URL          string
	Owner        string
	Payout       string
	Region       string
	Rate         appauth.Rate
	SealedOnly   bool
	BrokerAppID  string
	Code         string
	CodeNote     string
	CodeApproved bool
	RunningCode  appcode.Running
	CodeReadAt   int64
	Snaps        []SnapshotSize
	SnapsRead    bool // false keeps the stored ones
	Note         string
	State        ListingState
	Suspended    bool
	Admission    ListingAdmission
	CheckedAt    int64
}

type Order struct {
	ID            string
	ProviderAppID string
	SandboxID     string
	AccountID     string
	PrincipalID   string
	KeyID         string
	KeyAddress    string // the wallet that is this key, lower case
	CPU           int64
	MemGB         int64
	DiskGB        int64
	Rate          appauth.Rate
	State         OrderState
	CreatedAt     int64
	UpdatedAt     int64
	OpenedAt      int64
	ClosedAt      int64
	StartedAt     int64
	OrderedBy     string // the app signer that placed it for a key, "" when the key did it itself
	OrderedByApp  string // the app id of that signer
	ForKey        string // the key that allowed the app

	StopAskedAt     int64 // 0 while no stop is in force
	StopConfirmedAt int64 // when the provider answered that it took on the stop or the delete, 0 before
	StopCount       int64 // the stops asked for so far; it tells one from the next
	StopPresses     int64 // the same with every further press while one was in force
	StopReason      string
}

// chargedAfterStart is how long after a start what runs is charged whatever was
// asked for meanwhile. The runtime neither stops nor deletes what is still coming
// up, so it runs on until the provider's next report or the delete's next try;
// were that free, starts and stops in turns would run a sandbox for nothing.
const chargedAfterStart = 120

func stopInForce(o *Order) bool {
	return o != nil && o.StopAskedAt > 0
}

func lastStart(o *Order) int64 {
	if o.StartedAt > 0 {
		return o.StartedAt
	}
	return max(o.OpenedAt, o.CreatedAt)
}

// countsFrom is the moment from which a stop or a delete asked for at asked
// keeps run seconds off the bill.
func countsFrom(o *Order, asked int64) int64 {
	from := max(asked, lastStart(o)+chargedAfterStart)
	if o.StopConfirmedAt > 0 {
		from = min(from, o.StopConfirmedAt)
	}
	return from
}

func stopCountsFrom(o *Order) int64 { return countsFrom(o, o.StopAskedAt) }

type timeSpan struct{ from, to int64 }

// Grant lets an app order for the key Owner until ValidUntil.
type Grant struct {
	Owner      string   `json:"owner"`
	Grantee    string   `json:"grantee"`
	AppID      string   `json:"app_id"`
	Actions    []string `json:"actions"`
	ValidUntil int64    `json:"valid_until"`
	CreatedAt  int64    `json:"created_at"`
	KeyID      string   `json:"-"` // the key that paid for the owner when it was given; empty in rows from before
}

func (g Grant) Ended(now int64) bool {
	return g.ValidUntil <= now
}

// HoldsFor says whether the grant lets an app order at the cost of this key. It was given for the one that paid then:
// when another takes its place the owner is asked again. A row without one is of the time when only registered keys paid.
func (g Grant) HoldsFor(keyID string) bool {
	if g.KeyID == "" {
		return !IsWalletKeyID(keyID)
	}
	return g.KeyID == keyID
}

type OrderWindowKey struct {
	ProviderAppID string
	SandboxID     string
}

type OrderWindow struct {
	ProviderAppID string
	SandboxID     string
	WindowStart   int64
	RunSecs       int64
	RanSince      bool
}

type UsageItem struct {
	SandboxID string `json:"sandbox_id"`
	OrderID   string `json:"order_id"`
	AccountID string `json:"account_id"`
	CPU       int64  `json:"cpu"`
	MemGB     int64  `json:"mem_gb"`
	DiskGB    int64  `json:"disk_gb"`
	RunSecs   int64  `json:"run_secs"`
	Present   bool   `json:"present"`
	Closed    bool   `json:"closed"`
}

type UsageReport struct {
	WindowStart int64       `json:"window_start"`
	WindowEnd   int64       `json:"window_end"`
	Items       reportItems `json:"items"`
}

type ItemAnswer struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
}

type AccountItem struct {
	EventID        string `json:"event_id"`
	WindowStart    int64  `json:"window_start"`
	WindowEnd      int64  `json:"window_end"`
	AccountID      string `json:"account_id"`
	PrincipalID    string `json:"principal_id"`
	KeyID          string `json:"key_id"`
	SKU            string `json:"sku"`
	Unit           string `json:"unit"`
	QuantityMicros int64  `json:"quantity_micros"`
	RateMicros     int64  `json:"rate_micros"`
	AmountMicros   int64  `json:"amount_micros"`
	ProviderMicros int64  `json:"provider_micros"`
	ProviderID     string `json:"provider_id"`
	Resource       string `json:"resource"`
}

type ProviderDelete struct {
	ID            int64
	OrderID       string
	ProviderAppID string
	SandboxID     string
	Attempts      int64
	CreatedAt     int64
	NextTryAt     int64
	Done          bool
}

type PlacingForward struct {
	OrderID       string
	ProviderAppID string
	ForwardBody   []byte
	Payload       []byte
	UpdatedAt     int64
}

type TripleVerdict struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	Serve       bool
	Reason      string
	PayerID     string  // the sponsor whose account pays, "" while the account pays for itself
	Scopes      []Scope // what each bound has left, as of the answer
	RefreshedAt int64   // when the call of the answer began
	WrittenAt   int64   // when it is stored
	Cursor      int64   // of the account service's feed, read before the answer this was taken from
}

// KeyState is what the account service last said about a key.
type KeyState struct {
	KeyID     string
	Usable    bool
	ExpiresAt int64 // 0: never
	BegunAt   int64 // when the call of the answer began
	WrittenAt int64 // when it is stored
	Cursor    int64 // as in TripleVerdict; 0 when the answer had none
	MarkedAt  int64 // set while the key has to be read again; only read, never set, by writers
}

func (k KeyState) unusableAt(now int64) bool {
	return !k.Usable || (k.ExpiresAt != 0 && k.ExpiresAt <= now)
}

func (t TripleVerdict) sameTriple(o TripleVerdict) bool {
	return t.AccountID == o.AccountID && t.PrincipalID == o.PrincipalID && t.KeyID == o.KeyID
}

type OutboxEntry struct {
	Seq           int64
	ProviderAppID string
	SandboxID     string
	WindowStart   int64
	AccountID     string
	Items         []AccountItem
	Attempts      int64
}

// OutboxPlace is a place in the line of an account's waiting windows, which are sent by their minute.
type OutboxPlace struct {
	WindowStart int64
	Seq         int64
}

type AccountBacklog struct {
	AccountID string
	Oldest    int64 // the oldest minute that is still taken; 0: none
	TooOld    bool  // has minutes that are not taken any more
}

type WaitingCharge struct {
	AccountID   string
	PrincipalID string
	KeyID       string
	PayerID     string
	Micros      int64
}

type OutboxResult struct {
	Seq          int64
	Sent         bool     // every item settled: the row goes out
	Poisoned     bool     // every item refused for good and nothing taken
	RefusedIDs   []string // refused for good; their spend comes off
	TakenIDs     []string // applied or duplicate; never sent again
	HeldIDs      []string // the answer holds them; they wait and count until it releases them
	TryAgain     int64    // when the rest of the row goes out; 0 when settled
	TryAgainSoon int64    // the oldest held minute of the account goes out again this long after the call began
}

type WaitingCharges struct {
	Accounts int64
	Minutes  int64
	Since    int64 // when the first of them came in
}

var orderStateRank = map[OrderState]int{
	OrderPlacing:   0,
	OrderOpen:      1,
	OrderAbandoned: 1,
	OrderClosed:    2,
}

func StateMovesForward(from, to OrderState) bool {
	return orderStateRank[to] > orderStateRank[from]
}

type Store interface {
	Migrate() error
	UpsertListing(ctx context.Context, l *Listing) error
	WriteCheck(ctx context.Context, appID string, fromVersion int64, w CheckWrite) (bool, error)
	AdmitListing(ctx context.Context, seen *Listing, by, owner string, at int64) (bool, error)
	AdmitWaiting(ctx context.Context, appID, owner string, at int64) (bool, error)
	StopListing(ctx context.Context, appID, by, reason string, at int64) (bool, error)
	TouchCheckin(ctx context.Context, appID string, at int64) error
	TouchReport(ctx context.Context, appID string, at int64) error
	AddStranger(ctx context.Context, l *Listing, max int) error
	NeverAdmittedAppIDs(ctx context.Context) (map[string]bool, error)
	DropSilentStrangers(ctx context.Context, silentBefore int64) (int64, error)
	InsertProviderDecision(ctx context.Context, d Decision) error
	ProviderDecisions(ctx context.Context, appID string, limit int) ([]Decision, error)
	AllProviderDecisions(ctx context.Context, limit int) (map[string][]Decision, error)
	OpenOrderCounts(ctx context.Context) (map[string]int64, error)
	GetListing(ctx context.Context, appID string) (*Listing, error)
	EachListing(ctx context.Context, visit func(Listing)) error
	GetBriefListing(ctx context.Context, appID string) (*Listing, error)
	ListBriefListings(ctx context.Context) ([]Listing, error)
	ReplaceProviderSnapshots(ctx context.Context, appID string, snaps []SnapshotSize) (string, error)
	AllProviderSnapshots(ctx context.Context) (map[string]map[string]SnapshotSize, error)
	CreateOrder(ctx context.Context, o *Order) error
	PlaceOrder(ctx context.Context, o *Order, heldUntil, now int64, forwardBody, payload []byte, keyState KeyState) error
	SetOrderOpen(ctx context.Context, id string, sandboxID string, cpu, memGB, diskGB int64, rate appauth.Rate, now int64) error
	SetOrderForward(ctx context.Context, id string, state OrderState, now int64) error
	GetOrder(ctx context.Context, id string) (*Order, error)
	FindOrderBySandbox(ctx context.Context, providerAppID, sandboxID string) (*Order, error)
	StopPresses(ctx context.Context, sandboxID string) (map[string]int64, error)
	StartOrder(ctx context.Context, orderID string, payer TripleVerdict, keyState KeyState, address, grantHeldFor string, stopPresses, now int64) (before *Order, err error)
	UndoStart(ctx context.Context, before *Order, now int64) error
	EndStart(orderID string)
	AskStop(ctx context.Context, orderID string, now int64) (nth int64, err error)
	ConfirmStop(ctx context.Context, orderID string, nth, answeredAt int64) error
	NewestOrderWindowsByAccount(ctx context.Context, accountID string) (map[OrderWindowKey]OrderWindow, error)
	ListOrdersByAccount(ctx context.Context, accountID string, states ...OrderState) ([]Order, error)
	OpenOrdersOfWallet(ctx context.Context, address string) ([]Order, error)
	ListOrdersOfPayer(ctx context.Context, payerID string) ([]Order, error)
	NewestOrderWindowsOfPayer(ctx context.Context, payerID string) (map[OrderWindowKey]OrderWindow, error)
	ProviderHasOpenOrders(ctx context.Context, providerAppID string) (bool, error)
	SavePlacingForward(ctx context.Context, orderID, providerAppID string, forwardBody, payload []byte, sentAt int64) error
	ListPlacingForwards(ctx context.Context) ([]PlacingForward, error)
	StuckPlacingOrders(ctx context.Context, olderThan, now int64, limit int) ([]Order, error)
	DeletePlacingForward(ctx context.Context, orderID string) error
	SweepStrayPlacingForwards(ctx context.Context) error
	ClaimOrderWork(ctx context.Context, orderID string, heldUntil int64, now int64) (bool, error)
	ReleaseOrderWork(ctx context.Context, orderID string) error
	EnqueueProviderDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) error
	OpenOrderHoldingSandbox(ctx context.Context, providerAppID, sandboxID, exceptOrderID string) (string, error)
	ProviderDeletesQueuedForOrder(ctx context.Context, orderID string) (int64, error)
	DueProviderDeletes(ctx context.Context, now int64) ([]ProviderDelete, error)
	SaveProviderDeleteAttempt(ctx context.Context, id, attempts, nextTryAt int64) error
	FinishProviderDelete(ctx context.Context, id, answeredAt int64) error
	NotifyProviderDeleteAlerted(ctx context.Context, id int64) error
	ProviderDeletePayload(ctx context.Context, id int64) ([]byte, error)
	InsertUsageWindow(ctx context.Context, providerAppID string, sandboxID string, windowStart int64, itemBytes, amountsBytes, answer []byte, accountItems []AccountItem) error
	UsageSnapshot(ctx context.Context, providerAppID string, windowStart int64, orderIDs, sandboxIDs []string) (*snapshot, error)
	InsertUsageWindowsBatch(ctx context.Context, providerAppID string, rowsIn []windowRow) ([]windowRow, error)
	PendingOutbox(ctx context.Context, limit int) ([]OutboxEntry, error)
	PendingOutboxAccounts(ctx context.Context, taken, now int64) ([]AccountBacklog, error)
	PendingOutboxForAccount(ctx context.Context, accountID string, after OutboxPlace, before, now int64, limit int) ([]OutboxEntry, error)
	MarkOutboxOutcomes(ctx context.Context, results []OutboxResult, verdicts []TripleVerdict, now int64) error
	ResendUsage(ctx context.Context, since int64) (int64, error)
	PendingOutboxWaiting(ctx context.Context) (WaitingCharges, error)
	WaitingChargesByTriple(ctx context.Context) ([]WaitingCharge, error)
	SetTripleVerdict(ctx context.Context, tv TripleVerdict) error
	SetTripleVerdicts(ctx context.Context, tvs []TripleVerdict) error
	AccountSpendSince(ctx context.Context, accountID, sinceDay string) (map[string]int64, error)
	TripleVerdicts(ctx context.Context) ([]TripleVerdict, error)
	AbandonPlacing(ctx context.Context, orderID string, now int64) error
	AbandonPlacingWithDelete(ctx context.Context, orderID string, now int64, providerAppID, sandboxID string, payload []byte) error
	CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error)
	PendingDeleteForAccount(ctx context.Context, accountID, sandboxID string) (bool, error)
	PutGrant(ctx context.Context, g Grant) error
	GetGrant(ctx context.Context, owner, grantee string) (*Grant, error)
	DeleteGrant(ctx context.Context, owner, grantee string) (bool, error)
	GrantsOfOwner(ctx context.Context, owner string) ([]Grant, error)
	GranteeKnown(ctx context.Context, grantee string) (bool, error)
	FindOrderByOrderer(ctx context.Context, orderer, sandboxID string) (*Order, error)
	OpenOrdersFor(ctx context.Context, orderer, forKey string) ([]Order, error)
	OpenOrderPayers(ctx context.Context) ([]payer, error)
	SetKeyState(ctx context.Context, state KeyState) error
	StoredKeyState(ctx context.Context, keyID string) (KeyState, bool, error)
	FeedCursor(ctx context.Context) (string, error)
	SetFeedCursor(ctx context.Context, cursor string) error
	MoveFeedCursor(ctx context.Context, place, next string, at int64, lost bool, events []AccountEvent) ([]payer, error)
	CleanOldRows(ctx context.Context, usageKeepDays int, now int64) (int64, error)
}

type QueryCounter interface {
	QueryCountReset()
	QueryCount() int64
}
