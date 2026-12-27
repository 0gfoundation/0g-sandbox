# CLI Reference

Command-line tools for operators and users:

| Tool | Role |
|------|------|
| `cmd/provider` | App owner: manage node services on-chain (register/rotate/withdraw) |
| `cmd/user` | End user: manage balance and sandboxes |
| `billing cancel-pending-settlement` | Operator, inside the node: free the nonce of a settlement tx that never mines ([SETTLEMENT_RECOVERY.md](SETTLEMENT_RECOVERY.md)) |

Each [release](https://github.com/0gfoundation/0g-sandbox/releases/latest) has both tools
as ready files, `0g-provider_<os>_<arch>` and `0g-user_<os>_<arch>` (darwin or linux, amd64
or arm64); `version` says which one you have. The examples below run them from the source.

Private keys can be passed via `--key` flag or environment variable (`OWNER_KEY` / `USER_KEY`; `PROVIDER_KEY` is accepted as a legacy alias for `OWNER_KEY`). The `0x` prefix is optional.

> **v2 identity model:** the *provider address* is the node's TEE signer
> address — its key lives inside the enclave and dies with the machine. All
> management commands are therefore signed by the **appId owner's** key, and
> take the node's signer address via `--signer`. Get a node's signer from its
> `/api/info` (`provider_address`) or `tapp-cli get-app-key`.

---

## `cmd/provider` — Provider Operations

### `register` / `init-service`

Register/update a node's service: bind its TEE signer address to a TappRegistry
appId and set URL + prices. Signed by the **app owner's** key.
(`init-service` is an alias for `register`.)

Prerequisites (done on TappRegistry by the app owner, in separate txs via
`tapp-cli`):

1. `tapp-cli register-onchain` — registers the app + first TEE node, pays stake.
2. `tapp-cli add-node-onchain` — one per additional machine.
3. `tapp-cli authorize-invalidator-onchain --invalidator <SETTLEMENT_CONTRACT>` —
   permits this contract to bump the app's ack version on price changes.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ register \
  --app-id      <tapp-app-id> \
  --signer      0x<node-tee-address> \
  --url         <0g-sandbox-url> \
  [--price-per-cpu <neuron-per-cpu-per-minute>] \
  [--price-per-mem <neuron-per-gb-per-minute>] \
  [--fee        <create-fee-neuron>] \
  [--rpc        <rpc-url>] \
  [--chain-id   <chain-id>] \
  [--contract   <proxy-address>]
```

**Flags**

| Flag | Default | Description |
|------|---------|-------------|
| `--key` | `OWNER_KEY` env | App owner private key (hex). Must be the appId's TappRegistry owner. |
| `--signer` | (required without `--kms`) | The node's TEE signer address = the provider address. From the node's `/api/info` (`provider_address`) or `tapp-cli get-app-key`. |
| `--kms` | `false` | Register the node's **KMS provider** instead (the node runs `PROVIDER_KEY_SOURCE=kms`). The provider address and the node's endorsement are read from `<info>/api/info`; `--signer` is not used. |
| `--info` | `--url` | With `--kms`: base URL to read `/api/info` from. |
| `--app-id` | (required) | TappRegistry appId. The signer must already be an active node of it, and this contract must be an authorized invalidator. |
| `--url` | (required) | Public URL of the billing proxy (e.g. `http://1.2.3.4:8080`) |
| `--price-per-cpu` | `1000000000000000` | Price per CPU core per minute (neuron) |
| `--price-per-mem` | `500000000000000` | Price per GB memory per minute (neuron) |
| `--fee` | `60000000000000000` | Flat fee per sandbox creation (neuron) |
| `--rpc` | `https://evmrpc-testnet.0g.ai` | EVM RPC endpoint |
| `--chain-id` | `16602` | Chain ID |
| `--contract` | `SETTLEMENT_CONTRACT` env | Settlement contract (BeaconProxy) address |

The contract verifies on call: caller is `tap.getAppInfo(appId).owner`, the
signer is an active node (`tap.getNode(appId, signer).addedAt != 0`), and
`tap.isAuthorizedInvalidator(appId, address(this)) == true`. Stake is not
collected here — TappRegistry holds per-node stake.

The appId field on a signer's service is **set-once**: the first call writes
it, subsequent calls must pass the same value or revert. To bind a different
appId, `remove-service` first. Each node (signer) gets its own fully isolated
service entry: separate URL/prices, user balances, voucher nonces, earnings.

> **After calling `register`**: just (re)deploy the billing service — it
> derives its provider identity from the TEE key and resolves the app owner
> from `getAppInfo(BACKEND_APP_NAME).owner` automatically; nothing to configure.

**KMS provider (`--kms`).** With `PROVIDER_KEY_SOURCE=kms`, the provider is the app's
KMS key, not the node signer, so it survives reboots and needs no `rotate`.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ register --kms \
  --app-id <tapp-app-id> --url <0g-sandbox-url> [--price-per-cpu …] [--price-per-mem …] [--fee …]
```

The CLI first checks the node's `/api/info`: the key source is `kms`, the node serves
this appId on this contract and chain, and the endorsement is signed by the node's
`node_address`. Then it calls `addOrUpdateKmsService`. The contract checks the
endorsement comes from an active node of the appId. The first registration binds the
provider to the app's current TappRegistry instance, permanently. Fund the printed
provider address for settlement gas.

---

### `remove-service`

Remove a node's service entry — e.g. the machine was rebuilt (its signer is
gone forever) or you're rebinding the signer to a different appId. Signed by
the app owner's key. **Sweeps any pending earnings to the owner in the same
tx** (once the entry is gone there is no appId left to authorize a later
withdrawal). User balances stay refundable; nonce watermarks stay put so old
vouchers can't replay after a re-register.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ remove-service \
  --signer 0x<node-tee-address> \
  [--contract <proxy-address>]
```

---

### `rotate`

One-command SandboxServing side of a machine rebuild: copies the old signer's
service entry (appId/URL/prices) to the new signer, then removes the old entry
(sweeping its earnings to the owner). Same prices → no ack invalidation.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ rotate \
  --old 0x<dead-signer> \
  --new 0x<new-signer> \
  [--url <new-service-url>] \
  [--contract <proxy-address>]
```

Full rotation runbook (rotate is step 4):

1. Machine back up with the new TEE key. The billing server's settler detects
   its signer is not yet a registered node and **holds the voucher queue**
   (no gas burned, no dead-lettered revenue).
2. `tapp-cli add-node-onchain` — **ADD** the new signer (don't replace): old
   and new nodes coexist, so both signers' vouchers settle.
3. Wait for the old signer's queue to drain (`GET /api/queue/summary` → 0).
4. `provider rotate --old 0x… --new 0x…`
5. `tapp-cli remove-node-onchain` for the old signer (stake unlocks ~1 day).
6. Users with balance at the old signer: `requestRefund` → 2h lock →
   `withdrawRefund` → `deposit` to the new signer.

---

### `status`

Show the on-chain service registration, pricing and earnings of a provider. Reads
the chain only; no key is needed.

```bash
go run ./cmd/provider/ status \
  --address   0x<provider-address> \
  [--tapp     <tapp-registry-address>] \
  [--rpc      <rpc-url>] \
  [--contract <proxy-address>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--address` | (required) | Provider address, from the node's `/api/info` (`provider_address`) |
| `--tapp` | `TAPP_REGISTRY` env | TappRegistry address; with it the app's owner and the node's state are shown too |

**Example**

```
Provider:       0x59d1...44dd
Contract:       0x<proxy-address>
Registered:     true
Contract owner: 0x...

Service:
  URL:              http://<provider-host>:8080
  AppId:            my-sandbox-app
  CPU price/min:    1000000000000000 neuron
  Mem price/min:    500000000000000 neuron/GB
  Create fee:       60000000000000000 neuron
  Earnings:         5000000000000000000 neuron
  Can settle:       true
  App owner:        0xea69...1837 (manages this service + withdraws earnings)
  Node:             active (teeUrl http://<tapp-server>:50051, stake 1000000000000000000)
```

A KMS provider has a line `KMS provider:` with the app instance it is bound to
instead of `Node:`.

---

### `withdraw`

Withdraw a node's accumulated earnings **to the app owner's wallet**. Signed
by the owner's key — the provider (signer) key never leaves the enclave and
has no payout rights of its own.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ withdraw \
  --signer 0x<node-tee-address> \
  [--rpc      <rpc-url>] \
  [--chain-id <chain-id>] \
  [--contract <proxy-address>]
```

```
App owner:          0xea69...1837
Provider (signer):  0x59d1...44dd
Earnings:           5000000000000000000 neuron

Withdrawing earnings to the owner...
  tx: 0x...
  confirmed ✓  (5000000000000000000 neuron paid to 0xea69...1837)
```

---

### `push-image`

Load a local Docker image into the deployment's internal registry via the runner
container. Required before registering a custom image as a snapshot.

```bash
go run ./cmd/provider/ push-image \
  --image   <local-image:tag> \
  [--name   <registry-name:tag>] \
  [--runner <runner-container>] \
  [--registry <registry-addr>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--image` | (required) | Local Docker image name, e.g. `rust-sandbox:1.0.0` |
| `--name` | same as `--image` | Name to use inside the registry |
| `--runner` | `0g-sandbox-billing-runner-1` | Runner container name |
| `--registry` | `registry:6000` | Internal registry address |

Image tag must **not** be `:latest` — use an explicit version.

**Example**

```bash
# Build locally
docker build -t rust-sandbox:1.0.0 -f rust.Dockerfile .

# Push into internal registry
go run ./cmd/provider/ push-image --image rust-sandbox:1.0.0

# → prints the full registry path to use in the next step:
#   provider snapshot --image registry:6000/daytona/rust-sandbox:1.0.0 --name rust-sandbox
```

---

### Import Image (dashboard / HTTP API)

Pull an image from an external registry directly into the internal registry
(`registry:6000/daytona/`). This avoids the need to `docker save | docker load`
through the runner container, and works when the billing service runs inside a TEE.

**Via dashboard** — open `/dashboard`, go to the Provider tab, click **↓ Import Image**,
and fill in:

| Field | Description |
|-------|-------------|
| Source Image | Full image ref, e.g. `docker.io/library/alpine:3.19` |
| Username | Source registry username (leave blank for public images) |
| Password | Source registry password or token |
| Target Name | Name under `registry:6000/daytona/`, e.g. `my-image` |
| Target Tag | Version tag — must not be `latest` |

**Via HTTP API** (admins only — the app owner or an `ADMIN_ADDRESSES` wallet; EIP-191 auth required):

```bash
curl -X POST http://<provider-host>:8080/api/registry/pull \
  -H "Content-Type: application/json" \
  -H "X-Wallet-Address: 0x<admin-address>" \
  -H "X-Signed-Message: <base64-signed-msg>" \
  -H "X-Wallet-Signature: <sig>" \
  -d '{
    "src":      "docker.io/library/alpine:3.19",
    "name":     "alpine",
    "tag":      "3.19",
    "username": "",
    "password": ""
  }'
# → {"image":"registry:6000/daytona/alpine:3.19"}
```

> The pull runs synchronously and may take several minutes for large images.
> After import, use `snapshot` to register the image as a named snapshot.
>
> Imported tags are immutable: importing another image under an existing tag is
> refused with **409** (the same image again is a no-op), so import each build under
> a new tag. Repository names starting with `daytona-` and tags starting with `d-`
> are reserved for Daytona and snapshot registration (**400**).

---

### `snapshot`

Register a Docker image (already in the internal registry) as a named Daytona
snapshot. The snapshot becomes a base image users can choose when creating sandboxes,
and its size is the size of every sandbox made from it.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ snapshot \
  --api    <0g-sandbox-url> \
  --image  <registry-image> \
  [--name   <snapshot-name>] \
  [--cpu    <cores>] \
  [--memory <gb>] \
  [--disk   <gb>] \
  [--tiers]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--api` | `http://localhost:8080` | 0G Sandbox service URL |
| `--image` | (required) | Full registry image path |
| `--name` | derived from `--image` | Snapshot name shown to users. A UUID-shaped name is refused: Daytona matches those against snapshot ids |
| `--cpu` | `1` | CPU cores for sandboxes using this snapshot |
| `--memory` | `1` | Memory in GB |
| `--disk` | `3` | Disk in GB |
| `--tiers` | false | Auto-create three variants (`--cpu`, `--memory` and `--disk` are ignored): `<name>-small` (1C/1G/10G), `<name>-medium` (2C/4G/30G), `<name>-large` (4C/8G/60G) |
| `--key` | `OWNER_KEY` env | Key of an admin wallet: the app owner or one of `ADMIN_ADDRESSES` |

**Example — single snapshot**

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ snapshot \
  --api    http://<provider-host>:8080 \
  --image  registry:6000/daytona/rust-sandbox:1.0.0 \
  --name   rust-sandbox \
  --cpu    2 \
  --memory 4 \
  --disk   10
```

**Example — tiered snapshots**

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ snapshot \
  --api   http://<provider-host>:8080 \
  --image registry:6000/daytona/rust-sandbox:1.0.0 \
  --name  rust-sandbox \
  --tiers
# → creates rust-sandbox-small, rust-sandbox-medium, rust-sandbox-large
```

Wait for `state: active` (Daytona pulls the image), then users can create sandboxes:

```bash
USER_KEY=0x<hex> go run ./cmd/user/ create \
  --api      http://<provider-host>:8080 \
  --snapshot rust-sandbox
```

---

### `delete-snapshot`

Delete a snapshot by its UUID. The UUID can be found via `provider snapshots` or
the provider dashboard.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ delete-snapshot \
  --api <0g-sandbox-url> \
  --id  <snapshot-uuid>
```

| Flag | Default | Description |
|------|---------|-------------|
| `--api` | `http://localhost:8080` | 0G Sandbox service URL |
| `--id` | (required) | Snapshot UUID (not name) |
| `--key` | `OWNER_KEY` env | Key of an admin wallet: the app owner or one of `ADMIN_ADDRESSES` |

**Example**

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ delete-snapshot \
  --api http://<provider-host>:8080 \
  --id  a1b2c3d4-e5f6-7890-abcd-ef1234567890
```

---

### `snapshots`

List all available snapshots.

```bash
go run ./cmd/provider/ snapshots \
  --api <0g-sandbox-url> \
  --key <hex>                       # or OWNER_KEY
```

Prints the answer of `GET /api/snapshots` as it is. The route is public:
`cmd/user snapshots` shows the same without a key.

---

### `gc-images`

Remove the tags in the internal registry that no snapshot uses any more: registering
a snapshot makes a tag `d-<digest>` of its image, and a deleted snapshot can leave it
behind.

```bash
OWNER_KEY=0x<hex> go run ./cmd/provider/ gc-images \
  --api <0g-sandbox-url> \
  [--dry-run]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--api` | `http://localhost:8080` | 0G Sandbox service URL |
| `--dry-run` | false | List what would be removed and remove nothing |
| `--key` | `OWNER_KEY` env | Key of an admin wallet: the app owner or one of `ADMIN_ADDRESSES` |

---

## `cmd/user` — User Operations

### Chain subcommands

These interact directly with the settlement contract on-chain.

---

#### `balance`

Show a user's on-chain wallet balance. With `--provider`, also shows the contract balance for that provider, last nonce, and the provider's total accumulated earnings.

```bash
go run ./cmd/user/ balance \
  (--key <hex> | --address <wallet-address>) \
  [--provider <provider-address>] \
  [--rpc      <rpc-url>] \
  [--contract <proxy-address>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--key` | `USER_KEY` env | User private key; address is derived from it |
| `--address` | — | Wallet address to check (alternative to `--key`) |
| `--provider` | — | If set, shows contract balance, nonce, and provider total earnings |

> `--key` or `--address` is required. `--provider` is strongly recommended — without it only the native wallet balance is shown.

**Example**

```bash
USER_KEY=0x<hex> go run ./cmd/user/ balance \
  --provider 0xB831371eb2703305f1d9F8542163633D0675CEd7
```

```
Address:          0xdAc113A24f4c7c57792B67127D99Fdda258e1023
Wallet balance:   10000000000000000 neuron  (0.010000 0G)  ← for gas
Contract balance: 9000000000000000 neuron   (0.009000 0G)  ← for sandbox (provider 0xB831...)
Nonce (vs provider): 3
Provider earnings: 50000000000000000 neuron  (0.050000 0G)  ← provider's total, all users
```

---

#### `deposit`

Deposit 0G tokens into the settlement contract to fund sandbox usage.

```bash
go run ./cmd/user/ deposit \
  --provider <provider-address> \
  [--key      <hex>] \
  [--amount   <float-0g>] \
  [--rpc      <rpc-url>] \
  [--contract <proxy-address>] \
  [--chain-id <chain-id>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--provider` | (required) | Provider address to deposit for |
| `--key` | `USER_KEY` env | User private key |
| `--amount` | `0.01` | Amount to deposit **in 0G** (e.g. `0.01` = 10¹⁶ neuron) |

**Example**

```bash
USER_KEY=0x<hex> go run ./cmd/user/ deposit \
  --provider 0xB831371eb2703305f1d9F8542163633D0675CEd7 \
  --amount 0.1
```

```
User:     0xdAc113A24f4c7c57792B67127D99Fdda258e1023
Provider: 0xB831371eb2703305f1d9F8542163633D0675CEd7
Amount:   0.100000 0G (100000000000000000 neuron)
Contract: 0x24cD979DBd0Ae924a3f0c832a724CF4C58E5C210

[1/1] Deposit...
      tx: 0x...
      confirmed ✓

New balance (for provider 0xB831...): 100000000000000000 neuron  (0.100000 0G)
```

---

#### `acknowledge`

Acknowledge (or revoke) the provider's TEE identity. Required once per
`(user, app)` before creating sandboxes against that provider. The call
itself targets TappRegistry's `acknowledgeApp(appId)`; the CLI first resolves
`appId` from `sandbox.services(provider)` and prints both the commercial
terms (URL/prices/createFee from SandboxServing) and the trust root
(composeHash/imageHashes/active TEE nodes from TappRegistry) before
prompting.

```bash
go run ./cmd/user/ acknowledge \
  --provider <provider-address> \
  [--tapp    <tapp-registry-address>] \
  [--key     <hex>] \
  [--revoke] \
  [--yes] \
  [--rpc     <rpc-url>] \
  [--contract <proxy-address>] \
  [--chain-id <chain-id>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--provider` | (required) | Sandbox-service provider address |
| `--tapp` | `TAPP_REGISTRY` env, else the one the settlement contract names | TappRegistry contract address |
| `--key` | `USER_KEY` env | User private key |
| `--revoke` | false | Revoke instead of acknowledge (calls `revokeAcknowledgement`) |
| `--yes` | false | Skip the interactive `[y/N]` prompt (use in scripts) |

**Example**

```bash
USER_KEY=0x<hex> go run ./cmd/user/ acknowledge \
  --provider 0x<provider>
```

```
== Provider commercial terms (SandboxServing 0x...) ==
  URL:           http://<provider-host>:8082
  AppId:         my-sandbox-app
  Create fee:    60000000000000000 neuron  (0.060000 0G per sandbox)
  CPU price:     1000000000000000 neuron/CPU/min
  Mem price:     500000000000000 neuron/GB/min

== Trust root (TappRegistry 0x...) ==
  App owner:     0xea69...1837
  Provider node: 0x59d1...44dd   (active node of this app ✓)
  Registered:    2026-06-02T03:14:48Z
  Ack version:   0
  Compose hash:  0x...
  Volumes hash:  0x...
  Image hashes:  (11)
                 sha256:c12037...
                 ...
  Active TEE nodes (1):
    0x0EB3...DB8
      teeUrl: http://<tapp-server>:50051

User:            0xdAc113A24f4c7c57792B67127D99Fdda258e1023
Current ack:     false

→ tapp.acknowledgeApp("my-sandbox-app")   on chain 16602
Proceed? [y/N]: y
      tx: 0x...
      confirmed ✓
```

For a KMS provider the second line is `Provider: 0x… (the app's KMS key, bound to this
app instance ✓)`. A provider that is neither is refused with `trust mismatch`.

> Whenever the provider triggers a TEE node change (via `tapp-cli`) or a
> price update in SandboxServing, the app's `ackVersion` bumps in
> TappRegistry and every user's prior ack becomes stale — they must call
> `acknowledge` again.

---

#### `providers`

List the providers registered at the settlement contract, with their URLs and prices.
One that has removed its service, or whose node is no longer active, is left out. Reads
the chain only, from the contract's first block, which can take a minute; no key is
needed.

```bash
go run ./cmd/user/ providers \
  [--rpc      <rpc-url>] \
  [--contract <proxy-address>]
```

```
Found 1 provider(s) on-chain:

[1] 0x59d1...44dd
    URL:         https://<provider-host>
    Create fee:  0.0600 0G
    CPU price:   0.000017 0G/CPU/sec  (0.0010 0G/CPU/min)
    Mem price:   0.000008 0G/GB/sec   (0.0005 0G/GB/min)
    AppId:       my-sandbox-app

# To use this provider:
export PROVIDER=0x59d1...44dd
export API=https://<provider-host>
```

The two `export` lines come only when there is exactly one provider.

---

### API subcommands

These call the billing proxy over HTTP using EIP-191 signed requests.
All take `--api` — the URL of a provider **or** of an account broker, by default
`http://localhost:8080` — and the user's private key (`listings` and `snapshots`
need no key).

Every subcommand that takes `--api` also takes `--tls-pin` (or the
`USER_TLS_PIN` environment variable): the SHA-256 of the server's TLS public
key (SPKI), hex, with or without `0x`, several pins separated by commas.
A deployed account broker serves its own attested TLS certificate, which no
public authority signed: name its key with `--tls-pin` — the value comes from
the scan, as the TLS key of the broker's app id — or the connection is
refused. A wrong pin is refused with `the server's TLS key is not the pinned
one`. Without the flag the certificate is checked against the public
authorities as usual; the check is never skipped.

Authentication uses three HTTP headers injected automatically by the CLI:

| Header | Content |
|--------|---------|
| `X-Wallet-Address` | User's Ethereum address |
| `X-Signed-Message` | Base64-encoded JSON `{action, body_sha256, expires_at, nonce, payload, provider, resource_id}`: the signature holds for this request at this provider only ([API_REFERENCE.md](API_REFERENCE.md#authentication)) |
| `X-Wallet-Signature` | EIP-191 signature over the message |

---

#### `create`

Create a new sandbox. Against a provider this requires sufficient on-chain
balance and prior `acknowledge`; against an account broker the 0G account pays.

```bash
go run ./cmd/user/ create \
  --api        <0g-sandbox-url> \
  --snapshot   <snapshot-name> \      # at an account broker also --image-hash
  [--key       <hex>] \
  [--name      <display-name>] \
  [--sealed [--seal-id <64-hex>]] \
  [--ports     <port,port,…>] \
  [--env       KEY=VALUE]…
```

| Flag | Default | Description |
|------|---------|-------------|
| `--api` | `http://localhost:8080` | 0G Sandbox service URL (a provider or an account broker) |
| `--key` | `USER_KEY` env | User private key |
| `--tls-pin` | `USER_TLS_PIN` env | SHA-256 of the server's TLS public key (see API subcommands) |
| `--snapshot` | — | Snapshot the sandbox is made from; its CPU, memory and disk are the sandbox's. Required, unless `--image-hash` is given |
| `--name` | — | Sandbox display name; no `.` in it |
| `--env` | — | Environment variable `KEY=VALUE` for the container; repeatable. A sealed sandbox takes [a few names only](API_REFERENCE.md#post-apisandbox--create-sandbox) |
| `--image-hash` | — | Account broker only: a snapshot that runs this image (`sha256:<64 hex>`), whatever the provider calls it |
| `--sealed-only` | `false` | Account broker only: only providers that take nothing but sealed sandboxes |
| `--region` | — | Account broker only: regions the provider must claim, comma-separated (e.g. `eu-west,us-east`) |
| `--provider-app` | — | Account broker only: create on this provider app id |
| `--providers` | — | Account broker only: provider app ids the broker may choose from, comma-separated |
| `--max-hourly-usd` | — | Account broker only: refuse a sandbox that costs more than this per hour, in US dollars; exact to six decimals (`0.1` = 100000 micro-dollars). Zero, negative, or finer values are refused before anything is sent |
| `--size` | — | Account broker only: the exact size the sandbox must have, `cpu,mem_gb,disk_gb` (e.g. `2,4,10`) |
| `--on-behalf-of` | — | Account broker only: order for this address, through a [`grant`](#grant) it gave |
| `--sealed` | `false` | Create a sealed sandbox: injects TEE attestation, blocks SSH and toolbox access |
| `--seal-id` | random | With `--sealed`: the seal id to use, 64 hex characters |
| `--ports` | — | Comma-separated public port allowlist (e.g. `8080,3000`). Only these ports are publicly reachable; all others require preview auth. Empty = no port is public, of a sealed sandbox only 8080. Max 16; system ports 22222/2280/33333 rejected; immutable after create; a list for a sealed sandbox must include 8080 |

Each broker flag sends exactly its own field: a flag that is not given sends
nothing. A create answered by a broker prints, before the JSON, one line with
what it chose: `Provider <id>, $0.0829 per hour`.

**Example**

```bash
# Standard sandbox
USER_KEY=0x<hex> go run ./cmd/user/ create --api http://<provider>:8080 --snapshot <name>

# Sealed sandbox (SSH/toolbox blocked; TEE attestation injected)
USER_KEY=0x<hex> go run ./cmd/user/ create --api http://<provider>:8080 --snapshot <name> --sealed

# Only port 8080 publicly reachable; 9090 etc. fall back to preview auth
USER_KEY=0x<hex> go run ./cmd/user/ create --api http://<provider>:8080 --snapshot <name> --ports 8080
```

With `--ports`, the create response echoes `publicPorts` (confirmation the
provider's Daytona supports it — providers on stock Daytona reject such
creates with 502) and includes ready-to-use URLs:

```json
{
  "id": "54a4c0ee-…",
  "publicPorts": [8080],
  "preview_urls": { "8080": "http://8080-54a4c0ee-….<PROXY_DOMAIN>" }
}
```

---

#### `list`

List your sandboxes (filtered by owner — you only see your own).

```bash
go run ./cmd/user/ list \
  --api  <0g-sandbox-url> \
  [--key <hex>] \
  [--on-behalf-of <address>]        # account broker only: what your app ordered for it
```

**Example**

```bash
USER_KEY=0x<hex> go run ./cmd/user/ list --api http://<provider-host>:8080
```

```json
{
  "id": "9c1d0f45-d7da-485d-8c70-e7f928491c00",
  "labels": { "daytona-owner": "0xdAc113..." },
  "state": "started"
}
```

---

#### `start`

Start a stopped or archived sandbox. Against a provider the balance has to cover one
billing period.

```bash
go run ./cmd/user/ start \
  --api  <0g-sandbox-url> \
  --id   <sandbox-id> \
  [--key <hex>]
```

The command answers as soon as the start is accepted; `list` shows when the state is
`started`. An archived sandbox takes longer: its files are restored first.

---

#### `stop`

Stop a running sandbox. Its owner can stop it, a wallet with a [`grant`](#grant), and
at a provider also an admin.

```bash
go run ./cmd/user/ stop \
  --api  <0g-sandbox-url> \
  --id   <sandbox-id> \
  [--key <hex>]
```

**Example**

```bash
USER_KEY=0x<hex> go run ./cmd/user/ stop \
  --api http://<provider-host>:8080 \
  --id  9c1d0f45-d7da-485d-8c70-e7f928491c00
```

---

#### `delete`

Delete a sandbox and its files, for good. Its owner can delete it, at a provider also an
admin, and at a broker an app with a [`grant`](#grant) for it.

```bash
go run ./cmd/user/ delete \
  --api  <0g-sandbox-url> \
  --id   <sandbox-id> \
  [--key <hex>]
```

---

#### `exec`

Run a command in a running sandbox and print its output. Not for a sealed sandbox.

```bash
go run ./cmd/user/ exec \
  --api      <0g-sandbox-url> \
  --id       <sandbox-id> \
  --cmd      "<command>" \
  [--timeout 30] \                 # seconds
  [--key     <hex>]
```

The sandbox's shell runs the command, so pipes, `&&` and variables work; standard
output and errors come together. The exit code of the command is the exit code of the
tool.

---

#### `toolbox`

Call any other route of the sandbox's toolbox (files, git, processes). Not for a
sealed sandbox.

```bash
go run ./cmd/user/ toolbox \
  --api     <0g-sandbox-url> \
  --id      <sandbox-id> \
  --action  <path> \               # e.g. files?path=/root, git/status?path=/root/app
  [--method GET] \
  [--body   '<json>'] \
  [--key    <hex>]
```

A JSON answer is printed indented, anything else byte for byte.

---

#### `ssh-access`

Get an SSH command for a running sandbox. Not for a sealed sandbox.

```bash
go run ./cmd/user/ ssh-access \
  --api  <0g-sandbox-url> \
  --id   <sandbox-id> \
  [--key <hex>]
```

```
ssh -p 2222 <token>@<provider-host>
Token expires: 2026-12-27T16:00:00.000Z
Password: <token>
```

The token is the user name, and that is all SSH needs. The last two lines go to
stderr; `Password:` repeats the token for tools that insist on one.

---

#### `snapshots`

List the snapshots a sandbox can be created from; no key needed. The prices of a
broker are in [`listings`](#listings).

```bash
go run ./cmd/user/ snapshots \
  --api <0g-sandbox-url>
```

---

#### `listings`

The price list of an account broker (`GET /v1/listings`); no key needed. One
line per provider and snapshot, cheapest first, with what a sandbox from it
costs per hour while it runs. The price is fixed when the sandbox is created: a
later change of the list does not touch it. A provider that offers only sealed
sandboxes says `sealed only`; a suspended one gets one line with its reason and
no price. Pointed at a provider (404/403) the command says that the address is
not an account broker.

```bash
go run ./cmd/user/ listings \
  --api  <broker-url> \
  [--json]
```

```
prov-1  s-small  1 cpu  2 GB mem  10 GB disk  $0.0198 per hour
prov-1  s-base  2 cpu  4 GB mem  10 GB disk  $0.0378 per hour
prov-2  s-big  4 cpu  8 GB mem  50 GB disk  $0.0738 per hour  sealed only
prov-3  suspended: the registry lookup failed
```

`--json` prints the answer of the broker as it is.

---

#### `account`

What your 0G account has at an account broker: what is left, what runs, what it cost.

```bash
go run ./cmd/user/ account \
  --api  <broker-url> \
  [--json] \
  [--on-behalf-of <address>] \
  [--key <hex>]
```

```
Account <account-id>, principal <principal-id>
Wallet: 0xdAc113A24f4c7c57792B67127D99Fdda258e1023
Left: $19.9142
Running: $0.0829 per hour
Spent today: $0.0858
Spent this month: $0.0858
Open sandboxes: 1
  9c1d0f45-d7da-485d-8c70-e7f928491c00  started
```

`--json` prints the answer of the broker as it is. With `--on-behalf-of` an app that
holds a grant asks about its user: it learns whether they may run sandboxes and what is
left, nothing else.

---

#### A worked example against a broker

```bash
# The pin is the SHA-256 of the broker's TLS key, from the scan of the
# broker's app id; a broker serves its own attested certificate.
export USER_TLS_PIN=0x<sha-256-of-the-brokers-tls-key>
export USER_KEY=0x<your-0g-account-key>

BROKER=https://broker.example.org

# 1. What does it offer? No key needed.
go run ./cmd/user/ listings --api $BROKER

# 2. Create through whichever provider is cheapest, but never above
#    $0.20 per hour, on the snapshot s-base.
go run ./cmd/user/ create --api $BROKER --snapshot s-base \
  --max-hourly-usd 0.20
# Provider prov-1, $0.0378 per hour
# Created sandbox: { "id": "sbx-7", … }

# 3. Lifecycle as against a provider; a delete the provider did not
#    confirm yet says so.
go run ./cmd/user/ list --api $BROKER
go run ./cmd/user/ stop --api $BROKER --id sbx-7
go run ./cmd/user/ start --api $BROKER --id sbx-7
go run ./cmd/user/ delete --api $BROKER --id sbx-7
# Deleting sandbox sbx-7: the provider has not confirmed it yet
```

Errors come as one plain sentence with the code behind it: an account without
money, a balance that does not cover the sandbox (what it needs and what is
left), a key that is not accepted, no provider within the limits (how many each
limit excluded), a price that changed in between, or a create that was sent and
not answered (look at `list` in a few minutes before you create again; the
broker removes a sandbox that still appears). `exec`, `toolbox` and `ssh-access`
work through a broker as against a provider, for every key of the account and
for sandboxes that are not sealed. `toolbox` prints a JSON answer indented and
anything else, such as a downloaded file, byte for byte; an answer that breaks
off ends with an error and never as a short file.

---

#### `grant`

Grant another wallet address the right to start and stop your sandboxes. The grant replaces any existing grant for the same grantee.
At a broker the grantee is one of the apps it names (`grantee_apps` in its `/api/info`), it may also create and delete, and the grant
needs an end. The app then orders with `create`, `list` and `account`, each with `--on-behalf-of <your address>`; only a broker takes that flag.

```bash
go run ./cmd/user/ grant \
  --api         <0g-sandbox-url> \
  --grantee     <wallet-address> \
  [--actions    start,stop] \
  [--valid-until <unix-seconds>] \
  [--key <hex>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--grantee` | — (required) | The wallet address being granted rights |
| `--actions` | `start,stop` | Comma-separated subset of `start`, `stop`; at a broker also `create`, `delete` |
| `--valid-until` | `0` | Grant end as unix seconds; `0` means no end, which a broker does not take: there at most 366 days ahead |

---

#### `grants`

List your own grants (expired ones are left out).

```bash
go run ./cmd/user/ grants \
  --api  <0g-sandbox-url> \
  [--key <hex>]
```

---

#### `revoke-grant`

Revoke a grantee's rights. Revoke again reports `{"revoked":false}`.

```bash
go run ./cmd/user/ revoke-grant \
  --api     <0g-sandbox-url> \
  --grantee <wallet-address> \
  [--key <hex>]
```

---

## Onboarding Flow

Complete flow for a new user to start using sandboxes:

```bash
# 1. Fund your wallet with 0G on testnet (faucet or transfer)

# 2. Deposit into the settlement contract (--provider required)
USER_KEY=0x<hex> go run ./cmd/user/ deposit \
  --provider 0x<provider-address> \
  --amount 0.1

# 3. Acknowledge the provider's trust root (lives in TappRegistry).
#    CLI prints prices + composeHash + active TEE nodes, then prompts.
USER_KEY=0x<hex> go run ./cmd/user/ acknowledge \
  --provider 0x<provider-address>

# 4. Choose a snapshot and create a sandbox
go run ./cmd/user/ snapshots --api http://<0g-sandbox>:8080
USER_KEY=0x<hex> go run ./cmd/user/ create --api http://<0g-sandbox>:8080 --snapshot <name>

# 5. List your sandboxes
USER_KEY=0x<hex> go run ./cmd/user/ list --api http://<0g-sandbox>:8080

# 6. Stop when done
USER_KEY=0x<hex> go run ./cmd/user/ stop \
  --api http://<0g-sandbox>:8080 \
  --id  <sandbox-id>
```
