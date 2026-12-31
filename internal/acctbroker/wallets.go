package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
)

// ErrWalletsNotAnswered: the account service does not tell this broker who signs in with a wallet. It is no word about
// the wallet.
var ErrWalletsNotAnswered = errors.New("acctbroker: the account service does not say who signs in with a wallet")

// walletAccounts is asked who signs in with a wallet: whoever does pays from their own account without having registered
// the wallet as a key.
type walletAccounts interface {
	LookupWallet(ctx context.Context, address string) (Key, error)
}

const (
	walletKeyPrefix        = "wallet:"
	walletsUnansweredEvery = time.Hour
)

// WalletKeyID stands where a key's id would for a wallet that somebody signs in with; the account service has no id for
// it. The account is part of it: a wallet that one user gave up can come back as another's.
func WalletKeyID(accountID, address string) string {
	return walletKeyPrefix + accountID + ":" + strings.ToLower(address)
}

func IsWalletKeyID(keyID string) bool { return strings.HasPrefix(keyID, walletKeyPrefix) }

// walletOf is the address in the id of a wallet that is no key.
func walletOf(keyID string) string { return keyID[strings.LastIndexByte(keyID, ':')+1:] }

// RegisteredKeyID is the id the account service has for a key, empty for a wallet that is none.
func RegisteredKeyID(keyID string) string {
	if IsWalletKeyID(keyID) {
		return ""
	}
	return keyID
}

// lookUpSigner answers who pays for what a wallet signs: the key registered at its address while that key may be used
// for sandboxes, otherwise whoever signs in with the wallet, and when nobody does what is known of the key. How long
// it waits for either answer depends on whether the request could go by the last ones.
func (b *Broker) lookUpSigner(ctx context.Context, address string, mayGoByStored bool, begun int64) (Key, error) {
	forKey, cancel := context.WithTimeout(ctx, b.keyLookupLimitFor(address, mayGoByStored))
	defer cancel()
	key, err := b.lookUpKey(forKey, address)
	if err == nil && keyUsableNow(key, begun) {
		return key, nil
	}
	if key.KeyID != "" {
		// The reports of its sandboxes look here, and hear that it pays no longer though the last answers do not.
		err = errors.Join(err, b.storeNewKeyState(ctx, key, begun))
	}
	if err != nil && !errors.Is(err, ErrKeyUnknown) {
		return key, err
	}
	forWallet, cancelWallet := context.WithTimeout(ctx, b.keyLookupLimitFor(address, mayGoByStored))
	defer cancelWallet()
	user, walletErr := b.lookUpWallet(forWallet, address, false)
	switch {
	case errors.Is(walletErr, ErrKeyUnknown):
		return key, err
	case errors.Is(walletErr, ErrWalletsNotAnswered) && !b.walletsWereAnswered():
		return key, err
	}
	return user, walletErr
}

// lookUpKey asks for the key registered at an address. Whoever asks takes the answer in, and goes by the answer to a
// later call when that one has come in before. That the key pays no longer is an error while it cannot be written down.
func (b *Broker) lookUpKey(ctx context.Context, address string) (Key, error) {
	call, begun := b.accountCalls.Add(1), b.Now().Unix()
	key, err := b.Accounts.LookupKey(ctx, address)
	if err != nil && !errors.Is(err, ErrKeyUnknown) {
		return key, err
	}
	later, unwritten := b.hear(strings.ToLower(address), key, call, begun, false)
	switch {
	case later != nil:
		return later.answer()
	case unwritten != nil && !keyUsableNow(key, begun):
		return key, fmt.Errorf("%w: %v", errKeyMarkUnwritten, unwritten)
	}
	return key, err
}

