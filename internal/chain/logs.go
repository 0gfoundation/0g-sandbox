package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"
)

const (
	// logSpan is how many blocks one query for logs covers. The public
	// endpoints of 0G refuse more; one that allows less is asked in halves,
	// down to logSpanMin.
	logSpan    = 100_000
	logSpanMin = 1_000
	logsAtOnce = 8
)

var serviceUpdatedTopic = crypto.Keccak256Hash([]byte("ServiceUpdated(address,string,string)"))

// logsBetween reads the contract's logs of one kind in the blocks first to last,
// oldest first.
func logsBetween(ctx context.Context, eth *ethclient.Client, contract common.Address, topic common.Hash, first, last uint64) ([]types.Log, error) {
	if first > last {
		return nil, nil
	}
	parts := make([][]types.Log, (last-first)/logSpan+1)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(logsAtOnce)
	for i := range parts {
		from := first + uint64(i)*logSpan
		g.Go(func() (err error) {
			parts[i], err = logsOf(ctx, eth, contract, topic, from, min(from+logSpan-1, last))
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(parts...), nil
}

func logsOf(ctx context.Context, eth *ethclient.Client, contract common.Address, topic common.Hash, from, to uint64) ([]types.Log, error) {
	logs, err := eth.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: []common.Address{contract},
		Topics:    [][]common.Hash{{topic}},
	})
	var refused rpc.Error
	if err == nil || !errors.As(err, &refused) || to-from < logSpanMin {
		return logs, err
	}
	middle := from + (to-from)/2
	older, err := logsOf(ctx, eth, contract, topic, from, middle)
	if err != nil {
		return nil, err
	}
	newer, err := logsOf(ctx, eth, contract, topic, middle+1, to)
	if err != nil {
		return nil, err
	}
	return append(older, newer...), nil
}

// firstBlockOf is the block that made the contract, or 1 when the endpoint does
// not keep the states of old blocks.
func firstBlockOf(ctx context.Context, eth *ethclient.Client, contract common.Address, latest uint64) uint64 {
	first, there := uint64(1), latest
	for first < there {
		middle := first + (there-first)/2
		code, err := eth.CodeAt(ctx, contract, new(big.Int).SetUint64(middle))
		if err != nil {
			return 1
		}
		if len(code) > 0 {
			there = middle
		} else {
			first = middle + 1
		}
	}
	return first
}

// firstBlockSince is the oldest block that is not older than since (unix
// seconds), or the one after the latest when there is none. Blocks come at a
// steady pace, so a few looks are enough where a plain search takes 27.
func (c *Client) firstBlockSince(ctx context.Context, since, latest uint64) (uint64, error) {
	pace := c.getAvgBlockTime(ctx, latest)
	older, found, look := uint64(0), latest+1, latest
	for step := 1; older+1 < found; step++ {
		h, err := c.eth.HeaderByNumber(ctx, new(big.Int).SetUint64(look))
		if err != nil {
			return 0, fmt.Errorf("get block %d: %w", look, err)
		}
		apart := (float64(since) - float64(h.Time)) / pace
		if h.Time < since {
			older, apart = look, max(apart, 1)
		} else {
			found, apart = look, min(apart, -1)
		}
		next := float64(look) + apart
		if step%8 == 0 || next <= float64(older) || next >= float64(found) {
			look = older + (found-older)/2
		} else {
			look = uint64(next)
		}
		look = min(max(look, older+1), found-1)
	}
	return found, nil
}

// ProviderEvents reads who registered or changed a service at the settlement
// contract since the block from (0: since there is the contract), and the latest
// block it looked at.
func ProviderEvents(ctx context.Context, eth *ethclient.Client, contractAddr common.Address, from uint64) ([]ProviderEvent, uint64, error) {
	latest, err := eth.BlockNumber(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("get block number: %w", err)
	}
	if from == 0 {
		from = firstBlockOf(ctx, eth, contractAddr, latest)
	}
	logs, err := logsBetween(ctx, eth, contractAddr, serviceUpdatedTopic, from, latest)
	if err != nil {
		return nil, latest, fmt.Errorf("read ServiceUpdated: %w", err)
	}
	contract, err := NewSandboxServingFilterer(contractAddr, eth)
	if err != nil {
		return nil, latest, err
	}
	var events []ProviderEvent
	for _, l := range logs {
		e, err := contract.ParseServiceUpdated(l)
		if err != nil {
			return nil, latest, fmt.Errorf("read ServiceUpdated in block %d: %w", l.BlockNumber, err)
		}
		events = append(events, ProviderEvent{Provider: e.Provider, URL: e.Url, AppId: e.AppId, Block: l.BlockNumber, TxHash: l.TxHash.Hex()})
	}
	return events, latest, nil
}
