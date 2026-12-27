# 0G Sandbox — SDK & API Reference

> 中文版：[API_REFERENCE.zh.md](API_REFERENCE.zh.md)

> Billing proxy that authenticates users via EIP-191 wallet signatures, manages Daytona sandboxes,
> and settles usage fees on-chain in 0G tokens.

---

## Table of Contents

1. [Quick Start](#quick-start)
2. [Authentication](#authentication)
3. [HTTP API Reference](#http-api-reference)
4. [Toolbox API (Remote Execution)](#toolbox-api-remote-execution)
5. [CLI Reference](#cli-reference)
6. [On-Chain Contract API](#on-chain-contract-api)
7. [Data Types & Objects](#data-types--objects)
8. [Error Reference](#error-reference)
9. [Billing Concepts](#billing-concepts)

---

## Quick Start

### 1. Deposit funds on-chain

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ deposit \
  --provider 0x<provider-address> \
  --amount 0.01 \
  --rpc https://evmrpc-testnet.0g.ai \
  --contract 0x<contract-address>
```

### 2. Acknowledge the TEE signer

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ acknowledge \
  --provider 0x<provider-address> \
  --rpc https://evmrpc-testnet.0g.ai \
  --contract 0x<contract-address>
```

### 3. Create a sandbox

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ create \
  --api http://<0g-sandbox>:8080 \
  --snapshot <snapshot-name>        # one of: go run ./cmd/user/ snapshots --api …
```

### 4. Run a command in the sandbox

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ exec \
  --api http://<0g-sandbox>:8080 \
  --id <sandbox-id> \
  --cmd "python3 --version"
```

---

## Authentication

All `/api/` endpoints (except public ones) require three HTTP headers derived from an
**EIP-191** wallet signature.

### Required Headers

| Header | Format | Description |
|--------|--------|-------------|
| `X-Wallet-Address` | `0x<hex>` | Your Ethereum wallet address |
| `X-Signed-Message` | Base64 string | The signed request object, JSON-encoded then base64'd |
| `X-Wallet-Signature` | `0x<hex>` | 65-byte ECDSA signature (R\|\|S\|\|V, V in {27,28}) |

### Signed Request Object

Construct this JSON object and serialize it **with fields in this order**:

```json
{
  "action":      "POST:/api/sandbox",
  "body_sha256": "0x6f2a…",
  "expires_at":  1709500000,
  "nonce":       "a3f8c2d1e4b7069512345678abcdef01",
  "payload":     {},
  "provider":    "0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e",
  "resource_id": ""
}
```

| Field | Type | Rules |
|-------|------|-------|
| `action` | string | `METHOD:path` of the request: uppercase method, the API path as the provider receives it (`/api/...`), plus `?query` when the request has one — e.g. `POST:/api/sandbox/<id>/stop`. Legacy clients signed a verb (`create`, `list`, …); that form is only accepted on messages without `body_sha256`. |
| `body_sha256` | string | `0x`-hex SHA-256 of the exact body bytes sent — of zero bytes when there is no body (`0xe3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`). Binds the signature to this one request: the server rejects it with `401` if `action` or the hash does not match what arrived. Omit only in legacy-compatible messages. |
| `expires_at` | int64 | Unix timestamp (seconds). Must be `> now` and `≤ now + 5 minutes`. |
| `nonce` | string | 32-char hex (16 random bytes). Each nonce is accepted only once (stored in Redis until expiry). |
| `payload` | JSON | Informational — not verified (the body is bound by `body_sha256`). Send the JSON body or `{}`. |
| `provider` | string | The **destination provider's on-chain address** (`provider_address` from `GET /api/info`). Binds the signature to that provider so a captured request cannot be replayed at another one. **Omit the key entirely** (not `""`) for legacy-compatible unbound messages. |
| `resource_id` | string | Sandbox ID for resource-specific operations; empty string for `create` / `list`. When set, it must equal the `:id` in the request path. |

> **Migration — `AUTH_STRICT`.** Servers currently accept messages without
> `provider` (and without `resource_id` on `:id` routes) for compatibility with
> clients that predate the binding. Once a provider sets `AUTH_STRICT=true`,
> such messages are rejected with `401 {"error": "signed message must include
> the provider address"}` — third-party clients must add both fields (in the
> alphabetical position shown above, since the signature covers the exact
> bytes). All first-party clients (cmd/user, cmd/provider, TS SDK ≥ the version
> shipping this change, web UIs) already send them.

> **Migration — `AUTH_REQUIRE_REQUEST_BINDING`.** A message that carries
> `body_sha256` is always checked against the request, whatever the server
> mode. Messages without it are still accepted for older clients until a
> provider sets `AUTH_REQUIRE_REQUEST_BINDING=true`; from then on they are
> rejected with `401 {"error": "signed message must bind the request (action
> METHOD:path and body_sha256)"}`. This is separate from `AUTH_STRICT`, so a
> provider already running strict keeps working with provider-bound clients
> that predate request binding. All first-party clients send the binding.

### Signing Algorithm

```
1. Build the SignedRequest JSON object (fields in order as shown above)
2. Serialize to UTF-8 JSON bytes  →  msgBytes
3. Compute EIP-191 hash:
     prefix = "\x19Ethereum Signed Message:\n" + len(msgBytes)   (decimal, not hex)
     hash   = keccak256(prefix + msgBytes)
4. ECDSA sign hash with your private key
5. Append V: sig = R||S||V where V ∈ {27, 28}  (add 27 if go-ethereum returns 0/1)
6. X-Signed-Message  = base64StdEncode(msgBytes)
   X-Wallet-Signature = "0x" + hex(sigBytes)
   X-Wallet-Address   = checksumHex(publicKeyToAddress(privKey))
```

### Go Implementation

```go
import (
    "crypto/rand"
    "crypto/sha256"
    "encoding/base64"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "time"

    "github.com/ethereum/go-ethereum/crypto"
)

type signedRequest struct {
    Action     string          `json:"action"`
    BodySHA256 string          `json:"body_sha256"`
    ExpiresAt  int64           `json:"expires_at"`
    Nonce      string          `json:"nonce"`
    Payload    json.RawMessage `json:"payload"`
    Provider   string          `json:"provider,omitempty"`
    ResourceID string          `json:"resource_id"`
}

// path is the API path ("/api/...", query included); body the exact bytes
// that will be sent (nil for none).
func signRequest(privKey *ecdsa.PrivateKey, provider, method, path, resourceID string, body []byte) (xSignedMessage, xSignature, xWalletAddr string) {
    addr := crypto.PubkeyToAddress(privKey.PublicKey)

    nonceBuf := make([]byte, 16)
    rand.Read(nonceBuf)
    bodySum := sha256.Sum256(body)

    req := signedRequest{
        Action:     method + ":" + path,
        BodySHA256: "0x" + hex.EncodeToString(bodySum[:]),
        ExpiresAt:  time.Now().Add(3 * time.Minute).Unix(),
        Nonce:      hex.EncodeToString(nonceBuf),
        Payload:    json.RawMessage(`{}`),
        Provider:   provider,
        ResourceID: resourceID,
    }
    msgBytes, _ := json.Marshal(req)

    prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(msgBytes))
    hash := crypto.Keccak256([]byte(prefix), msgBytes)

    sigBytes, _ := crypto.Sign(hash, privKey)
    sigBytes[64] += 27 // normalize V

    return base64.StdEncoding.EncodeToString(msgBytes),
        "0x" + hex.EncodeToString(sigBytes),
        addr.Hex()
}
```

### JavaScript / ethers.js Implementation

```js
import { ethers } from "ethers";

// path: API path ("/api/...", query included); bodyStr: the exact body sent ("" for none).
async function signRequest(wallet, provider, method, path, resourceId, bodyStr = "") {
  const nonce = ethers.hexlify(ethers.randomBytes(16)).slice(2); // 32 hex chars
  const expiresAt = Math.floor(Date.now() / 1000) + 180; // 3 min

  const req = {
    action: `${method}:${path}`,
    body_sha256: ethers.sha256(ethers.toUtf8Bytes(bodyStr)),
    expires_at: expiresAt,
    nonce,
    payload: {},
    provider,
    resource_id: resourceId,
  };
  const msgBytes = new TextEncoder().encode(JSON.stringify(req));

  // ethers.signMessage prepends the EIP-191 prefix automatically
  const signature = await wallet.signMessage(msgBytes);

  return {
    "X-Wallet-Address":   wallet.address,
    "X-Signed-Message":   btoa(String.fromCharCode(...msgBytes)),
    "X-Wallet-Signature": signature,
  };
}

// Usage
const wallet = new ethers.Wallet("0x<private-key>");
const body = JSON.stringify({ snapshot: "0g-ubuntu22" });
const headers = await signRequest(wallet, "0x<provider_address>", "POST", "/api/sandbox", "", body);
const resp = await fetch("http://<proxy>/api/sandbox", {
  method: "POST",
  headers: { ...headers, "Content-Type": "application/json" },
  body,
});
```

---

## HTTP API Reference

### Public Endpoints (no auth)

#### `GET /healthz`
Liveness probe.
```json
{ "ok": true }
```

#### `GET /api/info`
Server configuration and pricing.
```json
{
  "contract_address":     "0x...",
  "provider_address":     "0x...",
  "provider_key_source":  "kms",
  "node_address":         "0x...",
  "provider_endorsement": "0x...",
  "provider_key_material":"70726f7669646572",
  "provider_in_evidence": true,
  "owner_address":        "0x...",
  "app_id":               "0g-sandbox-provider",
  "chain_id":             16602,
  "rpc_url":              "https://evmrpc-testnet.0g.ai",
  "create_fee":           "60000000000000000",
  "compute_price_per_sec":"0",
  "voucher_interval_sec": 60,
  "min_balance":          "60000000000000000",
  "sealed_only":          false
}
```

> `compute_price_per_sec` is the flat-rate fallback; it is `"0"` when per-resource pricing
> (`price_per_cpu_per_min` / `price_per_mem_gb_per_min`) is configured on-chain.
> `min_balance` = `create_fee + compute_price_per_sec × voucher_interval_sec`.
>
> `sealed_only` reflects the provider's `SEALED_ONLY` env. When `true`, every create
> request that doesn't set `"sealed": true` is rejected with HTTP 400.
>
> `provider_address` is the address to deposit to, acknowledge and bind requests to.
> `provider_key_source` says what it is:
> - **`local`:** the node's TEE signer, also `node_address`. It changes whenever
>   tapp-server restarts.
> - **`kms`:** the app's KMS key, the same on every boot and every node of the app.
>   `node_address` is then the node's TEE signer, which TappRegistry lists. Three more
>   fields appear:
>   - `provider_endorsement`: that node's signature for `addOrUpdateKmsService`.
>   - `provider_key_material`: the KMS material, hex of `provider`.
>   - `provider_in_evidence`: whether tapp explicitly confirmed the measured app
>     signer. Verify the `app_signer` entry in `runtime_data.identities`, derive
>     `provider_address` from its compressed secp256k1 public key, and check that
>     its `key_ref` occurs in `runtime_data.key_commitments` and the replayed event log.

#### `GET /api/attestor-tls`
The attestor's current TLS SPKI pins, signed by this provider's key. Sealed containers
fetch it through the attestor's relay and accept the attestor's TLS only from a pinned
key. Field order is fixed; the body is compact JSON with no trailing newline (shown
expanded here).
```json
{
  "version":          3,
  "chain_id":         16602,
  "registry_address": "0x79d11d8d71784dfed781124e219ad3c62b3a17f6",
  "tls_spki_sha256":  ["2b4d268f…b933", "2bffeb0c…501c"],
  "issued_at":        1793318460,
  "expires_at":       1793318748,
  "signature":        "0x0d07…0e851c"
}
```

| Field | Description |
|-------|-------------|
| `chain_id`, `registry_address` | EIP-712 domain scope: the provider's chain and TappRegistry |
| `tls_spki_sha256` | 1–16 SHA-256 hashes of the attestor's TLS SubjectPublicKeyInfo; lowercase hex without `0x`, strictly ascending |
| `issued_at`, `expires_at` | Unix seconds; `issued_at < expires_at <= issued_at + 300` |
| `signature` | EIP-712 `AttestorTLS(bytes32[] tlsSpkiSha256,uint64 issuedAt,uint64 expiresAt)` signature by `provider_address`, domain `0G Sandbox AttestorTLS` version `3` |

- **`200`:** the signed statement. Every caller gets the same bytes until the statement nears expiry.
- **`429`:** `{"error":"too many requests"}` with `Retry-After: 1`. A cached statement is served without a rate-limit token. Only requests that would wait for a running refresh share one limit across all callers (20 requests/s, burst 50); a request beyond it gets `429` only when no servable statement is cached.
- **`503`:** `{"error":"attestor tls unavailable"}`. Without `ATTESTOR_APP_ID` and
  `PROVIDER_KEY_SOURCE=kms` this is the only answer. Otherwise it carries
  `Retry-After: 5` and means no statement with more than 5 s of validity is available,
  for example because the attestor app was re-registered or transferred and awaits
  re-authorization ([APP_IDENTITY.md](APP_IDENTITY.md)).

Every response carries `Cache-Control: no-store`. Signing and caching rules:
[APP_IDENTITY.md](APP_IDENTITY.md#attestor-tls-statement-get-apiattestor-tls).

#### `GET /api/providers`
On-chain service data for the provider this billing instance serves (the
provider key's address, derived at runtime — see `provider_key_source` above). Returns an array — currently a
single entry — read live from `SandboxServing.services`. Returns `[]` if that
provider has no active service registration (e.g. after `removeService`).
```json
[
  {
    "address":                "0x...",
    "url":                    "https://...",
    "app_id":                 "0g-sandbox-provider-testnet",
    "price_per_cpu_per_min":  "1000000000000000",
    "price_per_cpu_per_sec":  "16666666666666",
    "price_per_mem_gb_per_min":"500000000000000",
    "price_per_mem_gb_per_sec":"8333333333333",
    "create_fee":             "60000000000000000"
  }
]
```
All monetary amounts are in **neuron** (1 0G = 10¹⁸ neuron).

> **Multi-provider discovery (marketplace):** the broker exposes its own
> `GET /api/providers` backed by an on-chain indexer that scans `ServiceUpdated`
> events and lists **all live providers** — filtered against TappRegistry so a
> provider only appears while it is still the current owner of its `appId`
> (deregistered / superseded providers are dropped). Use the broker endpoint
> for a market view; this billing endpoint only reports its own provider.

#### `GET /api/snapshots`
The provider's snapshots: what a sandbox can be created from.
```json
[
  {
    "id":         "d84f3918-...",
    "name":       "ubuntu-2c",
    "imageName":  "registry:6000/daytona/ubuntu:d-09cf0b5747d6a069",
    "state":      "active",
    "cpu":        2,
    "mem":        4,
    "disk":       10,
    "image_hash": "sha256:..."
  }
]
```
`cpu` is in cores, `mem` and `disk` in GB; they are what a sandbox from it gets and is
billed for. `image_hash` is the content digest of the image, the one a sealed container's
certificate attests; it is empty while the image cannot be read.

#### `GET /api/sandbox_list?wallet=0x…`
The sandboxes of one wallet at this provider. `400` without `wallet`.

#### `GET /api/registry/images`
The images in the provider's internal registry, as `registry:6000/<name>:<tag>`.

#### `GET /api/events` — Settlement events
The `VoucherSettled` events of the settlement contract, newest first.

**Query params:** `since` (unix seconds; default and `0`: the last 7 days; at most 31 days
back), `page` (from `0`), `page_size` (default `50`, at most `500`). The answer names the
`since` and the `page_size` it used.

The chain is read for one caller at a time: `503` when the turn does not come within a
minute, `502` when the chain could not be read.

**Response `200`:**
```json
{
  "current_block": 7700000,
  "since":         1708895200,
  "total":         1,
  "page":          0,
  "page_size":     50,
  "events": [
    {
      "user":      "0x...",
      "provider":  "0x...",
      "total_fee": "60001200",
      "nonce":     "42",
      "status":    "SUCCESS",
      "tx_hash":   "0x...",
      "block":     7654321,
      "timestamp": 1709500000
    }
  ]
}
```

---

### Balance (auth required)

#### `GET /api/balance` — What the caller can spend

**Headers:** auth headers (action = `"GET:/api/balance"`, resource_id = `""`)

**Response `200`:**
```json
{
  "provider":           "0x...",
  "balance":            "100000000000000000",
  "reserved":           "0",
  "outstanding_debt":   "0",
  "pending_settlement": "4000000000000000",
  "available":          "96000000000000000"
}
```

| Field | Meaning (all in neuron) |
|---|---|
| `balance` | On-chain balance at this provider |
| `reserved` | Held by creates and starts that are under way |
| `outstanding_debt` | Charges the balance could not pay; they wait for a deposit |
| `pending_settlement` | Charges that are not on the chain yet |
| `available` | `balance` less the other three, never below 0. Creates and starts go by it |

---

### Sandbox Endpoints (auth required)

#### `POST /api/sandbox` — Create sandbox

**Headers:** auth headers (action = `"POST:/api/sandbox"`, resource_id = `""`)

**Body:**
```json
{
  "snapshot":    "ubuntu-2c",
  "sealed":      false,
  "publicPorts": [8080, 3000]
}
```
Only `snapshot` is required. Custom resources (`image`, `cpu`, `memory`, `disk`, `gpu`, `class`, `buildInfo`, in any letter case) are refused with **400**: the billed spec always comes from the snapshot record. Field names are read exactly as written: a body with two names that differ only by case (`"Snapshot"`, or `"ſnapshot"` with U+017F) is refused with **400**, and so is any spelling of `snapshot` other than `snapshot`.

The body may carry only these top-level fields (in any letter case): `snapshot`, `name`, `env`, `labels`, `sealed`, `seal_id`, `publicPorts`, `user`, `target`, `networkBlockAll`, `networkAllowList`, `public`, `autoStopInterval`, `autoArchiveInterval`, `autoDeleteInterval` and `volumes`. Any other field, such as `linkedSandbox` or `gpuType`, is refused with **400**. Whatever the caller sends, the provider sets `public` (see below), `autoStopInterval` = 0, `autoArchiveInterval` = 60 and `autoDeleteInterval` = -1 (never), and removes `volumes`. A `name` that contains `.` is refused with **400**: Daytona uses sandbox names as DNS aliases between linked sandboxes, and a dotted name could stand for a public hostname.

| Field | Type | Description |
|-------|------|-------------|
| `snapshot` | string | Snapshot name or id to create from |
| `name` | string | Display name; must not contain `.` |
| `sealed` | bool | If `true`, creates a sealed sandbox (see below) |
| `publicPorts` | int[] | Public port allowlist: only these ports are publicly reachable via the preview proxy; all others fall back to preview auth (owner tokens still work). Omit = no port is public, of a sealed sandbox only 8080. Max 16 entries, range 1-65535, system ports 22222/2280/33333 rejected, immutable after create. A list for a sealed sandbox must include 8080 |

**Per-port public preview** (`"publicPorts": [...]`):
- Requires the provider to run the 0g-daytona fork images; against stock
  Daytona the request fails with **502** (`publicPorts is not supported by
  this provider's Daytona backend`) and no sandbox is left running
- The `200` response echoes `publicPorts` and adds
  `preview_urls: {"8080": "http://8080-<id>.<PROXY_DOMAIN>"}`
- Non-listed ports answer with a **307 redirect** to the provider's OIDC
  endpoint (effectively blocked for public callers)

**Sealed sandboxes** (`"sealed": true`):
- Resolves `snapshot` to exactly one snapshot record, by name or id, and forwards that record's id to Daytona. A reference that could name more than one record (two records with that name, or a record whose id is another record's name) is refused with **400**
- Resolves the image to its content digest via the internal registry (hard failure if unresolvable)
- Refuses (**400**) a snapshot that does not run its image's own entrypoint: one whose record names an entrypoint other than the image config's, or one built from a Dockerfile (`buildInfo`). The certificate attests only the image digest. Daytona fills a record's `entrypoint` from the image when the snapshot was created without one
- Refuses (**400**) a snapshot whose runner image (the record's `ref`, the copy Daytona starts) has an image config digest other than the certified manifest's, or that has no `ref` yet; **422** when either image cannot be read. See [APP_IDENTITY.md](APP_IDENTITY.md#sealed-container-certificate-v3)
- Generates an ephemeral secp256k1 keypair as the container's signing identity
- Accepts only these caller `env` keys, the ones the sealed runtime reads from its attestor: `ATTESTOR_URL`, `SEAL_BOOT_TICKET`, `SEAL_SECRET_ENV`, `API_KEY`, `CHAIN_RPC_URL`, `AGENTIC_ID_ADDR`, `VERIFIED_FEEDBACK_ADDR`, `INDEXER_URL` and `AGENT_FRAMEWORK`. Removes every caller `env` key that starts with `SANDBOX_`, and refuses (**400**) any other key, such as `BASH_ENV`, `LD_PRELOAD` or `SSL_CERT_FILE`. Unsealed creates keep any `env`. The provider's runner must start the image entrypoint without the Daytona daemon (`USE_SNAPSHOT_ENTRYPOINT=true`); see [APP_IDENTITY.md](APP_IDENTITY.md#sealed-container-certificate-v3)
- Injects `SANDBOX_SEAL_KEY` (private key; stripped from responses), `SANDBOX_SEAL_ATTESTATION` (v3 certificate: `version`, `chain_id`, `registry_address`, `app_id`, `registered_at`, `seal_id`, `pubkey`, `image_hash`, `ts`, EIP-712 `signature` by the provider key; see [APP_IDENTITY.md](APP_IDENTITY.md#sealed-container-certificate-v3)) and, when the provider sets `PROXY_DOMAIN`, `SANDBOX_PROXY_DOMAIN`
- Sets labels `0g-sealed: "true"` and `0g-seal-id: <64-char hex>`
- **Blocks SSH and toolbox access** for the sandbox's lifetime

**Provider-side `SEALED_ONLY=true`:** when the operator sets this env on the
billing server, every create request **without** `"sealed": true` is rejected
with HTTP 400 (`{"error": "this provider only accepts sealed sandboxes; set \"sealed\": true in the create request"}`). Check `GET /api/info`'s `sealed_only` field upfront to know.

**Response `200`:** Sandbox object (see [Data Types](#data-types--objects))

**Response `402`:** TEE signer not acknowledged, or the balance is too low:
```json
{
  "error":              "insufficient balance",
  "available":          "1000000000000000",
  "required":           "63999999999999840",
  "outstanding_debt":   "0",
  "pending_settlement": "0"
}
```

**Billing:** Charges the create fee and the first billing period; `available` (see
[`GET /api/balance`](#get-apibalance--what-the-caller-can-spend)) has to cover both. See [Minimum Balance](#minimum-balance).

---

#### `GET /api/sandbox` — List sandboxes

**Headers:** auth headers (action = `"GET:/api/sandbox"`, resource_id = `""`)

**Response `200`:** Array of sandbox objects filtered to the caller's own sandboxes.

Also available as `GET /api/sandbox/paginated` with the same semantics.

---

#### `GET /api/sandbox/:id` — Get sandbox

**Headers:** auth headers (action = `"GET:/api/sandbox/:id"`, resource_id = `":id"`)

**Response `200`:** Sandbox object
**Response `403`:** Not the owner, or no such sandbox

---

#### `POST /api/sandbox/:id/stop` — Stop sandbox

**Headers:** auth headers (action = `"POST:/api/sandbox/:id/stop"`, resource_id = `":id"`)

A grantee with a live grant naming `stop` acts as the owner; billing goes to the owner.

**Response `200`:** Response from Daytona
**Billing:** Closes the compute session. Nothing more is charged: a period is charged when it begins.

---

#### `DELETE /api/sandbox/:id` — Delete sandbox

**Headers:** auth headers (action = `"DELETE:/api/sandbox/:id"`, resource_id = `":id"`)

**Response `200`:** Response from Daytona
**Billing:** Closes the compute session; nothing more is charged.

---

#### `POST /api/sandbox/:id/start` — Start a stopped sandbox

**Headers:** auth headers (action = `"POST:/api/sandbox/:id/start"`, resource_id = `":id"`)

A grantee with a live grant naming `start` acts as the owner; billing goes to the owner.

**Response `200`:** Response from Daytona
**Response `402`:** TEE signer not acknowledged, or the balance does not cover one billing period of this sandbox (body as at create)
**Billing:** Opens a compute session and charges the first period. A sandbox that ended without a stop (its program exited, or the machine restarted) keeps its session: within the period already paid a start costs nothing, after it the start begins a new period.

---

#### `POST /api/sandbox/:id/archive` — Archive sandbox

**Headers:** auth headers (action = `"POST:/api/sandbox/:id/archive"`, resource_id = `":id"`)

**Response `200`:** Response from Daytona
**Billing:** Closes the compute session; nothing more is charged.

---

#### `PUT /api/sandbox/:id/labels` — Update labels

**Headers:** auth headers (action = `"PUT:/api/sandbox/:id/labels"`, resource_id = `":id"`)

**Body:**
```json
{ "my-label": "value" }
```
> Note: `daytona-owner` is protected and cannot be overwritten.

---

#### `POST /api/sandbox/:id/ssh-access` — Get SSH access token

**Headers:** auth headers (action = `"POST:/api/sandbox/:id/ssh-access"`, resource_id = `":id"`)

**Response `200`:**
```json
{
  "id":         "...",
  "sandboxId":  "...",
  "token":      "<token>",
  "expiresAt":  "2026-12-27T16:00:00.000Z",
  "sshCommand": "ssh -p 2222 <token>@<host>"
}
```
The token is the SSH user name; there is no password and no key file.
**Response `403`:** Sandbox is sealed (`"sealed": true` at create time) — SSH access is permanently blocked.

---

#### `POST /api/sandbox/:id/ensure-billing` — Ensure billing session exists

**Headers:** auth headers (action = `"POST:/api/sandbox/:id/ensure-billing"`, resource_id = `":id"`)

Idempotent. Ensures a billing session exists for a sandbox whose `OnCreate` hook may not have
fired (e.g., client disconnected before the 2xx response arrived).

**Response `200`:**
```json
{ "ok": true }
```

> **Blocked endpoints:** `POST /api/sandbox/:id/autostop` and
> `POST /api/sandbox/:id/autoarchive` return `403 Forbidden` — these lifecycle
> policies are managed by the billing proxy and cannot be overridden by users.

> **Other sandbox actions:** besides the routes above, only
> `GET /api/sandbox/:id/ports/:port/preview-url` and
> `DELETE /api/sandbox/:id/ssh-access` are forwarded to Daytona (owner only;
> `403` on a sealed sandbox). Any other `/api/sandbox/:id/<action>` is refused,
> usually with `403 Forbidden`.

---

### Owner Grants (auth required)

#### `POST /api/grants` — Grant another address start/stop rights

**Headers:** auth headers bound to the request (action = `"POST:/api/grants"`, `body_sha256` of the body, resource_id = the grantee address, `provider` always required). The grant endpoints accept only request-bound messages, whatever `AUTH_REQUIRE_REQUEST_BINDING` says.

**Body** (covered by the signature through `body_sha256`):
```json
{ "actions": ["start", "stop"], "valid_until": 0 }
```

`valid_until` is unix seconds; `0` means no end. One grant per owner and grantee; creating again replaces it.

**Response `200`:** The stored grant
**Response `401`:** message not bound to this request (no `body_sha256`, another method or path, or another body); `provider` empty
**Response `400`:** Grantee (the signed `resource_id`) is not an address, is the zero address or the signer itself; `actions` empty, duplicated or outside `start`/`stop`; `valid_until` not `0` and not in the future; unknown body field, or anything after the JSON object

#### `GET /api/grants` — List the caller's grants

**Headers:** auth headers bound to the request (action = `"GET:/api/grants"`, `body_sha256` of the empty body, resource_id = `""`, `provider` always required)

**Response `200`:** `{"grants":[…]}` — only the signer's own grants; expired ones are left out

#### `DELETE /api/grants/:grantee` — Revoke a grant

**Headers:** auth headers bound to the request (action = `"DELETE:/api/grants/<grantee>"`, `body_sha256` of the empty body, resource_id = the grantee address (= `:grantee`), `provider` always required)

**Response `200`:** `{"revoked":true|false}` — `false` when there was nothing to revoke
**Response `401`:** message not bound to this request; `provider` empty; signed `resource_id` differs from `:grantee`

#### `GET /api/grants/:owner/:grantee` — Look up one grant (public, no signature)

**Response `200`:** The grant
**Response `404`:** `{"error":"no grant"}` — also when the grant has expired

A grant only lets its grantee pass the owner gate on `POST /api/sandbox/:id/start` and `POST /api/sandbox/:id/stop`; every other route (create, delete, archive, ssh-access, toolbox, labels, snapshots) is unchanged, and a grant never reaches another owner's sandboxes.

---

### Admin Endpoints (auth required)

The caller has to be an admin: the owner of the provider's app on TappRegistry, or one of
the wallets in `ADMIN_ADDRESSES`. Anybody else gets **403**.

#### `GET /api/sessions` — All sandboxes with their billing sessions (admin only)

**Headers:** auth headers (action = `"GET:/api/sessions"`, resource_id = `""`)

**Response `200`:** One row for every sandbox of this provider, whoever owns it (see [Data Types](#data-types--objects))

---

#### `DELETE /api/sessions/:id` — Close one billing session (admin only)

Deletes the Redis session for one sandbox and deregisters it from the broker.
The sandbox itself is not stopped or deleted — use this to clean up an orphan
session left behind when a sandbox was archived outside the billing-proxy
control path. Idempotent: succeeds even if no session exists.

**Response `200`:** `{"ok": true}`

---

#### `POST /api/archive-all` — Archive all running sandboxes (admin only)

Used before redeployment. Stops then archives all `started`/`starting` sandboxes;
archives `stopped` sandboxes directly.

**Response `200`:**
```json
{ "archived": ["id1", "id2"], "skipped": [], "failed": [] }
```

---

#### `DELETE /api/sandbox/:id/force` — Force-delete any sandbox (admin only)

Operator-intent override of `DELETE /api/sandbox/:id`. Deletes regardless of owner.
Kept distinct from the standard delete (which also accepts admin via
`withOwnerOrAdmin`) so operator overrides are easy to grep in audit logs.

**Response `200`:** Response from Daytona
**Billing:** Closes the compute session; nothing more is charged.

---

#### `POST /api/sandbox/:id/force-stop` — Force-stop any sandbox (admin only)

Operator-intent override of `POST /api/sandbox/:id/stop`. Synchronous: blocks
until Daytona reports the sandbox in stopped/archived/error state so a
follow-up start cannot race the in-progress stop.

**Response `200`:** `{"id": "...", "state": "stopped"}`
**Billing:** Triggers `OnStop` and broker deregister.

---

#### `GET /api/audit-log` — Local Redis billing event log (admin only)

The newest 50 billing events of this server: `created`, `stopped`, `auto_stopped`,
`settled`, `aggregated`, `order_retired`, `error`. Distinct from `GET /api/events`,
which reads on-chain `VoucherSettled` logs: this one also has what never reaches the
chain (e.g. stopped before the first voucher).

**Response `200`:** Array of `{time, type, message, sandbox_id, order_id, user, amount}`; empty fields are left out.

---

#### Queue + observability (admin only)

These power the operator dashboard; reachable from `cmd/user` only with an
admin wallet.

| Path | Purpose |
|---|---|
| `GET /api/queue/summary` | Pending voucher count per `(user, provider)` |
| `GET /api/queue/dlq` | Vouchers in the dead-letter queue (signature mismatch / provider mismatch) |
| `POST /api/queue/dlq/discard` | Discard one DLQ entry; body `{"user", "provider", "nonce"}` |
| `POST /api/queue/aggregate` | Collapse pending vouchers for one `(user, provider)` into a single voucher; body `{"user", "provider"}` |
| `GET /api/observability` | Queue depth + recent alert history |

---

#### Images, snapshots and maintenance (admin only)

| Path | Purpose |
|---|---|
| `POST /api/registry/pull` | Import an image into the internal registry ([CLI.md](CLI.md#import-image-dashboard--http-api)) |
| `POST /api/registry/gc` | Remove snapshot tags no snapshot uses any more; `?dry_run=true` only lists them |
| `POST /api/snapshots` | Register an image of the internal registry as a snapshot; body `{"name", "imageName", "cpu", "memory", "disk"}` |
| `DELETE /api/snapshots/:id` | Delete a snapshot by its id |
| `GET /api/volumes` | Daytona's volumes |
| `PUT /api/maintenance` | Announce a planned maintenance; body `{"at": "<RFC 3339>", "message": "…"}`, at most 30 days ahead |
| `DELETE /api/maintenance` | Take the announcement back |
| `GET /api/account/orders`, `POST /api/account/orders/:order_id/retire` | Sandboxes an account broker ordered ([ACCOUNT_ROUTE.md](ACCOUNT_ROUTE.md)) |

`GET /api/maintenance` tells any signed caller the announced maintenance, or
`{"maintenance": null}`.

---

## Toolbox API (Remote Execution)

The toolbox proxy forwards requests to the Daytona toolbox inside a sandbox, with ownership
verification. Path format: `/api/toolbox/{sandboxId}/toolbox/{action}`.

**Note:** Returns `403 Forbidden` for sealed sandboxes (`0g-sealed: "true"`).

**Auth headers:** action = `"<METHOD>:/api/toolbox/{sandboxId}/toolbox/<path>"`, resource_id = `"{sandboxId}"`

All HTTP methods (GET, POST, PUT, DELETE) are supported.

### Common Actions

| Action | Method | Description |
|--------|--------|-------------|
| `process/execute` | POST | Execute a shell command |
| `files` | GET | List files |
| `files/download` | GET | Download a file (`?path=<path>`) |
| `files/upload` | POST | Upload a file |
| `files/find` | GET | Search for files |
| `git/status` | GET | Git status |
| `git/clone` | POST | Clone a repository |
| `git/commit` | POST | Git commit |
| `git/push` | POST | Git push |
| `git/pull` | POST | Git pull |
| `project-dir` | GET | Get project directory path |
| `user-home-dir` | GET | Get user home directory |

### `POST /api/toolbox/:id/toolbox/process/execute`

**Body:**
```json
{ "command": "echo hello", "timeout": 30 }
```

**Response `200`:**
```json
{ "exitCode": 0, "result": "hello\n" }
```

### Example: List files via curl

```bash
curl -X GET "http://<proxy>/api/toolbox/<sandbox-id>/toolbox/files" \
  -H "X-Wallet-Address: 0x..." \
  -H "X-Signed-Message: <base64>" \
  -H "X-Wallet-Signature: 0x..."
```

---

## CLI Reference

The `cmd/user` binary provides a reference client for both on-chain and proxy operations.
Set `USER_KEY=0x<private-key>` as an environment variable to avoid passing `--key` every time.

### Chain Subcommands

#### `balance` — Check account balance

```bash
USER_KEY=0x<key> go run ./cmd/user/ balance \
  [--address 0x<address>]           # defaults to key's address
  [--provider 0x<provider>]         # shows per-provider nonce and earnings if set
  [--rpc <url>]                     # default: https://evmrpc-testnet.0g.ai
  [--chain-id <id>]                 # default: the one the RPC endpoint names
  [--contract 0x<addr>]             # default: SETTLEMENT_CONTRACT
```

#### `deposit` — Deposit 0G tokens

```bash
USER_KEY=0x<key> go run ./cmd/user/ deposit \
  --provider 0x<provider-address> \
  --amount 0.01 \                   # in 0G (e.g., 0.01 = 10^16 neuron)
  [--rpc <url>] [--chain-id <id>] [--contract 0x<addr>]
```

#### `acknowledge` — Acknowledge TEE signer

Users must acknowledge a provider's TEE signer before the provider can charge their account.

```bash
USER_KEY=0x<key> go run ./cmd/user/ acknowledge \
  --provider 0x<provider-address> \
  [--tapp 0x<tapp-registry>]        # default: the one the contract names
  [--yes]                           # do not ask before sending
  [--revoke]                        # pass to revoke instead of acknowledge
  [--rpc <url>] [--chain-id <id>] [--contract 0x<addr>]
```

---

### API Subcommands

Most API subcommands require `--api <0g-sandbox-url>` and `USER_KEY` env var. Exception: `providers` reads directly from the chain.

#### `providers` — List available providers

Reads on-chain service registrations directly — **no `--api` flag**, no authentication required. A provider
that has removed its service, or whose node is no longer active, is left out.

```bash
go run ./cmd/user/ providers \
  [--rpc      <rpc-url>] \
  [--chain-id <chain-id>] \
  [--contract <proxy-address>]
```

Output:
```
Found 2 provider(s) on-chain:

[1] 0xB831371eb2703305f1d9F8542163633D0675CEd7
    URL:         http://<provider-host>:8080
    Create fee:  0.0600 0G
    CPU price:   0.000017 0G/CPU/sec  (0.0010 0G/CPU/min)
    Mem price:   0.000008 0G/GB/sec   (0.0005 0G/GB/min)
    AppId:       0g-sandbox-provider
```

Use the provider address shown here for `balance`, `acknowledge`, and `deposit`.

#### `create` — Create a sandbox

```bash
USER_KEY=0x<key> go run ./cmd/user/ create \
  --api http://<proxy>:8080 \
  --snapshot <snapshot-name> \      # or --image-hash sha256:<hex>
  [--name    <display-name>] \
  [--sealed] \
  [--ports   8080,3000] \           # ports to expose publicly
  [--env     KEY=VALUE]             # repeatable
```
The size (CPU, memory, disk) is the snapshot's. All flags, those for an account broker
included: [CLI.md](CLI.md#create).

#### `list` — List sandboxes

```bash
USER_KEY=0x<key> go run ./cmd/user/ list --api http://<proxy>:8080
```

#### `start` — Start a stopped sandbox

```bash
USER_KEY=0x<key> go run ./cmd/user/ start \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `stop` — Stop a sandbox

```bash
USER_KEY=0x<key> go run ./cmd/user/ stop \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `delete` — Delete a sandbox

```bash
USER_KEY=0x<key> go run ./cmd/user/ delete \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `exec` — Execute a shell command

```bash
USER_KEY=0x<key> go run ./cmd/user/ exec \
  --api http://<proxy>:8080 \
  --id <sandbox-id> \
  --cmd "python3 -c \"print('hello')\"" \
  [--timeout 30]                    # seconds, default 30
```

Output: stdout/stderr of the command. Exits with the command's exit code.

#### `toolbox` — Arbitrary toolbox API call

```bash
USER_KEY=0x<key> go run ./cmd/user/ toolbox \
  --api http://<proxy>:8080 \
  --id <sandbox-id> \
  --action <action-path> \          # e.g. files, git/status, process/execute
  [--method GET|POST|PUT|DELETE] \  # default GET
  [--body '{"key":"value"}']        # JSON body for POST/PUT
```

**Examples:**
```bash
# List files
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> --action files

# Git status
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> --action git/status

# Execute process
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> \
  --action process/execute --method POST --body '{"command":"ls -la","timeout":10}'
```

#### `ssh-access` — Get temporary SSH access token

Token valid for 60 minutes. The token is used as the **SSH username** (no password needed).

```bash
USER_KEY=0x<key> go run ./cmd/user/ ssh-access \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
# → prints: ssh -p 2222 TOKEN@<host>
```

Use for direct SSH or rsync sync:
```bash
SSH_CMD=$(USER_KEY=0x<key> go run ./cmd/user/ ssh-access --api http://<proxy>:8080 --id <id> 2>/dev/null)
PORT=$(echo $SSH_CMD | awk '{print $3}')
USER_HOST=$(echo $SSH_CMD | awk '{print $4}')

# Direct SSH
ssh -p $PORT -o StrictHostKeyChecking=no $USER_HOST

# Rsync local directory to sandbox
rsync -avz --delete -e "ssh -p $PORT -o StrictHostKeyChecking=no" \
  ./my-project/ "${USER_HOST}:/home/daytona/project/"
```

---

## On-Chain Contract API

The settlement contract is a `BeaconProxy → UpgradeableBeacon → SandboxServing` stack deployed
on the 0G Galileo testnet (chain ID 16602).

### Key Functions (SandboxServing ABI)

#### `deposit(address recipient, address provider)`

Deposit 0G tokens into a user's account for a specific provider.
```
payable; msg.value = amount in neuron (wei)
```

#### `requestRefund(address provider, uint256 amount)` and `withdrawRefund(address provider)`

Take a deposit back: `requestRefund` sets `amount` (neuron) of the caller's balance at this
provider aside, two hours later `withdrawRefund` pays it out. A new request replaces the one
before and starts the two hours anew. Charges that come in meanwhile and find too little
balance are still taken from the amount set aside.

#### Acknowledging a provider (TappRegistry)

The provider's TEE trust root lives in TappRegistry, not in SandboxServing.
Users call `tappRegistry.acknowledgeApp(string appId)` to accept it and
`tappRegistry.revokeAcknowledgement(string appId)` to revoke. The current
`appId` for a provider is read from `sandbox.services(provider).appId`.

When the active TEE node set changes, or when SandboxServing's prices/createFee
are updated, TappRegistry bumps `ackVersion(appId)` and prior acknowledgements
are invalidated automatically — users must re-acknowledge before further
vouchers settle.

#### `getBalance(address user, address provider) → (balance, pendingRefund, refundUnlockAt)`

Read-only. Returns user balance and refund state (in neuron) for a specific provider.

#### `getLastNonce(address user, address provider) → uint256`

Read-only. Returns the last settled nonce for a `(user, provider)` pair.

#### `getProviderEarnings(address provider) → uint256`

Read-only. Returns total neuron earned by a provider.

#### `services(address provider) → Service`

Read-only. Returns provider registration details (public mapping auto-getter):
```solidity
struct Service {
    string  url;
    string  appId;
    uint256 pricePerCPUPerMin;
    uint256 pricePerMemGBPerMin;
    uint256 createFee;
}
```

#### `settleFeesWithTEE(SandboxVoucher[] vouchers)`

Called by the provider's settler. Users do not call this directly.

---

## Data Types & Objects

### Sandbox Object

```json
{
  "id":    "6f3a1b2c-...",
  "state": "started",
  "labels": {
    "daytona-owner": "0x1234...abcd",
    "0g-sealed":     "true",
    "0g-seal-id":    "a3f8c2d1e4b706951234567890abcdefa3f8c2d1e4b706951234567890abcdef"
  }
}
```

| Field | Type | Values |
|-------|------|--------|
| `id` | string | UUID |
| `state` | string | `started`, `stopped`, `archived`, `error`; on the way `creating`, `starting`, `restoring`, `stopping`, `archiving` |
| `labels["daytona-owner"]` | string | Owner wallet address (hex) |
| `labels["0g-sealed"]` | string | `"true"` if the sandbox was created with `sealed: true`; absent otherwise |
| `labels["0g-seal-id"]` | string | 64-char lowercase hex identifier correlating the sandbox to its container certificate; absent for non-sealed sandboxes |

The `SANDBOX_SEAL_KEY` env var injected at create time is **stripped from all API responses** — it is only ever visible inside the container itself. So is a caller's `SEAL_BOOT_TICKET` (an attestor's boot ticket for the container).

### Proxy URL

The service ports a sandbox was created with in `publicPorts` (e.g. 8080, 9090) are accessible
to everyone via the Daytona proxy URL when the server is configured with `PROXY_DOMAIN`:

```
http://<port>-<sandboxId>.<PROXY_DOMAIN>/<path>
```

Examples:
- `PROXY_DOMAIN=<your-ip>.nip.io:4000` → `http://8080-<id>.<your-ip>.nip.io:4000/`
- `PROXY_DOMAIN=sandbox.yourdomain.com` → `http://8080-<id>.sandbox.yourdomain.com/`

Any other port asks for the owner's preview token. System ports (22222/TERMINAL, 2280/TOOLBOX,
33333/RECORDING) are not accessible via this URL regardless of the `public` flag.

---

### Provider Info Object

```json
{
  "address":                 "0x...",
  "url":                     "https://...",
  "app_id":                  "0g-sandbox-provider",
  "price_per_cpu_per_min":   "1000000000000000",
  "price_per_cpu_per_sec":   "16666666666666",
  "price_per_mem_gb_per_min":"500000000000000",
  "price_per_mem_gb_per_sec":"8333333333333",
  "create_fee":              "60000000000000000"
}
```

All monetary values in **neuron** (string).

---

### VoucherSettled Event

```json
{
  "user":      "0x...",
  "provider":  "0x...",
  "total_fee": "60001200",
  "nonce":     "42",
  "status":    "SUCCESS",
  "tx_hash":   "0x...",
  "block":     7654321,
  "timestamp": 1709500000
}
```

---

### Billing Session Object

```json
{
  "sandbox_id":     "6f3a1b2c-...",
  "owner":          "0x...",
  "state":          "started",
  "next_voucher_at":1709496000,
  "price_per_sec":  "66666666666664"
}
```

`next_voucher_at` (unix seconds: when the next period is charged) and `price_per_sec`
(neuron) are there only while a billing session is open.

---

## Error Reference

All errors return JSON: `{ "error": "<message>" }`

### HTTP Status Codes

| Code | Cause |
|------|-------|
| `400 Bad Request` | Missing required fields or malformed request body |
| `401 Unauthorized` | Missing/invalid auth headers, expired signature (`expires_at ≤ now`), signature too far in future (`expires_at > now + 5min`), nonce already used |
| `402 Payment Required` | Insufficient balance to create or start a sandbox, or TEE signer not acknowledged |
| `403 Forbidden` | Sandbox is owned by a different wallet or does not exist; or it is sealed (SSH, toolbox); or admin-only endpoint; or managed endpoint (`autostop`/`autoarchive`) |
| `413 Request Entity Too Large` | Body over 1 MiB, on a toolbox path over 32 MiB |
| `500 Internal Server Error` | Redis error or unexpected failure |
| `429 Too Many Requests` | `GET /api/attestor-tls`: no servable statement and the refresh-wait limit reached (`Retry-After: 1`) |
| `502 Bad Gateway` | Upstream Daytona or chain RPC error |
| `503 Service Unavailable` | Sealed issuer authentication unavailable; or `GET /api/attestor-tls` has no valid statement |

### Auth Error Messages

| `error` field | Cause |
|---------------|-------|
| `missing auth headers` | One or more of the three headers is absent |
| `invalid X-Signed-Message encoding` | Base64 decode failed |
| `invalid signed message JSON` | JSON parse of decoded bytes failed |
| `request expired` | `expires_at ≤ now` |
| `expires_at too far in future` | `expires_at > now + 5min` |
| `invalid signature hex` | `X-Wallet-Signature` is not hex |
| `invalid signature` | ECDSA recovery failed or recovered address ≠ `X-Wallet-Address` |
| `signed message bound to a different provider` | `provider` is not this provider's address |
| `signed message bound to a different resource` | `resource_id` is not the `:id` of the path |
| `signed message bound to a different request` | `action` is not this method and path |
| `signed message bound to a different body` | `body_sha256` is not the hash of the body that arrived |
| `signed message must include the provider address` / `… the resource id` | `AUTH_STRICT` is on and the field is missing |
| `signed message must bind the request (action METHOD:path and body_sha256)` | `AUTH_REQUIRE_REQUEST_BINDING` is on and `body_sha256` is missing |
| `nonce already used` | This nonce was seen before (replay protection) |

---

## Billing Concepts

### Token Units

| Unit | Value |
|------|-------|
| 1 neuron | 10⁻¹⁸ 0G (smallest unit, like wei) |
| 1 0G | 10¹⁸ neuron |

All API amounts use **neuron** as `string` (to avoid integer overflow in JSON).

### Billing Lifecycle

```
User calls POST /api/sandbox
  → proxy checks the available balance (create fee + one period of this snapshot)
  → forwards to Daytona with daytona-owner label injected
  → billing.OnCreate() emits the create-fee voucher and the first period's voucher,
    and opens the compute session in Redis

Every VOUCHER_INTERVAL_SEC:
  → RunGenerator() goes over the open sessions
  → charges the period that begins for each sandbox that runs:
    price per second × VOUCHER_INTERVAL_SEC neuron

On stop, archive and delete:
  → the session closes; nothing more is charged

settler.Run() drains voucher queue (as vouchers come, or every SETTLE_INTERVAL_SEC):
  → previews settlement status on-chain
  → submits SettleFeesWithTEE() in batches
  → on INSUFFICIENT_BALANCE: writes stop:sandbox:<id> key to Redis

runStopHandler():
  → reads stop keys from Redis
  → calls Daytona stop on the sandbox
  → cleans up session and stop keys
```

### Minimum Balance

A create is rejected unless:

```
available ≥ create fee + price per second × VOUCHER_INTERVAL_SEC
price per second = cpu × price_per_cpu_per_sec + memory GB × price_per_mem_gb_per_sec
```

`available` is what `GET /api/balance` tells; the prices are those of `GET /api/providers`,
cpu and memory those of the snapshot. A start needs the same without the create fee.

With a create fee of 0.06 0G, 0.001 0G per CPU and minute, 0.0005 0G per GB and minute,
`VOUCHER_INTERVAL_SEC=60` and a snapshot of 2 CPUs and 4 GB: 0.06 + 0.004 = 0.064 0G.

Where neither per-resource price is set, the flat `COMPUTE_PRICE_PER_SEC` is the price per
second of every sandbox.

### Settlement Status Codes

| Code | Name | Meaning |
|------|------|---------|
| `0` | `SUCCESS` | Settled; balance deducted |
| `1` | `INSUFFICIENT_BALANCE` | Balance too low; sandbox will be auto-stopped |
| `2` | `PROVIDER_MISMATCH` | No service is registered for the voucher's provider |
| `3` | `NOT_ACKNOWLEDGED` | User has not acknowledged this provider's TEE signer |
| `4` | `INVALID_NONCE` | Nonce ≤ last settled nonce (must be strictly increasing) |
| `5` | `INVALID_SIGNATURE` | Not signed by the voucher's provider, or the provider is no active node (KMS provider: no longer the app it was bound to) |

### Voucher Structure (EIP-712)

Vouchers are signed by the TEE key inside the enclave:

```solidity
SandboxVoucher {
    address user,
    address provider,
    bytes32 usageHash,   // keccak256(sandboxID, periodStart, periodEnd, seconds)
    uint256 nonce,       // per-(user,provider) counter, strictly increasing
    uint256 totalFee     // charge in neuron
}
```

On chain the struct also carries `bytes signature`, which is not part of what is signed.

| Field | Description |
|-------|-------------|
| `user` | The wallet address being charged |
| `provider` | The provider's address, which is also the voucher's signer (not checked against `msg.sender`) |
| `usageHash` | Opaque usage fingerprint: `keccak256(sandboxID ‖ periodStart ‖ periodEnd ‖ seconds)`, `seconds` being the length of one period, `0` for the create fee |
| `nonce` | Strictly increasing per `(user, provider)` pair; seeded from chain on startup |
| `totalFee` | Price per second × seconds of the periods covered for compute vouchers; the create fee for create vouchers |

The domain separator uses:
```
name    = "0G Sandbox Serving"
version = "1"
chainId = <chain ID>
verifyingContract = <settlement contract address>
```

Users never construct or verify vouchers directly — the proxy handles this automatically.
