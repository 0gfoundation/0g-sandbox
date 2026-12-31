package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

// One signature lets an app order for the key that signed (contract §6,
// "Ordering for a key"). The key that allowed it pays, as if it had sent the
// request itself.

const (
	grantBodyLimit     = 4 << 10
	grantMaxValidAhead = 366 * 86400
)

var grantActions = []string{"create", "start", "stop", "delete"}

type grantBody struct {
	Actions    []string `json:"actions"`
	ValidUntil int64    `json:"valid_until"`
}

// spelledOnce refuses what reads differently in a wallet, which shows every byte,
// than here: one of the names twice or in other letters (Go takes the last of
// them), an escaped name, anything behind the object.
func spelledOnce(raw []byte, names ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return BadRequestJSON{}
	}
	seen := map[string]bool{}
	for dec.More() {
		before := dec.InputOffset()
		token, err := dec.Token()
		if err != nil {
			return err
		}
		if bytes.ContainsRune(raw[before:dec.InputOffset()], '\\') {
			return errors.New("the name of a field is written without escapes")
		}
		name, _ := token.(string)
		for _, known := range names {
			if strings.EqualFold(name, known) && (name != known || seen[known]) {
				return fmt.Errorf("the field %q must stand there once, written like this", known)
			}
		}
		seen[name] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("something stands behind the object")
	}
	return nil
}

