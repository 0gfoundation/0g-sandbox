# CLAUDE.md — 0G Sandbox

## What This Is

**0G Sandbox** provides private, isolated sandboxes for vibe coding, solving two problems
simultaneously:

1. **Isolation**: local environments aren't isolated enough for running untrusted or
   experimental code — each sandbox is a fully containerized Daytona workspace.
2. **Confidentiality**: remote servers are controlled by the host provider — the billing
   proxy and TEE signing key run inside a hardware TDX enclave managed by 0G Tapp, so
   the host cannot inspect workloads or forge billing vouchers. The provider never sees
   the user's code; sandbox workloads are opaque to the infrastructure operator.

The billing layer is a Go proxy server in front of Daytona that charges users in 0G tokens
via TEE-signed EIP-712 vouchers settled on-chain against a Solidity contract.

---

## Architecture

```
User ──► Billing Proxy (Go HTTP server)
              │
              ├── Auth       EIP-191 wallet signature → identifies caller
              ├── Proxy      forwards sandbox requests to Daytona, injects daytona-owner label
              ├── Billing    emits create-fee voucher on sandbox create; opens compute session
              ├── Generator  ticks every VoucherIntervalSec → emits compute vouchers
              ├── Settler    drains Redis queue, submits SettleFeesWithTEE tx on-chain
              └── StopHandler  calls Daytona stop on INSUFFICIENT_BALANCE, cleans Redis
                         │
              Daytona (sandbox runtime)

Solidity: BeaconProxy ──► UpgradeableBeacon ──► SandboxServing impl
          (stable addr)    (upgrade key)          (pure logic)
```

---

## Directory Structure

```
cmd/
  billing/    the provider's server
  acctbroker/ the account broker's server (docs/ACCOUNT_BROKER.md)
  deploy/     deploy beacon-proxy stack (3 steps: impl → beacon → proxy)
  upgrade/    upgrade via beacon.upgradeTo(newImpl)
  verify/     verify contracts on block explorer
  provider/   provider CLI (signed by the appId OWNER key): register (binds signer→appId), remove-service, rotate, status, withdraw, snapshot management
  user/       user CLI: create/stop/delete sandbox, exec, balance
  checkbal/   quick balance/nonce/earnings check for a private key
internal/
  acctbroker/ account broker: orders, routing, prices, charges, grants, admission
  acctusage/  provider side of the account route: usage per minute, reports, stops
  appauth/    requests signed by a tapp app
  appcode/    which code an app runs, read from the scan
  auth/       EIP-191 signature verification, nonce replay protection
  billing/    OnCreate/OnStart/OnStop voucher handlers + periodic compute generator
  chain/      go-ethereum binding wrapper; SettleFeesWithTEE, nonce seeding from chain
    simchain/ tests only: a chain of its own with SandboxServing and TappRegistry
  config/     env-var config loading (viper)
  daytona/    Daytona HTTP client (create/stop/list sandboxes)
  events/     event log (audit trail for billing actions)
  grants/     owner grants: redis-backed store + payload validation
  proxy/      gin handler: proxies Daytona, enforces sandbox ownership
    grants.go            owner grant endpoints + start/stop grantee gate
    seal.go             InjectSeal, stripSealKey — sealed container certificate (v3)
    attestortls.go      GET /api/attestor-tls — provider-signed attestor TLS pins
    sealdebug_off.go    production: sealed → blocks SSH/toolbox
    sealdebug_on.go     sealdebug build: sealed → attestation injected, SSH/toolbox open
  registry/
    digest.go           GetDigest — resolves image ref to sha256 content digest
  settler/    reads voucher queue from Redis, submits batch settlements
  tee/        TEE key retrieval (TDX gRPC in production, MOCK_TEE in dev)
  voucher/    EIP-712 signing + Redis queue (RPUSH/BLPOP) helpers
contracts/
  src/        SandboxServing.sol, proxy/UpgradeableBeacon.sol, proxy/BeaconProxy.sol
  abi/        extracted ABIs (input to abigen)
  out/        Foundry build artifacts (gitignored — run `make build-contracts` to populate)
  simcode.py  hands the compiled code to internal/chain/simchain (last step of `make build-contracts`)
```

---

## Key Concepts

### Token Units
- `1 0G = 10^18 neuron` (neuron is the smallest unit, analogous to ETH/wei)
- All on-chain amounts are **neuron** (big.Int)

### Identity Model (v2: provider IS the TEE signer)
- The **provider address** (services key, voucher payee, `(user, provider)`
  balance bucket, earnings ledger) is the node's TEE signer address, derived
  from the TEE key at runtime. There is no separate provider wallet.
- The **owner** (the appId's TappRegistry owner — resolved on-chain from
  `getAppInfo(BACKEND_APP_NAME).owner`, never configured) does all
  management: `register --signer`, `remove-service`, `withdraw`, `rotate`.
  Owner is always an admin; `ADMIN_ADDRESSES` adds extra operator wallets.
- Settlement requires the voucher to be signed **by its own payee**
  (`recovered == v.provider`) and that address to be an active TappRegistry
  node — one node can never settle vouchers naming another node.
- **Machine rebuild = signer rotation** (service restarts keep the key):
  the settler holds its queue until the new signer is a registered node;
  `cmd/provider rotate` migrates the service entry; users move balances off
  the old signer via the normal refund flow.

