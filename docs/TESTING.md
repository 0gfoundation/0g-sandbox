# Testing Guide

> 中文版：[TESTING.zh.md](TESTING.zh.md)

---

## Overview

| Level | Command | Needs | Duration |
|---|---|---|---|
| All Go tests | `go test ./...` | nothing | 4–6 min, half of it `internal/acctbroker` |
| … against the real contracts | `go test ./internal/chain/...` | nothing | a few seconds |
| … the deposit way in one process | `go test ./cmd/billing/ -run TestComponent` | nothing | about 10 s |
| … the account way in one process | `go test ./internal/acctbroker/e2e` | nothing | about 1 min |
| Solidity tests | `make test-contracts` | Docker, forge-std | seconds |
| The account way with the real images | `go run ./test/prodmode/drive -build` | Docker | long, builds both images |

`go test ./...` contains the three rows below it. It uses httptest, miniredis
and a simulated chain, and reaches no other machine. Three tests of
`internal/daytona` talk to a real Daytona and are skipped when there is none
([below](#a-real-daytona)).

---

## Go tests by package

| Package | What is tested |
|---|---|
| `internal/auth` | EIP-191 wallet signatures: expiry, nonce replay, binding to provider, request and body |
| `internal/appauth`, `internal/appcode` | requests signed by a tapp app; which code an app runs, read from the scan |
| `internal/billing` | sessions, vouchers per period, reservations, nonces, the periodic generator |
| `internal/chain` | the client against the real contracts ([below](#the-real-contracts)); reading events from endpoints that limit the block range |
| `internal/settler` | settlement statuses, transactions in flight, held debt, stop orders, dead letters |
| `internal/voucher` | EIP-712 signing, usage hash, queue |
| `internal/proxy` | the provider's routes: ownership, admission by balance, ports, sealing, the account route; known-answer vectors shared with the attestor and the sealed runtime (`testdata/*-v3.json`) |
| `internal/acctusage` | usage of account sandboxes: samples, minutes, reports to the broker, stops |
| `internal/acctbroker` | the account broker: orders, routing, prices, charges, grants, admission; `accounthttp` and `accountfake` are its two account services |
| `internal/broker` | the older deposit broker |
| `internal/daytona`, `internal/registry` | the clients of Daytona and of the internal registry |
| `internal/config`, `internal/tee`, `internal/alert`, `internal/notice`, `internal/usage` | start-up checks, keys, alerts, notices to sandbox owners, disk usage |
| `cmd/…` | the servers' wiring, the command line tools |
| `docker/…`, `docs` | the example settings, the registry's clean-up; the documents name only commands and flags that exist |

---

## The real contracts

`internal/chain/simchain` starts go-ethereum's simulated chain behind an HTTP
endpoint and deploys SandboxServing and TappRegistry, both behind their beacon
proxies: an app with one node, its service registered with prices. A test gets
the provider's own `chain.Client` and wallets with money:

```go
c := simchain.New(t)
user := c.Wallet()
c.Deposit(user, 1_000_000)
c.Acknowledge(user)
onchain := c.Client() // the provider's client, connected over HTTP
```

The compiled code lies beside it. After a change in `contracts/src` run
`make build-contracts`, which writes it anew; a test fails until then.

| Test | What has to hold |
|---|---|
| `TestTheContractJudgesEveryVoucherByItself` | one transaction with paid, repeated, unpaid, unacknowledged, forged and altered vouchers: each gets its own status, and balances, nonces, earnings and history agree |
| `TestANewPriceWaitsForTheUsersWord` | after a price change nothing is settled until the user has acknowledged again |
| `TestAKMSProviderIsBoundByAWordOfANode` | a KMS provider registers with the endorsement of an active node, and settles |

---

## Component tests

`cmd/billing/integration_test.go` puts the provider together as `main` does:
wallet signatures, proxy, billing, settler, stop handler and generator, on the
simulated chain above. Daytona is made up, Redis is miniredis.

| Test | Scenario |
|---|---|
| `TestComponent_HappyPath` | create, stop, start, delete: the create fee and the period that begins with the create and with the start are taken on chain, to the neuron |
| `TestComponent_InsufficientBalance` | the deposit covers three periods: the sandbox is archived when the fourth cannot be paid, and does not start again |
| `TestComponent_CreateRefused` | without the acknowledgement or without enough money: 402, and Daytona is not asked |
| `TestComponent_OwnershipFiltering` | owner label, filtered lists, 403 on another wallet's sandbox |
| `TestComponent_BrokerHearsOfCreateAndDelete`, `…BrokerTopUpOnStart` | what the provider tells the deposit broker |

---

## The account way

`internal/acctbroker/e2e` runs broker and provider in one process, in mock mode,
over real HTTP. [`test/prodmode`](../test/prodmode/README.md) runs the two images
in production mode, without `MOCK_TEE`, around stand-ins for tapp, the scan and
the chain.

---

## Solidity tests

`contracts/src/SandboxServing.t.sol`. forge-std is not in this repository; fetch
it once:

```bash
git clone --depth 1 https://github.com/foundry-rs/forge-std contracts/lib/forge-std
make test-contracts
```

---

## A real Daytona

Skipped when `GET /api/health` does not answer:

```bash
DAYTONA_API_URL=http://localhost:3000 \
DAYTONA_ADMIN_KEY=daytona_admin_key \
go test ./internal/daytona/... -v -run TestIntegration
```

## A running provider

To check a deployment as a whole, use it as a customer does: [CLI.md](CLI.md)
goes from the deposit to a stopped sandbox, and `balance` shows what was charged.

---

## The sealdebug build

The build tag changes what a sealed sandbox lets through, so its tests run apart:

```bash
go test -tags sealdebug ./internal/proxy/
```