func parseGrantBody(raw []byte, now int64) (grantBody, error) {
	var p grantBody
	if err := spelledOnce(raw, "actions", "valid_until"); err != nil {
		return p, fmt.Errorf("the grant body is not a grant: %v", err)
	}
	if bytes.ContainsRune(raw, '\\') {
		return p, errors.New("a grant is written without escapes")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("the grant body is not a grant: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return p, errors.New("unexpected data after the grant object")
	}
	if len(p.Actions) == 0 {
		return p, errors.New("actions must not be empty")
	}
	for i, a := range p.Actions {
		if !slices.Contains(grantActions, a) {
			return p, fmt.Errorf("unknown action %q", a)
		}
		if slices.Contains(p.Actions[:i], a) {
			return p, fmt.Errorf("duplicate action %q", a)
		}
	}
	switch {
	case p.ValidUntil == 0:
		return p, errors.New("valid_until is required")
	case p.ValidUntil <= now:
		return p, errors.New("valid_until must be in the future")
	case p.ValidUntil > now+grantMaxValidAhead:
		return p, errors.New("valid_until must be at most 366 days ahead")
	}
	return p, nil
}

// SetGranteeApps names the only apps a key may allow to order for it.
func (b *Broker) SetGranteeApps(apps []string) { b.granteeApps = apps }

func (b *Broker) GranteeApps() []string { return b.granteeApps }

func lowerAddress(text string) string { return strings.ToLower(common.HexToAddress(text).Hex()) }

type userRefusal struct {
	status int
	code   string
	extra  map[string]any
}

func (u *userRefusal) write(w http.ResponseWriter) { writeUserError(w, u.status, u.code, u.extra) }

func badField(field string) *userRefusal {
	return &userRefusal{http.StatusBadRequest, "bad_request", map[string]any{"field": field}}
}

func noGrant(action string) *userRefusal {
	return &userRefusal{http.StatusForbidden, "no_grant", map[string]any{"action": action}}
}

func granteeNotAllowed() *userRefusal {
	return &userRefusal{status: http.StatusForbidden, code: "grantee_not_allowed"}
}

func internalError() *userRefusal {
	return &userRefusal{status: http.StatusInternalServerError, code: "internal_error"}
}

// whoSigned is the address that signed the request. It has answered when ok is false.
func (b *Broker) whoSigned(w http.ResponseWriter, r *http.Request) (caller string, m *walletMessage, ok bool) {
	addr, msg, err := b.verifyWallet(r)
	if err != nil {
		notSigned(err).write(w)
		return "", nil, false
	}
	return strings.ToLower(addr.Hex()), &msg, true
}

func notSigned(err error) *userRefusal {
	switch {
	case errors.Is(err, appauth.ErrMixedAuth):
		return &userRefusal{status: http.StatusBadRequest, code: "bad_request"}
	case errors.Is(err, errNonceStore):
		return internalError()
	}
	return &userRefusal{status: http.StatusUnauthorized, code: "unauthorized"}
}

// payerByGrant is who pays for what caller asks for on behalf of owner. The
// registry is not asked: it was when the grant was made. order is the sandbox
// that is to be started, nil when there is none yet: while its wallet is the same
// user's it is paid for as it was ordered, though the wallet is a key by now.
func (b *Broker) payerByGrant(ctx context.Context, caller, owner, action string, order *Order) (*userContext, *userRefusal) {
	grant, err := b.Store.GetGrant(ctx, owner, caller)
	if err != nil {
		zap.L().Error("could not read a grant", zap.String("owner", owner), zap.String("grantee", caller), zap.Error(err))
		return nil, internalError()
	}
	switch {
	case grant == nil:
		return nil, noGrant(action)
	case !slices.Contains(b.granteeApps, grant.AppID):
		// "No grant" would have the key sign one after the other in vain.
		return nil, granteeNotAllowed()
	case grant.Ended(b.Now().Unix()), action != "account" && !slices.Contains(grant.Actions, action):
		return nil, noGrant(action)
	}
	key, asked, refused := b.payingKeyFor(ctx, owner, action)
	if refused != nil {
		return nil, refused
	}
	paysNow := key.KeyID
	if order != nil && IsWalletKeyID(order.KeyID) && order.KeyID != paysNow {
		begun := b.Now().Unix()
		lookup, cancel := context.WithTimeout(ctx, keyLookupLimit)
		defer cancel()
		switch user, err := b.lookUpWallet(lookup, owner, false); {
		case err == nil:
			key, asked = user, begun
		case errors.Is(err, errKeyMarkUnwritten):
			return nil, internalError()
		case !errors.Is(err, ErrKeyUnknown):
			return nil, orderNotRead(errUserNotRead)
		}
	}
	if order != nil && key.AccountID != order.AccountID {
		return nil, &userRefusal{status: http.StatusForbidden, code: "payer_moved"}
	}
	// A grant that was given while the wallet's key pays counts for what the wallet ordered before, too: no other can be
	// given then. The key ends when its wallet leaves its user, so it is the same person's.
	heldFor := key.KeyID
	if !grant.HoldsFor(heldFor) {
		heldFor = paysNow
	}
	if !grant.HoldsFor(heldFor) {
		return nil, noGrant(action)
	}
	return &userContext{address: owner, key: key, asked: asked, orderer: caller, granteeApp: grant.AppID, forKey: owner, grantHeldFor: heldFor}, nil
}

// logGrantee: every order and every start an app makes for a key is one line.
func logGrantee(uc *userContext, action, orderID string) {
	if uc.granteeApp == "" {
		return
	}
	zap.L().Info("an app acted for a key that allowed it", zap.String("app", uc.granteeApp),
		zap.String("action", action), zap.String("order", orderID), zap.String("key", uc.address))
}

// onBehalfOf is the key the query names. ok is false when it names none, two,
// no address or the caller itself.
func onBehalfOf(r *http.Request, caller string) (owner string, named, ok bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	values, named := query["on_behalf_of"]
	if !named {
		return "", false, err == nil
	}
	if err != nil || len(values) != 1 || !common.IsHexAddress(values[0]) {
		return "", true, false
	}
	owner = lowerAddress(values[0])
	return owner, true, owner != caller
}

// whoSignedForItself is whoSigned on a route where nobody orders for another key.
func (b *Broker) whoSignedForItself(w http.ResponseWriter, r *http.Request) (string, *walletMessage, bool) {
	caller, m, ok := b.whoSigned(w, r)
	return caller, m, ok && forItself(w, r)
}

func forItself(w http.ResponseWriter, r *http.Request) bool {
	if _, named, ok := onBehalfOf(r, ""); named || !ok {
		badField("on_behalf_of").write(w)
		return false
	}
	return true
}

// authenticateUserRoute serves the routes a key uses for itself or, with
// on_behalf_of, an app for a key that allowed it.
func (b *Broker) authenticateUserRoute(w http.ResponseWriter, r *http.Request, bodyLimit int64, wants string) (*userContext, []byte, bool) {
	arrived := b.Now()
	caller, m, ok := b.whoSigned(w, r)
	if !ok {
		return nil, nil, false
	}
	owner, named, ok := onBehalfOf(r, caller)
	if !ok {
		badField("on_behalf_of").write(w)
		return nil, nil, false
	}
	var uc *userContext
	var refused *userRefusal
	switch {
	case !named:
		uc = &userContext{address: caller}
		uc.key, uc.asked, refused = b.payingKeyFor(r.Context(), caller, wants)
	case wants == "list":
		uc = &userContext{address: owner, orderer: caller, forKey: owner}
	default:
		uc, refused = b.payerByGrant(r.Context(), caller, owner, wants, nil)
	}
	if refused != nil {
		refused.write(w)
		return nil, nil, false
	}
	uc.arrived = arrived
	if named && r.Method == http.MethodGet {
		return uc, nil, noBodyPromised(w, m)
	}
	body, ok := b.holdUserBody(w, r, m, bodyLimit)
	if !ok {
		return nil, nil, false
	}
	return uc, body, true
}

// payerAndOrder finds the order of a request about one sandbox and who pays
// for it. What an app created for a key it may see, stop and delete without a
// grant and without the account service: that only ends spending. An app that the
// broker does not name any more may do nothing.
func (b *Broker) payerAndOrder(w http.ResponseWriter, r *http.Request, start bool, action string) (*userContext, *Order, []byte, bool) {
	caller, m, ok := b.whoSignedForItself(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	ctx, id := r.Context(), r.PathValue("id")
	var stops map[string]int64
	if start {
		var err error // read first: who pays can take seconds to say
		if stops, err = b.Store.StopPresses(ctx, id); err != nil {
			internalError().write(w)
			return nil, nil, nil, false
		}
	}
	order, err := b.Store.FindOrderByOrderer(ctx, caller, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		internalError().write(w)
		return nil, nil, nil, false
	}
	var uc *userContext
	var refused *userRefusal
	switch {
	case err != nil:
		order = nil
		uc = &userContext{address: caller}
		uc.key, uc.asked, refused = b.payingKeyFor(ctx, caller, action)
		if refused != nil && refused.code == "unknown_key" {
			refused = b.unknownKeyOrGrantee(ctx, caller, refused)
		}
	case order.State != OrderOpen:
		b.answerGone(w, r, id, order.AccountID)
		return nil, nil, nil, false
	case !slices.Contains(b.granteeApps, order.OrderedByApp):
		refused = granteeNotAllowed()
	case start:
		uc, refused = b.payerByGrant(ctx, caller, order.ForKey, "start", order)
	default:
		uc = &userContext{address: order.KeyAddress, orderer: caller, granteeApp: order.OrderedByApp, forKey: order.ForKey,
			key: Key{AccountID: order.AccountID, PrincipalID: order.PrincipalID, KeyID: order.KeyID}}
	}
	if refused != nil {
		refused.write(w)
		return nil, nil, nil, false
	}
	uc.stops = stops
	body, ok := b.holdUserBody(w, r, m, userBodyLimit)
	if !ok {
		return nil, nil, nil, false
	}
	if order != nil {
		return uc, order, body, true
	}
	order, err = b.orderFor(ctx, uc, id, action)
	if errors.Is(err, ErrNotFound) {
		user, _ := b.lastUserOf(caller)
		b.answerGone(w, r, id, uc.key.AccountID, user.AccountID)
		return nil, nil, nil, false
	}
	if err != nil {
		orderNotRead(err).write(w)
		return nil, nil, nil, false
	}
	return uc, order, body, true
}

func orderNotRead(err error) *userRefusal {
	if errors.Is(err, errUserNotRead) {
		return &userRefusal{status: http.StatusServiceUnavailable, code: "account_unavailable"}
	}
	return internalError()
}

// unknownKeyOrGrantee: to an app that somebody allowed, a sandbox it cannot
// find is gone; "unknown key" would tell it that something is wrong with itself.
func (b *Broker) unknownKeyOrGrantee(ctx context.Context, caller string, unknown *userRefusal) *userRefusal {
	known, err := b.Store.GranteeKnown(ctx, caller)
	if err != nil {
		return internalError()
	}
	if known {
		return &userRefusal{status: http.StatusNotFound, code: "not_found"}
	}
	return unknown
}

func (b *Broker) answerGone(w http.ResponseWriter, r *http.Request, id string, accounts ...string) {
	if r.Method == http.MethodDelete {
		b.answerPendingDelete(w, r.Context(), id, accounts...)
		return
	}
	writeUserError(w, http.StatusNotFound, "not_found", nil)
}

// The routes of the grants themselves keep the provider's words (its wallet
// route, docs/API_REFERENCE.md "Owner Grants").

func writeGrantJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(writeJSON(status, v))
}

func badGrant(w http.ResponseWriter, why string) {
	writeGrantJSON(w, http.StatusBadRequest, map[string]any{"error": why})
}

// grantRequests are the grants on their way into the store. One waits for the
// account service and the registry; a revocation and the next grant of the same
// key do not, and what came later is what the key wants.
type grantRequests struct {
	mu   sync.Mutex
	open []*grantRequest // as they came in
}

type grantRequest struct {
	owner, grantee string
	overtaken      bool
}

var errOvertaken = errors.New("acctbroker: the key has taken back or replaced this grant since it came in")

func (g *grantRequests) enter(owner, grantee string) *grantRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	request := &grantRequest{owner: owner, grantee: grantee}
	g.open = append(g.open, request)
	return request
}