### KMS provider (`PROVIDER_KEY_SOURCE=kms`)
- **Key:** the provider is the app's KMS key instead of the node signer:
  `GetAppSigner(BACKEND_APP_NAME)` (fixed material hex("provider"))
  (`tee.GetProviderKey`, `tee.ProviderMaterial`). It is the same on every boot
  and every node of the app, so a reboot moves no balance, service or gas.
  Default is `local`, today's model above.
- **Two keys at runtime:**
  - `chain.Client.ProviderKey()` signs vouchers, settlement txs, broker
    requests, v3 sealed-container certificates and attestor TLS statements.
  - `NodeKey()`, the rotating TEE signer, signs the provider's endorsement
    and remains the node-registration identity; it does not sign sealed proofs.
- **Registration:** `addOrUpdateKmsService` (`cmd/provider register --kms`)
  needs an active node's EIP-712 endorsement of `(provider, appId)`. That
  endorsement is served by `/api/info`.
- **Settlement:** valid when `recovered == v.provider` and the app is still the
  TappRegistry instance the provider was first bound to
  (`getAppInfo(appId).registeredAt`, pinned in `kmsBindings`).
  - The pin is why the binding outlives `removeService`. Whoever registers an
    appId after its last node is removed gets the same KMS key but not the
    balances or earnings.
  - Only the contract owner can re-pin (`repinKmsProvider`), and only after a
    TappRegistry redeploy.
- **Readiness:** `isActiveProvider(provider)` is the readiness check shared by
  the settler gate, the broker, `cmd/user acknowledge` and the SDK.
- **Evidence:** tapp-server ≥ 0.12.0 publishes a typed `app_signer` identity and
  its KMS commitment in `runtime_data.identities` / `key_commitments`.
  `GetAppSigner` reports whether measurement succeeded. tapp restores this
  boot's metadata after process restarts; billing does not poll for secrets.
- **AppId authorization / TLS:** see `docs/APP_IDENTITY.md`. `ATTESTOR_APP_ID`
  discovers the stable attestor signer and its TLS pins through the local
  pinned-Scan infra; with a KMS provider, `GET /api/attestor-tls` serves those
  pins signed by `ProviderKey()`. Without a KMS provider the server still starts,
  logs a warning and that endpoint answers 503.
  `TLS_ENABLED=true` serves the attested P-256 app TLS certificate directly.
  The attestor app's registration instance (`registeredAt:owner`) is pinned in Redis on
  first use; a re-registration or ownership transfer stops admin rights and the
  statement until the operator sets `ATTESTOR_INSTANCE` (or transfers the app back).
  It is read only from the process environment, so a compose must forward it; the
  refusal log says whether it reached the process.
- **Prerequisites:** the KMS must run attested admission. Without it, the
  owner could register a plain key as a node and take the provider key
  outside any TEE.
- **One billing instance per appId:** every node of the app derives the same
  provider. Two billing instances would share its balance bucket and voucher
  nonces without seeing each other's reservations or nonce counters. When
  replacing a machine, stop the old billing first.

### Billing Flow
1. User sends EIP-191-signed `POST /api/sandbox` → proxy authenticates, injects `daytona-owner`
   label, forwards to Daytona
2. `billing.OnCreate` emits a create-fee voucher + opens a compute session in Redis
   - Compute price = `cpu × PRICE_PER_CPU_PER_SEC + memGB × PRICE_PER_MEM_GB_PER_SEC`
   - Falls back to flat `COMPUTE_PRICE_PER_SEC` if per-resource prices are both 0
   - On-chain `Service` values take priority over env var fallbacks
3. `billing.RunGenerator` ticks every `VOUCHER_INTERVAL_SEC` → emits compute vouchers for all
   open sessions
4. `settler.Run` drains the Redis voucher queue, calls `SettleFeesWithTEE` on-chain in batches
   - **Settlement cadence is separate from accounting cadence.** `SETTLE_INTERVAL_SEC`
     (default: same as `VOUCHER_INTERVAL_SEC`) is how long the settler lets vouchers
     accumulate before draining. Unset, it submits on arrival — one transaction per
     voucher, which on dev costs ~0.00098 0G of gas to collect a 0.004 0G voucher.
     Set it higher and the existing batching (`maxBatchSize`, and the contract's
     per-voucher loop, which spans users) has something to batch; accounting stays
     per-`VOUCHER_INTERVAL_SEC`, so charges keep their granularity.
   - The gas-free sweep (aggregation, held debt, **stop protection**) deliberately
     stays on `VOUCHER_INTERVAL_SEC`: a slower settlement cadence must not let an
     out-of-balance sandbox run longer.
5. On `INSUFFICIENT_BALANCE`: settler writes `stop:sandbox:<id>` to Redis
6. `runStopHandler` reads stop keys, calls Daytona stop, cleans up Redis keys

### Voucher (EIP-712)
```
SandboxVoucher(address user, address provider, bytes32 usageHash, uint256 nonce, uint256 totalFee)
```
Signed by the TEE key. Nonce is per `(user, provider)` pair; must be strictly increasing.

### TEE Key
- **Production**: fetched via gRPC from the tapp-daemon inside a TDX enclave
- **Development**: set `MOCK_TEE=true` and `MOCK_APP_PRIVATE_KEY=0x<hex>`

