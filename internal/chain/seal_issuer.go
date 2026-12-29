package chain

import (
	"context"
	"fmt"
	"math/big"
	"time"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/sync/errgroup"
)

const sealIssuerTimeout = 5 * time.Second

// GetSealedAppInstance authenticates this KMS provider for a newly issued
// sealed attestation. Every contract read uses one block; no node-key or
// pre-KMS-contract fallback is permitted. registeredAt retains the registry's
// existing timestamp semantics rather than introducing a new generation ID.
func (c *Client) GetSealedAppInstance(ctx context.Context, appID string) (uint64, error) {
	if !c.kmsProvider {
		return 0, fmt.Errorf("sealed attestations require a KMS app signer")
	}
	if c.chainID == nil || c.chainID.Sign() <= 0 || !c.chainID.IsUint64() || c.tappAddr == (common.Address{}) {
		return 0, fmt.Errorf("invalid sealed issuer chain scope")
	}
	if len(appID) == 0 || len(appID) > 256 || !utf8.ValidString(appID) {
		return 0, fmt.Errorf("sealed issuer app_id must be 1..256 UTF-8 bytes")
	}
	ctx, cancel := context.WithTimeout(ctx, sealIssuerTimeout)
	defer cancel()
	var rpcChainID *big.Int
	var header *types.Header
	first, firstCtx := errgroup.WithContext(ctx)
	first.Go(func() (err error) {
		if rpcChainID, err = c.eth.ChainID(firstCtx); err != nil {
			return fmt.Errorf("sealed issuer chain ID: %w", err)
		}
		return nil
	})
	first.Go(func() (err error) {
		if header, err = c.eth.HeaderByNumber(firstCtx, nil); err != nil {
			return fmt.Errorf("sealed issuer block: %w", err)
		}
		return nil
	})
	if err := first.Wait(); err != nil {
		return 0, err
	}
	if rpcChainID.Cmp(c.chainID) != 0 {
		return 0, fmt.Errorf("sealed issuer RPC chain ID differs from configured chain")
	}
	var (
		registry common.Address
		info     TappRegistryAppInfo
		appOf    string
		epoch    *big.Int
		appHash  [32]byte
		active   bool
	)
	reads, readCtx := errgroup.WithContext(ctx)
	read := func(what string, call func(*bind.CallOpts) error) {
		reads.Go(func() error {
			if err := call(&bind.CallOpts{Context: readCtx, BlockNumber: new(big.Int).Set(header.Number)}); err != nil {
				return fmt.Errorf("sealed issuer %s: %w", what, err)
			}
			return nil
		})
	}
	read("registry", func(o *bind.CallOpts) (err error) {
		registry, err = c.contract.TappRegistry(o)
		return err
	})
	read("app instance", func(o *bind.CallOpts) (err error) {
		info, err = c.tapp.GetAppInfo(o, appID)
		return err
	})
	read("service", func(o *bind.CallOpts) error {
		service, err := c.contract.Services(o, c.providerAddr)
		appOf = service.AppId
		return err
	})
	read("KMS binding", func(o *bind.CallOpts) error {
		binding, err := c.contract.KmsBindings(o, c.providerAddr)
		epoch, appHash = binding.Epoch, binding.AppIdHash
		return err
	})
	read("active provider", func(o *bind.CallOpts) (err error) {
		active, err = c.contract.IsActiveProvider(o, c.providerAddr)
		return err
	})
	if err := reads.Wait(); err != nil {
		return 0, err
	}
	switch {
	case registry != c.tappAddr:
		return 0, fmt.Errorf("sealed issuer contract registry differs from configured registry")
	case info.Owner == (common.Address{}) || info.RegisteredAt == nil || info.RegisteredAt.Sign() <= 0 || !info.RegisteredAt.IsUint64():
		return 0, fmt.Errorf("sealed issuer app has no valid current registration")
	case appOf != appID:
		return 0, fmt.Errorf("sealed issuer service app_id differs from configured app")
	case epoch == nil || epoch.Cmp(info.RegisteredAt) != 0 || appHash != crypto.Keccak256Hash([]byte(appID)):
		return 0, fmt.Errorf("sealed issuer KMS binding does not match current app instance")
	case !active:
		return 0, fmt.Errorf("sealed issuer provider is not active")
	}
	// Detect a reorg during the number-pinned reads. Do not silently retry with
	// independent latest calls, which could combine different app instances.
	current, err := c.eth.HeaderByNumber(ctx, header.Number)
	if err != nil {
		return 0, fmt.Errorf("sealed issuer block recheck: %w", err)
	}
	if current.Hash() != header.Hash() {
		return 0, fmt.Errorf("sealed issuer block changed during lookup")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return info.RegisteredAt.Uint64(), nil
}