func (g *grantRequests) leave(request *grantRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = slices.DeleteFunc(g.open, func(r *grantRequest) bool { return r == request })
}

// store writes the grant of a request unless something later has been decided for
// its key and app. The older requests for the two are overtaken by it.
func (g *grantRequests) store(request *grantRequest, write func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if request.overtaken {
		return errOvertaken
	}
	if err := write(); err != nil {
		return err
	}
	g.overtake(request.owner, request.grantee, request)
	return nil
}

// revoke takes a grant back, and every request for it that is on its way.
func (g *grantRequests) revoke(owner, grantee string, write func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := write(); err != nil {
		return err
	}
	g.overtake(owner, grantee, nil)
	return nil
}

func (g *grantRequests) overtake(owner, grantee string, until *grantRequest) {
	for _, r := range g.open {
		if r == until {
			return
		}
		if r.owner == owner && r.grantee == grantee {
			r.overtaken = true
		}
	}
}

func (b *Broker) serveGrantCreate(w http.ResponseWriter, r *http.Request) {
	addr, m, err := b.readWallet(r)
	if err != nil {
		notSigned(err).write(w)
		return
	}
	owner := strings.ToLower(addr.Hex())
	// It takes its turn before it waits for anything, its own nonce included.
	request := b.grantRequests.enter(owner, lowerAddress(m.ResourceID))
	defer b.grantRequests.leave(request)
	if err := b.useNonce(r.Context(), m); err != nil {
		notSigned(err).write(w)
		return
	}
	if !forItself(w, r) {
		return
	}
	key, _, refused := b.payingKeyFor(r.Context(), owner, "grant")
	if refused != nil {
		refused.write(w)
		return
	}
	body, ok := b.holdUserBody(w, r, &m, grantBodyLimit)
	if !ok {
		return
	}
	now := b.Now().Unix()
	wanted, err := parseGrantBody(body, now)
	if err != nil {
		badGrant(w, err.Error())
		return
	}
	if shown, err := parseGrantBody(m.Payload, now); err != nil || !slices.Equal(shown.Actions, wanted.Actions) || shown.ValidUntil != wanted.ValidUntil {
		badField("payload").write(w)
		return
	}
	if !common.IsHexAddress(m.ResourceID) {
		badGrant(w, "grantee must be an address")
		return
	}
	grantee := lowerAddress(m.ResourceID)
	if common.HexToAddress(grantee) == (common.Address{}) {
		badGrant(w, "grantee must not be the zero address")
		return
	}
	if grantee == owner {
		badGrant(w, "grantee must not be the signer")
		return
	}
	appID, refused := b.appThatMayBeAllowed(r.Context(), grantee)
	if refused != nil {
		refused.write(w)
		return
	}
	grant := Grant{Owner: owner, Grantee: grantee, AppID: appID, Actions: wanted.Actions, ValidUntil: wanted.ValidUntil, CreatedAt: now, KeyID: key.KeyID}
	err = b.grantRequests.store(request, func() error { return b.Store.PutGrant(r.Context(), grant) })
	if errors.Is(err, errOvertaken) {
		writeUserError(w, http.StatusConflict, "superseded", nil)
		return
	}
	if err != nil {
		zap.L().Error("could not store a grant", zap.String("owner", owner), zap.String("app", appID), zap.Error(err))
		internalError().write(w)
		return
	}
	writeGrantJSON(w, http.StatusOK, grant)
}

