package chain

import (
	"context"
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// endpoint speaks for a made-up chain and answers a query for logs for at most
// span blocks, like a public endpoint.
type endpoint struct {
	born, latest uint64
	began        uint64 // time of block 0
	blockMs      uint64
	span         uint64
	noOldStates  bool
	brokenAt     uint64 // a query for logs that covers this block fails
	logs         []types.Log

	mu      sync.Mutex
	headers int
	refused int
	ranges  [][2]uint64
}

func (e *endpoint) timeOf(block uint64) uint64 { return e.began + block*e.blockMs/1000 }

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var call struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&call) //nolint:errcheck
	block := func(s string) uint64 {
		if s == "latest" {
			return e.latest
		}
		return hexutil.MustDecodeUint64(s)
	}
	number := func(raw json.RawMessage) uint64 {
		var s string
		json.Unmarshal(raw, &s) //nolint:errcheck
		return block(s)
	}
	var result any
	refusal := ""
	switch call.Method {
	case "eth_blockNumber":
		result = hexutil.EncodeUint64(e.latest)
	case "eth_getBlockByNumber":
		n := number(call.Params[0])
		e.mu.Lock()
		e.headers++
		e.mu.Unlock()
		result = &types.Header{Number: new(big.Int).SetUint64(n), Time: e.timeOf(n), Difficulty: new(big.Int)}
	case "eth_getCode":
		switch n := number(call.Params[1]); {
		case e.noOldStates && n < e.latest:
			refusal = "missing trie node"
		case n < e.born:
			result = "0x"
		default:
			result = "0x6080"
		}
	case "eth_getLogs":
		var q struct {
			FromBlock, ToBlock string
			Topics             [][]common.Hash
		}
		if err := json.Unmarshal(call.Params[0], &q); err != nil {
			refusal = err.Error()
			break
		}
		from, to := block(q.FromBlock), block(q.ToBlock)
		if to > e.latest {
			refusal = "block range extends beyond current head block"
			break
		}
		if to-from >= e.span {
			refusal = "query exceeds max block range"
			break
		}
		if e.brokenAt != 0 && from <= e.brokenAt && e.brokenAt <= to {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		e.mu.Lock()
		e.ranges = append(e.ranges, [2]uint64{from, to})
		e.mu.Unlock()
		found := []types.Log{}
		for _, l := range e.logs {
			if l.BlockNumber >= from && l.BlockNumber <= to && slices.Contains(q.Topics[0], l.Topics[0]) {
				found = append(found, l)
			}
		}
		result = found
	}
	answer := map[string]any{"jsonrpc": "2.0", "id": call.ID}
	if refusal != "" {
		e.mu.Lock()
		e.refused++
		e.mu.Unlock()
		answer["error"] = map[string]any{"code": -32000, "message": refusal}
	} else {
		answer["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer) //nolint:errcheck
}

var logsContract = common.HexToAddress("0x650C16a491ad52dB6b7f3053bCaD650cb43d2206")

func eventLog(t *testing.T, name string, block uint64, indexed []common.Address, values ...any) types.Log {
	t.Helper()
	parsed, err := SandboxServingMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	event := parsed.Events[name]
	data, err := event.Inputs.NonIndexed().Pack(values...)
	if err != nil {
		t.Fatal(err)
	}
	topics := []common.Hash{event.ID}
	for _, a := range indexed {
		topics = append(topics, common.BytesToHash(a.Bytes()))
	}
	return types.Log{Address: logsContract, Topics: topics, Data: data, BlockNumber: block, TxHash: common.BigToHash(new(big.Int).SetUint64(block))}
}

func clientOfEndpoint(t *testing.T, e *endpoint) *Client {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	eth, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eth.Close)
	contract, err := NewSandboxServing(logsContract, eth)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{eth: eth, contract: contract, contractAddr: logsContract}
}

func TestTheSettlementsOfAWeek(t *testing.T) {
	user, provider := common.HexToAddress("0x01"), common.HexToAddress("0x02")
	const latest, blockMs = 9_000_000, 700
	began := uint64(time.Now().Unix()) - latest*blockMs/1000
	since := began + (latest*blockMs)/1000 - 7*24*3600
	for name, span := range map[string]uint64{"0G's limit": 100_000, "a tighter one": 7_000} {
		t.Run(name, func(t *testing.T) {
			e := &endpoint{born: 1, latest: latest, began: began, blockMs: blockMs, span: span}
			first := uint64(sort.Search(latest, func(n int) bool { return e.timeOf(uint64(n)) >= since }))
			blocks := []uint64{first - 1, first, first + 49_999, first + 99_999, first + 100_000, first + 333_333, latest - 1, latest}
			for i, b := range blocks {
				e.logs = append(e.logs, eventLog(t, "VoucherSettled", b, []common.Address{user, provider}, big.NewInt(int64(i)), [32]byte{}, big.NewInt(int64(100+i)), uint8(StatusSuccess)))
			}
			c := clientOfEndpoint(t, e)
			got, total, head, err := c.GetVoucherEvents(context.Background(), since, 0, 4)
			if err != nil || total != len(blocks)-1 || head != latest || len(got) != 4 {
				t.Fatalf("%d events on the page, %d in all, head %d, %v", len(got), total, head, err)
			}
			rest, _, _, err := c.GetVoucherEvents(context.Background(), since, 1, 4)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, rest...)
			for i, ev := range got {
				want := blocks[len(blocks)-1-i]
				if ev.Block != want || ev.Timestamp != e.timeOf(want) || ev.Nonce.Int64() != int64(100+len(blocks)-1-i) || ev.User != user {
					t.Fatalf("event %d: %+v, want the one of block %d", i, ev, want)
				}
			}
			if len(got) != len(blocks)-1 {
				t.Fatalf("%d events on both pages", len(got))
			}
			for _, page := range []int{2, math.MaxInt} {
				if none, total, _, err := c.GetVoucherEvents(context.Background(), since, page, 4); err != nil || total != len(got) || len(none) != 0 {
					t.Fatalf("page %d: %d of %d events, %v", page, len(none), total, err)
				}
			}
			if span == 100_000 && e.refused != 0 {
				t.Fatalf("%d questions for more blocks than the public endpoints answer", e.refused)
			}
			if e.headers > 90 {
				t.Fatalf("%d blocks read for the times of %d events", e.headers, len(got))
			}
		})
	}
}