### Redis Keys
| Key | Purpose |
|-----|---------|
| `billing:compute:<sandboxID>` | Open compute session (JSON) |
| `billing:nonce:<user>:<provider>` | In-memory nonce counter (seeded from chain on startup) |
| `voucher:<providerAddr>` | Redis list queue of pending vouchers |
| `stop:sandbox:<sandboxID>` | Pending stop signal (value = `reason|token`; the token makes the delete owner-checked) |
| `usage:disk_stop:<sandboxID>` | A stop of a sandbox past its disk size: why, and its phase, `queued` → `stopped` → `grace`, each set by the event itself (JSON, 30-day TTL) |
| `auth:nonce:<nonce>` | Seen request nonces (replay protection, TTL-based) |
| `identity:attestor:<chain>:<registry>:<appId>:instance` | Authorized attestor registration instance (`registeredAt:owner`); `ATTESTOR_INSTANCE` replaces it |
| `grant:<owner>:<grantee>` | One owner→grantee grant (JSON: actions, valid_until, created_at); TTL ends at `valid_until` when set |
| `grants:<owner>` | Set of the owner's grantee addresses |

### Sealed Containers (`sealed: true`)

When a sandbox create request includes `"sealed": true`, the proxy:

1. Resolves the image, or the snapshot record's `imageName`, to its content digest via
   `registry.GetDigest` (uses `crane.Digest`; insecure mode for `registry:` or `localhost:`
   hosts); an unreadable image is 422. The certificate attests only that digest, so a
   snapshot create must start exactly that image (`checkSnapshotRunsImage`):
   - a snapshot built from a Dockerfile (`buildInfo`) is refused (400);
   - a snapshot without a `ref` (the runner's copy, pushed when the snapshot becomes
     active) is refused (400, "has no runner image yet");
   - `ref` and the digest-pinned `imageName` must have the same linux/amd64 image config
     digest (`registry.GetConfig`), else 400 ("runner image differs from its image"); the
     runner's pull and re-push can change the manifest digest, never the config;
   - a recorded entrypoint must equal the certified image config's, else 400;
   - an image that cannot be read here is 422.
   The proxy then forwards the snapshot record's id, so Daytona starts the checked record.
2. Generates an ephemeral secp256k1 keypair for the container's signing identity
3. Authenticates its KMS provider and current registration instance with bounded,
   block-pinned chain reads. Builds the v3 container certificate, signed with EIP-712:
   ```
   EIP712Domain(name "0G Sandbox ImageAttestation", version "3", chainId, verifyingContract = TappRegistry)
   ImageAttestation(string appId,uint64 registeredAt,bytes32 sealId,bytes containerPubkey,bytes32 imageHash,uint64 issuedAt)
   ```
   `containerPubkey` is the raw 33-byte compressed key; `appId` uses exact UTF-8 bytes.
   `ProviderKey()` signs `keccak256(0x1901 ‖ domainSeparator ‖ structHash)` raw (no
   EIP-191 prefix). Signature V is normalised to 27/28.
4. Accepts only the caller env keys in `sealedCreateEnv` (`seal.go`), the ones the sealed
   runtime reads from its attestor: `ATTESTOR_URL`, `SEAL_BOOT_TICKET`, `SEAL_SECRET_ENV`,
   `API_KEY`, `CHAIN_RPC_URL`, `AGENTIC_ID_ADDR`, `VERIFIED_FEEDBACK_ADDR`, `INDEXER_URL`,
   `AGENT_FRAMEWORK`. Removes every caller-supplied `SANDBOX_*` key and refuses (400) any
   other key (`ErrCallerEnvKey`): the env is in effect before the sealed runtime starts, so
   it is an allowlist, not a list of keys to remove. Unsealed creates keep any env. Then injects:
   - `SANDBOX_SEAL_KEY` — hex private key; the container's signing identity.
     Never returned through the API; stripped from the create response.
   - `SANDBOX_SEAL_ATTESTATION` — compact JSON in this order: `{version, chain_id, registry_address, app_id, registered_at, seal_id, pubkey, image_hash, ts, signature}`
   - `SANDBOX_PROXY_DOMAIN` — only when `PROXY_DOMAIN` is set.

   The accepted caller keys pass through unchanged.
   Responses drop `SANDBOX_SEAL_KEY` and `SEAL_BOOT_TICKET` from every returned sandbox's env
   (`responsescrub.go`, `stripSealKey`).
5. Sets label `0g-sealed: "true"` → blocks SSH, toolbox, and the transparent `/api/sandbox/:id/<action>`
   passthrough for the sandbox lifetime (the passthrough reaches Daytona's port-preview endpoint, whose
   token opens ports beyond :8080; lifecycle routes keep working)
6. Sets label `0g-seal-id: <64-char hex>` → operators can correlate sandbox ↔ certificate