// appThatMayBeAllowed is which of the named apps signs with this address now.
// All are asked at once, so that one that hangs holds up nobody else's grant.
func (b *Broker) appThatMayBeAllowed(ctx context.Context, grantee string) (string, *userRefusal) {
	type answer struct {
		appID string
		app   *resolvedApp
		err   error
	}
	answers := make(chan answer, len(b.granteeApps))
	for _, appID := range b.granteeApps {
		go func() {
			app, err := b.resolveApp(ctx, appID)
			answers <- answer{appID, app, err}
		}()
	}
	unanswered := false
	for range b.granteeApps {
		a := <-answers
		switch {
		case a.err != nil:
			unanswered = unanswered || !errors.Is(a.err, ErrAppNotVerified)
		case strings.EqualFold(a.app.signer.Hex(), grantee):
			return a.appID, nil
		}
	}
	if unanswered {
		return "", &userRefusal{status: http.StatusServiceUnavailable, code: "registry_unavailable"}
	}
	return "", granteeNotAllowed()
}

// signedWithoutBody is for the routes that need the signature only: neither a
// suspended key nor an account service that does not answer keeps anybody from
// taking a grant back.
func (b *Broker) signedWithoutBody(w http.ResponseWriter, r *http.Request) (string, *walletMessage, bool) {
	caller, m, ok := b.whoSignedForItself(w, r)
	if !ok {
		return "", nil, false
	}
	if !noBodyPromised(w, m) {
		return "", nil, false
	}
	return caller, m, true
}