func TestAPieceThatFailsIsNoShorterAnswer(t *testing.T) {
	e := &endpoint{born: 1, latest: 2_000_000, began: uint64(time.Now().Unix()) - 2_000_000, blockMs: 1000, span: 100_000, brokenAt: 1_700_000}
	e.logs = append(e.logs, eventLog(t, "VoucherSettled", 1_990_000, []common.Address{{1}, {2}}, big.NewInt(1), [32]byte{}, big.NewInt(1), uint8(StatusSuccess)))
	got, total, _, err := clientOfEndpoint(t, e).GetVoucherEvents(context.Background(), e.timeOf(1_500_000), 0, 50)
	if err == nil || total != 0 || len(got) != 0 {
		t.Fatalf("%d of %d events and %v from an endpoint that did not answer for all blocks", len(got), total, err)
	}
	// An endpoint of its own: requests of the first call may still be on their way to the broken one.
	whole := &endpoint{born: e.born, latest: e.latest, began: e.began, blockMs: e.blockMs, span: e.span, logs: e.logs}
	if _, total, _, err = clientOfEndpoint(t, whole).GetVoucherEvents(context.Background(), whole.timeOf(1_500_000), 0, 50); err != nil || total != 1 {
		t.Fatalf("%d events, %v", total, err)
	}
}

func TestProvidersAreReadFromTheContractsFirstBlock(t *testing.T) {
	one, two := common.HexToAddress("0x11"), common.HexToAddress("0x22")
	for name, noOldStates := range map[string]bool{"found by its code": false, "an endpoint without old states": true} {
		t.Run(name, func(t *testing.T) {
			e := &endpoint{born: 1_234_567, latest: 2_000_000, blockMs: 1000, span: 100_000, noOldStates: noOldStates}
			e.logs = []types.Log{
				eventLog(t, "ServiceUpdated", e.born, []common.Address{one}, "app-1", "https://one.example"),
				eventLog(t, "ServiceUpdated", 1_999_999, []common.Address{two}, "app-2", "https://two.example"),
			}
			c := clientOfEndpoint(t, e)
			events, head, err := c.GetServiceUpdatedEvents(context.Background(), 0)
			if err != nil || head != e.latest || len(events) != 2 || events[0].Provider != one || events[0].AppId != "app-1" ||
				events[1].Provider != two || events[1].URL != "https://two.example" || events[1].Block != 1_999_999 {
				t.Fatalf("%+v, head %d, %v", events, head, err)
			}
			from := e.latest
			for _, r := range e.ranges {
				from = min(from, r[0])
			}
			if want := map[bool]uint64{false: e.born, true: 1}[noOldStates]; from != want {
				t.Fatalf("read from block %d, want %d", from, want)
			}
			e.ranges = nil
			if events, _, err = c.GetServiceUpdatedEvents(context.Background(), 1_999_000); err != nil || len(events) != 1 || len(e.ranges) != 1 || e.ranges[0][0] != 1_999_000 {
				t.Fatalf("%+v from %v, %v", events, e.ranges, err)
			}
			if events, _, err = c.GetServiceUpdatedEvents(context.Background(), e.latest+1); err != nil || len(events) != 0 {
				t.Fatalf("%+v, %v from a block that is not there yet", events, err)
			}
		})
	}
}

func TestARefusalForAnotherReasonIsPassedOn(t *testing.T) {
	e := &endpoint{born: 1, latest: 5_000, blockMs: 1000, span: 0}
	if _, _, err := clientOfEndpoint(t, e).GetServiceUpdatedEvents(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "query exceeds") {
		t.Fatalf("an endpoint that answers for no range at all: %v", err)
	}
	if e.refused > 5 {
		t.Fatalf("asked %d times", e.refused)
	}
}