Sealing requires `PROVIDER_KEY_SOURCE=kms` and a valid current KMS service binding.
It also requires a runner that starts the image's entrypoint directly: the 0g-daytona
runner with `USE_SNAPSHOT_ENTRYPOINT=true` (no Daytona daemon in the sandbox, so set
`SEALED_ONLY=true` too). A runner that wraps the entrypoint in the daemon starts it from
a shell that already holds `SANDBOX_SEAL_KEY`, `SANDBOX_SEAL_ATTESTATION` and
`SEAL_BOOT_TICKET`, ahead of the sealed runtime; the env allowlist does not change that. The provider
cannot see the runner's mode; it is a deployment requirement, readable in the attested
compose. The reference `docker/sandbox/docker-compose.yml` leaves its runner in daemon
mode (no `USE_SNAPSHOT_ENTRYPOINT`) and does not meet it.

The attestor authenticates the certificate's signer and issuer scope through discovery.
Sealed containers authenticate the attestor's TLS by the pins in `GET /api/attestor-tls`,
which the attestor relays. Containers holding an earlier certificate version must be
recreated. See `docs/APP_IDENTITY.md`.
Sealing also requires the image to be present in the internal registry (needed to resolve the
content digest). A non-resolvable image reference is a hard failure; the create request is
rejected.