// lookUpWallet asks who signs in with a wallet, in the same way. That it could not be written down is an error: those
// who paid for the wallet's sandboxes before would go on doing so. write: though nothing is new.
func (b *Broker) lookUpWallet(ctx context.Context, address string, write bool) (Key, error) {
	wallets, ok := b.Accounts.(walletAccounts)
	if !ok {
		return Key{}, ErrWalletsNotAnswered
	}
	call, begun := b.accountCalls.Add(1), b.Now().Unix()
	user, err := wallets.LookupWallet(ctx, address)
	if errors.Is(err, ErrWalletsNotAnswered) {
		now := b.Now().Unix()
		if told := b.walletsTold.Load(); now-told >= int64(walletsUnansweredEvery/time.Second) && b.walletsTold.CompareAndSwap(told, now) {
			zap.L().Warn("only wallets registered as keys can pay: the account service does not say who signs in with a wallet", zap.Error(err))
		}
	}
	if err != nil && !errors.Is(err, ErrKeyUnknown) {
		return user, err
	}
	b.walletsAnswered.Store(true)
	if !b.walletsAnsweredKept.Load() && b.rememberWalletsAnswered() {
		b.walletsAnsweredKept.Store(true)
	}
	later, unwritten := b.hear(walletRow(address), user, call, begun, write)
	switch {
	case unwritten != nil:
		return user, fmt.Errorf("%w: %v", errKeyMarkUnwritten, unwritten)
	case later != nil:
		return later.answer()
	}
	return user, err
}

func (h *heardKey) answer() (Key, error) {
	if h.KeyID == "" {
		return Key{Cursor: h.cursor}, fmt.Errorf("%w: a later answer says so", ErrKeyUnknown)
	}
	key := h.key()
	key.Cursor = h.cursor
	return key, nil
}

// orderFor finds a sandbox for a request that names it: among those of the account that pays for what the wallet signs
// now, and otherwise among those that this wallet ordered from its user's own account before a key was registered at
// its address. Those stay with the account they were ordered from, and the request goes on in its name.
func (b *Broker) orderFor(ctx context.Context, uc *userContext, id, action string) (*Order, error) {
	order, err := b.findOrderForAccount(ctx, uc.key.AccountID, id)
	if !errors.Is(err, ErrNotFound) {
		return order, err
	}
	begun := b.Now().Unix()
	orders, user, err := b.ordersOfItsUser(ctx, uc, actionMayGoByStored(action), func(o Order) bool { return o.SandboxID == id })
	if err != nil {
		return nil, err
	}
	if len(orders) == 0 {
		return nil, ErrNotFound
	}
	uc.key, uc.asked = user, begun
	return &orders[0], nil
}

// ordersOfItsUser are the open orders that a wallet, which is a key of another account by now, made from the account of
// whoever signs in with it, while that is still the same user. When that cannot be asked, a request that only shows or
// ends them goes by the last answer, for as long as every other payer's does. Nobody is asked when it made none that
// are wanted.
func (b *Broker) ordersOfItsUser(ctx context.Context, uc *userContext, mayGoByStored bool, wanted func(Order) bool) ([]Order, Key, error) {
	if IsWalletKeyID(uc.key.KeyID) {
		return nil, Key{}, nil
	}
	orders, err := b.Store.OpenOrdersOfWallet(ctx, uc.address)
	orders = slices.DeleteFunc(orders, func(o Order) bool { return o.AccountID == uc.key.AccountID || !wanted(o) })
	if err != nil || len(orders) == 0 {
		return nil, Key{}, err
	}
	limit := keyLookupLimit
	if mayGoByStored {
		limit = lastKeyWaitLimit
	}
	lookup, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	user, err := b.lookUpWallet(lookup, uc.address, false)
	switch last, known := b.lastUserOf(uc.address); {
	case err == nil, errors.Is(err, ErrKeyUnknown):
	case errors.Is(err, errKeyMarkUnwritten):
		return nil, Key{}, err
	case mayGoByStored && known:
		user = last.key()
	default:
		return nil, Key{}, fmt.Errorf("%w: %w", errUserNotRead, err)
	}
	return slices.DeleteFunc(orders, func(o Order) bool { return o.KeyID != user.KeyID }), user, nil
}

// errUserNotRead: the account service did not say who signs in with the wallet now.
var errUserNotRead = errors.New("acctbroker: who signs in with the wallet could not be read")