// noBodyPromised: a request without a body signs the hash of nothing. Whoever signs
// another one is refused before a byte is read.
func noBodyPromised(w http.ResponseWriter, m *walletMessage) bool {
	if walletBodyMatches(*m, nil) {
		return true
	}
	writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
	return false
}

func (b *Broker) serveGrantList(w http.ResponseWriter, r *http.Request) {
	owner, _, ok := b.signedWithoutBody(w, r)
	if !ok {
		return
	}
	all, err := b.Store.GrantsOfOwner(r.Context(), owner)
	if err != nil {
		internalError().write(w)
		return
	}
	type listed struct {
		Grant
		InForce bool `json:"in_force"`
	}
	now, live := b.Now().Unix(), []listed{}
	inForce, err := b.grantsInForce(r.Context(), owner, all)
	if err != nil {
		internalError().write(w)
		return
	}
	for _, g := range all {
		if !g.Ended(now) {
			live = append(live, listed{g, inForce(g)})
		}
	}
	writeGrantJSON(w, http.StatusOK, map[string]any{"grants": live})
}

// grantsInForce says which grants of an owner count now: those given for the key
// that pays for the owner now. All do while that cannot be asked, and while
// nobody pays: then the grant is not what is missing.
func (b *Broker) grantsInForce(ctx context.Context, owner string, grants []Grant) (func(Grant) bool, error) {
	all := func(Grant) bool { return true }
	if len(grants) == 0 {
		return all, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lastKeyWaitLimit)
	defer cancel()
	key, _, err := b.readKeyUsability(ctx, owner, true)
	if errors.Is(err, errKeyMarkUnwritten) {
		return nil, err
	}
	if err != nil || !keyUsableNow(key, b.Now().Unix()) {
		return all, nil
	}
	return func(g Grant) bool { return g.HoldsFor(key.KeyID) }, nil
}

func (b *Broker) serveGrantRevoke(w http.ResponseWriter, r *http.Request) {
	owner, m, ok := b.signedWithoutBody(w, r)
	if !ok {
		return
	}
	grantee := r.PathValue("grantee")
	if m.ResourceID != grantee {
		writeUserError(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	if !common.IsHexAddress(grantee) {
		badGrant(w, "grantee must be an address")
		return
	}
	revoked := false
	err := b.grantRequests.revoke(owner, lowerAddress(grantee), func() (err error) {
		revoked, err = b.Store.DeleteGrant(r.Context(), owner, lowerAddress(grantee))
		return err
	})
	if err != nil {
		internalError().write(w)
		return
	}
	writeGrantJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (b *Broker) serveGrantLookup(w http.ResponseWriter, r *http.Request) {
	caller, _, ok := b.signedWithoutBody(w, r)
	if !ok {
		return
	}
	none := func() { writeGrantJSON(w, http.StatusNotFound, map[string]any{"error": "no grant"}) }
	if !common.IsHexAddress(r.PathValue("owner")) || !common.IsHexAddress(r.PathValue("grantee")) {
		none()
		return
	}
	owner, grantee := lowerAddress(r.PathValue("owner")), lowerAddress(r.PathValue("grantee"))
	if caller != owner && caller != grantee {
		none()
		return
	}
	g, err := b.Store.GetGrant(r.Context(), owner, grantee)
	if err != nil {
		internalError().write(w)
		return
	}
	if g == nil || g.Ended(b.Now().Unix()) {
		none()
		return
	}
	// One that is not in force is none: whoever asks has to know whether to ask the owner for another.
	inForce, err := b.grantsInForce(r.Context(), owner, []Grant{*g})
	if err != nil {
		internalError().write(w)
		return
	}
	if !inForce(*g) {
		none()
		return
	}
	writeGrantJSON(w, http.StatusOK, g)
}