The container-side runtime that consumes `SANDBOX_SEAL_KEY` + `SANDBOX_SEAL_ATTESTATION`
(provision via attestor, mount agent_seal_priv, run the agent-fronting proxy at :8080,
emit serve-proof, expose `/sign/*` via unix socket) lives in the
[0g-agentic-id](https://github.com/0gfoundation/0g-agentic-id) repo under `sealed/`.

**`SEALED_ONLY=true`** — provider-wide gate. When this env is set, every
`POST /api/sandbox` request that does not carry `"sealed": true` is rejected with
HTTP 400 before any work happens (no balance reservation, no Daytona call). Use this
for providers that only host attested workloads (e.g. an AgenticID-only operator).
The current setting is also surfaced through `GET /api/info` as `sealed_only`, so
clients can pre-check.

**Account-route env** — `BROKER_APP_ID` (empty: the account route is off), with it
`ACCOUNT_BROKER_URL` (where the check-in and usage reports go), `ACCOUNT_PUBLIC_URL`
(the public address users and the broker reach this provider by — the rule is
`appauth.CheckPublicURL`, shared with the broker), `ACCOUNT_REGION` (one of the names
in docs/ACCOUNT_ROUTE.md, empty = not named), `ACCOUNT_PAYOUT` (an address, empty =
the app's owner is paid) and the three `PRICE_USD_*` micro-USD prices, which have to be
set, 0 included. Nobody signs
a listing: the provider checks in with the broker when it starts
(`docs/ACCOUNT_ROUTE.md`, "Joining the broker").

**sealdebug build tag** — for development/inspection of sealed containers:
- Default (production) build: `sealed: true` → blocks SSH and toolbox
- `go build -tags sealdebug`: `sealed: true` → TEE attestation injected but SSH/toolbox remain open
- Dockerfile: `--build-arg BUILD_TAGS=sealdebug`

### Per-Sandbox Usage (#148)

The 0g-daytona runner (from 0g-daytona #17) serves each sandbox's numbers on its
token-protected `/metrics`. It labels them with the sandbox ID only: CPU used and
throttled, memory and OOM kills, tasks, network bytes, and the writable layer's
size. It also reports the Docker volume's size and usage. With `RUNNER_API_URL`
set, `usage.Monitor` polls them every `USAGE_POLL_SEC` and does the following:

- **Owners' view.** It serves `GET /api/sandbox/:id/usage`, which returns the
  numbers, the requested disk size, the disk status (`ok` / `near_full` / `over`)
  and the last disk stop.
- **New sandboxes.** While the shared volume is at least `VOLUME_CREATE_BLOCK_PCT`
  (default 90; 0 = never) full, `POST /api/sandbox` returns 503 before any balance
  reservation or Daytona call. Existing sandboxes keep running and can still be
  started. Without a reading from the last 5 minutes, creates go through:
  `usage_unavailable` reports the outage.
- **Alerts.** These go through the alert webhook:
  - `disk_volume_high`: the shared volume is over `VOLUME_ALERT_PCT`, and critical
    over `VOLUME_CRITICAL_PCT`. Past `VOLUME_CREATE_BLOCK_PCT` it says new sandboxes
    are refused (`creates_refused`).
  - `sandbox_disk_over_size`
  - `sandbox_oom_kills`: `OOM_ALERT_KILLS_PER_HOUR`.
  - `sandbox_cpu_pinned`: `CPU_PINNED_ALERT_HOURS`.
  - `usage_unavailable`: the runner's readings have been missing or stale for
    5 minutes, so disk sizes are not being checked.
  - `usage_incomplete`: the readings miss a sandbox Daytona says is running.
    Either it has been absent for 5 minutes, or it has had no layer size for 15.
    This is how a renamed metric, or a runner that cannot size layers, shows up.
- **Disk enforcement.** With `DISK_ENFORCE=true`, a running sandbox whose writable
  layer has gone past its requested disk is stopped through the normal stop path
  with reason `disk_over_size`.
  - **Stopped, not archived.** Archiving would copy the filesystem into the
    registry or MinIO on the same volume.
  - **Restart grace.** The owner's `POST /start` gives them `DISK_GRACE_SEC` to
    delete files before the sandbox is stopped again. After the grace, the stop
    needs a size measured since the grace began. The grace does not apply once the
    shared volume is over `VOLUME_CRITICAL_PCT`.
  - **Who records each phase.** Each phase is written by the event that causes it,
    not inferred from readings:
    - the monitor queues the stop;
    - the stop handler's `onStopped` hook completes it;
    - the proxy's start hook begins the grace.
  - **The stop handler knows no reasons.** `stopHooks` in `cmd/billing` lists the
    reasons that keep the filesystem (no archive), and the hooks to run after every
    completed stop.
- **What the sandbox is told.** With `SANDBOX_NOTICES` (default true), every poll
  sends the runner (`PUT /sandbox-notices`, 0g-daytona #19) the notices of each
  running sandbox. The runner shows each sandbox its own in
  `/run/0g/environment.json`, next to its limits and use. A sealed sandbox's owner
  cannot get in, so only the program inside can save work or delete files, and only
  if it knows. `internal/notice` holds the kinds:
  - `disk_near_full`: less than `DISK_WARN_FREE_MIB` left.
  - `disk_over_size`: past its size. The deadline is the stop: now, or the grace's
    end after a restart. Without enforcement it has no deadline.
  - `balance_low`: the owner's balance runs out within `BALANCE_NOTICE_MIN`
    (default 60; 0 = off), counted as `GET /api/balance` counts it, over the
    per-second price of the owner's running sandboxes. The estimate can be off by
    one voucher period.
  - `maintenance`: an admin's `PUT /api/maintenance` `{"at", "message"}`. It is
    shown to every running sandbox until an hour after `at`.

  A set lapses on the runner after three polls (5 minutes at least), so a billing
  that stops sending leaves no stale warnings. The owner sees the same notices in
  `GET /api/sandbox/:id/usage`.

The disk a sandbox uses is `daytona_sandbox_data_bytes`: its writable layer plus the
data it carried over from backups. A restore turns a sandbox's backup into an image
layer and starts a fresh writable layer on top, so the writable layer alone resets
after any archive. Each backup records the running total in the image label
`ai.0g.sandbox.data-bytes`, and the runner adds it back. Two gaps remain:
- Data restored from a backup made before the label existed stays uncounted.
- Files deleted after a restore stay in the read-only layer, so deleting them frees
  no space and does not lower the measure. An owner cannot clean such a sandbox
  back under its size.

Disk is the only resource the monitor acts on. CPU and memory have hard caps in the
runner and are billed. A sandbox's disk has neither while Docker's backing
filesystem is ext4: the runner sets `StorageOpt` only on xfs. Between two layer
scans (`SANDBOX_LAYER_SCAN_INTERVAL`, 5 min by default) a sandbox can still write
past its size, and stopping it frees nothing.

### Port Exposure: Private by Default, Public on Opt-In

`InjectOwner` derives the sandbox's `public` flag from the create request — it does
**not** blanket-expose every sandbox. Marking every sandbox public — the previous behavior
— exposed every non-system port, so anyone who could enumerate a sandbox ID could reach an
unauthenticated service on any port (e.g. an OpenClaw gateway on :3284). The caller's own
`public` value is ignored (opting in is via `publicPorts`):

- **`publicPorts` given** → `public: true`; the fork restricts exposure to exactly those ports.
- **sealed, no `publicPorts`** → `public: true` with `publicPorts` defaulted to `[8080]`, so
  the attested agent-fronting proxy stays reachable but no other port is exposed.
- **otherwise** → `public: false` (private).

System ports (22222/TERMINAL, 2280/TOOLBOX, 33333/RECORDING) remain protected regardless.

A first-class way to expose a port (opt-in UI / post-create API) is a **known missing
feature**, tracked as follow-up and to be built next; for now exposure is chosen at create
time via `publicPorts` and is immutable afterward.

**Proxy URL format:** `http://<port>-<sandboxId>.<PROXY_DOMAIN>/<path>`

**`publicPorts` (per-port public preview)** — a create request may include
`"publicPorts": [8080, 3000]`: only listed ports are publicly reachable; all other
ports fall back to Daytona's private-sandbox auth (owner preview tokens still work — except on
sealed sandboxes, where the passthrough that issues them is blocked).
Omit to keep every user port private. Requires the 0g-daytona fork images
(compose defaults to them via `REGISTRY_PREFIX`); against stock Daytona images
the billing proxy rejects such creates with 502 instead of silently ignoring the
restriction. Rules: max 16 ports, system ports (22222/2280/33333) rejected, immutable
after create, sealed sandboxes must include 8080. Successful creates return
`preview_urls: {"8080": "http://8080-<id>.<PROXY_DOMAIN>"}`.

The `PROXY_DOMAIN` env var controls the URL format. Examples:
- nip.io (no real domain): `PROXY_DOMAIN=<your-ip>.nip.io:4000`
  → `http://8080-<sandboxId>.<your-ip>.nip.io:4000/result`
- Real domain with nginx: `PROXY_DOMAIN=sandbox.yourdomain.com`
  (nginx listens on 80, proxies to Daytona port 4000 with `proxy_set_header Host $host`)

### Contract Upgrade Pattern (Beacon Proxy)
- `BeaconProxy` (stable address) stores all state; delegatecalls to impl via `UpgradeableBeacon`
- To upgrade: deploy new `SandboxServing` impl → call `beacon.upgradeTo(newImpl)`
- All balances, nonces, and service registrations are preserved across upgrades

---

## Build & Test

```bash
export PATH=$PATH:/usr/local/go/bin

# Compile contracts (requires Docker); needed after a change in contracts/src only
make build-contracts

# Regenerate Go bindings from ABI
make abigen

# Build Go
go build ./...

# All tests (no external dependencies; 4–6 minutes)
go test ./...

# Parts of it: the real contracts on a simulated chain …
go test ./internal/chain/... -v

# … the deposit way from the signed request to the settlement (miniredis, made-up Daytona)
go test ./cmd/billing/ -v -run TestComponent

# … the account way, broker and provider in one process
go test ./internal/acctbroker/e2e

# sealdebug build — attestation injected but SSH/toolbox remain open (dev/inspection)
go build -tags sealdebug ./...
go test -tags sealdebug ./internal/proxy/
```

See `docs/TESTING.md` for full test documentation.

---

## Running the Server

```bash
# Copy and fill in .env.example, then:
MOCK_TEE=true \
MOCK_APP_PRIVATE_KEY=0x<hex-key> \
DAYTONA_API_URL=http://localhost:3000 \
DAYTONA_ADMIN_KEY=<key> \
SETTLEMENT_CONTRACT=0x<proxy-addr> \
TAPP_REGISTRY=0x<tapp-registry-addr> \
BACKEND_APP_NAME=<tapp-app-id> \
RPC_URL=https://evmrpc-testnet.0g.ai \
CHAIN_ID=16602 \
PROXY_DOMAIN=<your-ip>.nip.io:4000 \
go run ./cmd/billing/
```

`TAPP_REGISTRY` and `BACKEND_APP_NAME` are required — at startup the billing
server derives its provider identity from the TEE key (**provider IS the TEE
signer** — there is no provider wallet), resolves the app owner from
`getAppInfo(BACKEND_APP_NAME).owner` (standing admin, surfaced in /api/info),
and queries TappRegistry for node + ack state on every voucher.

`PROXY_DOMAIN` controls the URL format for accessing user-defined service ports inside the
sandbox. Format: `http://<port>-<sandboxId>.<PROXY_DOMAIN>/<path>`. The Daytona proxy listens
on port 4000. With a real domain and nginx fronting port 80, omit the port suffix.

The server starts on port 8080 (`PORT` env var) and exposes:

**Public / unauthenticated:**
- `GET /healthz` — liveness probe
- `GET /dashboard` — operator dashboard (embedded HTML)
- `GET /api/events` — on-chain VoucherSettled events of the last 7 days, or since `?since=` (a month at most)
- `GET /api/maintenance` — the provider's planned maintenance, if any
- `GET /api/info` — provider info (address, contract, pricing, `sealed_only`; with `BROKER_APP_ID` set also `account` — broker app id, `rate` (the three `PRICE_USD_*` micro-USD prices), `payout` (`ACCOUNT_PAYOUT`, empty = the app's owner), `region` (`ACCOUNT_REGION`, one of the names in docs/ACCOUNT_ROUTE.md, empty = not named) and `checkin` — the account broker's last answer to this provider's check-in (`state`, `note`, `at`) and, after a failure, `error` and `failed_at`)
- `GET /api/attestor-tls` — the attestor's TLS SPKI pins, EIP-712-signed by the provider key
  (`Cache-Control: no-store`; a cached statement costs no rate-limit token; requests that
  wait for a refresh share 20 req/s, burst 50, and beyond it get 429 when no statement is
  servable; 503 without `ATTESTOR_APP_ID` + KMS provider)
- `GET /api/providers` — list registered providers
- `GET /api/snapshots` — list available snapshots, each with an `image_hash`: the digest in a sealed sandbox's certificate, found by the sealed create's own check (`proxy.SnapshotImage`) and kept for 10 minutes; empty when a sealed create of the snapshot would be refused (docs/ACCOUNT_ROUTE.md)
- `GET /api/sandbox_list` — list all sandboxes (admin view, no auth)
- `GET /api/registry/images` — list images in internal registry

**Authenticated (EIP-191 wallet signature):**
- `GET /api/balance` — caller's spendable balance as the gates compute it: on-chain balance, reservations, outstanding held debt, available
- `POST /api/sandbox` — create sandbox (billing: create-fee voucher; 503 while the shared disk is at least `VOLUME_CREATE_BLOCK_PCT` full)
- `GET /api/sandbox` — list sandboxes (filtered to caller's own)
- `GET /api/sandbox/paginated` — paginated list
- `GET /api/sandbox/:id` — get sandbox (admin or owner)
- `DELETE /api/sandbox/:id` — delete sandbox (admin or owner; billing: closes the session — no final voucher, the current period was pre-charged at its start)
- `POST /api/sandbox/:id/start` — start a stopped sandbox (owner only)
- `POST /api/sandbox/:id/stop` — stop a running sandbox (admin or owner; billing: OnStop)
- `POST /api/sandbox/:id/archive` — archive a stopped sandbox (admin or owner)
- `POST /api/sandbox/:id/ensure-billing` — idempotent backfill if the create-time billing hook missed
- `GET /api/sandbox/:id/usage` — admin or owner (sealed sandboxes included; numbers only): CPU, memory, OOM kills, tasks, network, writable-layer bytes against the requested disk, last disk stop. 503 when `RUNNER_API_URL` is unset
- `POST /api/sandbox/:id/ssh-access` — owner-only; sealed sandboxes return 403
- `PUT /api/sandbox/:id/labels` — owner only (strips `daytona-owner` from the payload)
- `GET /api/sandbox/:id/ports/:port/preview-url`, `DELETE /api/sandbox/:id/ssh-access` — forwarded to
  Daytona (owner only, sealed sandboxes blocked). Any other `/api/sandbox/:id/<action>` is refused: the
  forward runs as Daytona's admin, so only the actions listed in `passthroughActions`
  (`internal/proxy/handler.go`), in their plain spelling, reach it
- `Any /api/toolbox/:id/*` — Daytona toolbox proxy (owner only, sealed sandboxes blocked)

Most management-plane routes use `withOwnerOrAdmin`: admins skip the owner
check, non-admins still need to own the sandbox. Routes that read or run the
user's workload (`/start`, `/ssh-access`, `/toolbox/*`, the forwarded
`/sandbox/:id/...` actions) intentionally stay owner-only — exposing them to
admins would let the operator read user code or trigger billable starts,
violating the workload-privacy guarantee.

**Admin-only (the app's owner, or a wallet in `ADMIN_ADDRESSES`):**
- `POST /api/snapshots` `DELETE /api/snapshots/:id` — snapshot mgmt (`POST` refuses UUID-shaped names)
- `GET /api/volumes` — Daytona's volumes
- `POST /api/registry/pull` — pull image into internal registry (tags immutable: 409 on re-pointing; `daytona-*` repos and `d-*` tags reserved)
- `POST /api/registry/gc` — garbage-collect orphan derived tags
- `POST /api/archive-all` — archive every running sandbox + clear Redis sessions
- `DELETE /api/sandbox/:id/force` — operator-intent override of `DELETE /api/sandbox/:id`
- `POST /api/sandbox/:id/force-stop` — operator-intent override of `POST /api/sandbox/:id/stop`
- `GET /api/sessions` — list all open billing sessions across owners
- `DELETE /api/sessions/:id` — close one orphan billing session (no Daytona action)
- `GET /api/audit-log` — local Redis billing event log (created/stopped/auto_stopped/settled)
- `GET /api/queue/summary` `GET /api/queue/dlq` — voucher queue depth + DLQ entries
- `POST /api/queue/dlq/discard` — discard a DLQ voucher
- `POST /api/queue/aggregate` — collapse pending vouchers for a `(user, provider)` pair
- `GET /api/observability` — queue depth + recent alert history for the dashboard
- `PUT /api/maintenance` `DELETE /api/maintenance` — plan or cancel maintenance; every running sandbox is told (`internal/notice`)

The two `/force*` paths predate `withOwnerOrAdmin` and remain as explicit
operator-intent endpoints so log/audit grep is unambiguous.

The appId's TappRegistry owner is **always** an admin — resolved live from
the chain (`getAppInfo(BACKEND_APP_NAME).owner`), never configured;
`ADMIN_ADDRESSES` is an additive list of extra operator wallets. The on-chain
settlement identity (the provider address) is the TEE signer and never
appears in admin config.

### Dashboard

`web/dashboard.html` is embedded into the billing binary at build time via `//go:embed` in
`web/static.go` and served at `GET /dashboard`. Calls live API endpoints (`/api/info`,
`/api/providers`, `/api/sandbox_list`, `/api/snapshots`, etc.).


---

## First-Time Contract Setup

SandboxServing delegates TEE signer identity, per-node stake, and user
acknowledgement to **TappRegistry** (separate contract; lives in the
[0g-tapp](https://github.com/0gfoundation/0g-tapp) repo). First-time setup
spans both contracts.

```bash
# 0. TappRegistry must already be deployed on the target chain.
#    Get its address from the 0g-tapp repo's deployment record.

# 1. Deploy SandboxServing impl + beacon + proxy, bound to TappRegistry.
go run ./cmd/deploy/ \
  --rpc      https://evmrpc-testnet.0g.ai \
  --chain-id 16602 \
  --tapp     0x<tapp-registry-address> \
  --key      0x<deployer-key>
# Outputs proxy address. Set in .env:
#   SETTLEMENT_CONTRACT=<proxy address>
#   TAPP_REGISTRY=<tapp-registry-address>

# 2. Start the app on a tapp server. This provisions the TEE, generates the
#    app's signing key, and exposes the gRPC endpoint that doubles as its
#    on-chain teeUrl. Done from the 0g-tapp repo / tapp-cli.
tapp-cli -s http://<tapp-server>:50051 start-app -f docker-compose.yml --app-id <appId>

# 3. Register the app in TappRegistry on-chain. tapp-cli reads the
#    composeHash / volumesHash / imageHashes and the TEE signerAddress
#    directly from the tapp server in step 2, then sends the registerApp tx.
tapp-cli -s http://<tapp-server>:50051 -k 0x<deployer-key> register-onchain \
  --app-id   <appId> \
  --rpc-url  https://evmrpc-testnet.0g.ai \
  --contract 0x<tapp-registry-address> \
  --stake-wei <amount>

# 4. Authorize SandboxServing as an ack invalidator for this app.
#    Required so price changes in step 5 can invalidate user acks.
tapp-cli -k 0x<owner-key> authorize-invalidator-onchain \
  --app-id      <appId> \
  --rpc-url     https://evmrpc-testnet.0g.ai \
  --contract    0x<tapp-registry-address> \
  --invalidator 0x<SETTLEMENT_CONTRACT>

# 5. Bind the node's service to the appId + set prices. Signed by the appId
#    OWNER key; --signer is the node's TEE address (tapp-cli get-app-key, or
#    the billing server's /api/info `provider_address`).
OWNER_KEY=0x<owner-key> go run ./cmd/provider/ register \
  --app-id        <appId> \
  --signer        0x<node-tee-address> \
  --url           https://<sandbox-host> \
  --price-per-cpu <neuron/cpu/min> \
  --price-per-mem <neuron/memGB/min> \
  --fee           <neuron>

# 6. Check balance/nonce/earnings
go run ./cmd/checkbal/
```

---

## Tapp Production Deployment

Deploying to a 0G Tapp TEE server via `tapp-cli`. The tapp app-id is the same
string used as the `appId` in TappRegistry and in SandboxServing's `services()`
binding — keep them in sync.

### One-time setup

```bash
export TAPP_PRIVATE_KEY=0x<key>
TAPP_SERVER=http://<tapp-server-host>:50051
APP_ID=<app-id>                              # e.g. 0g-sandbox-provider

# Login to container registry (one-time per server)
tapp-cli -s $TAPP_SERVER docker-login \
  -r <registry-host> \
  -u <user> -p <password>
```

### First deploy

```bash
# 1. Prepare env (must be named .env for docker compose to pick it up).
#    Required: SETTLEMENT_CONTRACT, TAPP_REGISTRY,
#              BACKEND_APP_NAME (= $APP_ID).
cp .env.testnet .env

# 2. Deploy — this registers the app in TappRegistry with the composeHash and
#    image hashes derived from docker-compose.yml, and starts the TEE container.
tapp-cli -s $TAPP_SERVER start-app -f docker-compose.yml --app-id $APP_ID
tapp-cli -s $TAPP_SERVER get-task-status --task-id <task-id>

# 3. Authorize the SandboxServing contract to invalidate this app's acks
#    (so a future price change in SandboxServing bumps ackVersion in TappRegistry)
tapp-cli -k 0x<owner-key> authorize-invalidator-onchain \
  --app-id      $APP_ID \
  --rpc-url     <rpc-url> \
  --contract    0x<tapp-registry-address> \
  --invalidator 0x<sandbox-serving-proxy>

# 4. Bind commercial terms to the appId in SandboxServing
OWNER_KEY=0x<owner-key> go run ./cmd/provider/ register \
  --app-id         $APP_ID \
  --signer         0x<node-tee-address> \
  --url            https://<sandbox-host> \
  --price-per-cpu  <neuron/cpu/min> \
  --price-per-mem  <neuron/memGB/min> \
  --fee            <neuron>
```

### Redeploy after code changes

```bash
# 1. Build and push (production — sealed sandboxes block SSH/toolbox)
docker build --target sandbox -t <registry>/<image>:latest .
docker push <registry>/<image>:latest

# 1a. Debug build — sealed sandboxes get attestation but SSH/toolbox remain open
docker build --target sandbox --build-arg BUILD_TAGS=sealdebug \
  -t <registry>/<image>:sealdebug .
docker push <registry>/<image>:sealdebug

# 2. Redeploy. If docker-compose.yml or any image digest changes, TappRegistry
#    treats this as a TEE-node / composeHash change → ackVersion bumps and
#    every user's prior acknowledgement is invalidated.
tapp-cli -s $TAPP_SERVER stop-app --app-id $APP_ID
tapp-cli -s $TAPP_SERVER start-app -f docker-compose.yml --app-id $APP_ID
tapp-cli -s $TAPP_SERVER get-task-status --task-id <task-id>
```

### Key notes
- `BACKEND_APP_NAME` in `.env` must match the tapp app-id exactly, and that same string is the `appId` registered in both TappRegistry and SandboxServing
- `.env` is uploaded because docker-compose.yml mounts `./.env:/app/.env:ro` — this mount's only purpose is to trigger tapp-cli to upload the file; docker compose on the server reads it from the working directory for `${VAR}` substitution
- The provider wallet only needs enough 0G to pay gas for `addOrUpdateService` and ongoing `settleFeesWithTEE` batches; SandboxServing no longer holds a provider stake
- `cmd/provider register` uses `OWNER_KEY` env var — the appId owner's key (`PROVIDER_KEY` accepted as a legacy alias)
- Updating prices via `cmd/provider register` bumps `ackVersion(appId)` in TappRegistry — every existing user must call `cmd/user acknowledge` again before further vouchers settle
- **`RESOURCE_LIMITS_DISABLED=false` on the runner service is load-bearing.** The `daytonaio/daytona-runner` image bakes `ENV RESOURCE_LIMITS_DISABLED=true` into its Dockerfile, so omitting the var in compose falls back to `true` and the runner skips setting Docker CFS / memory cgroup limits — every sandbox runs unconstrained on host resources regardless of snapshot tier. To verify: `docker exec 0g-sandbox-runner-1 env | grep RESOURCE_LIMITS` should print `=false`, and any sandbox container's `docker inspect` should show non-zero `HostConfig.CpuQuota` / `Memory`.
