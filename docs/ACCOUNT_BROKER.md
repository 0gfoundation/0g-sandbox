# Account broker

`cmd/acctbroker` is the account broker: users holding a 0G Account signed key ask it for sandboxes; it picks a listed provider, places the sandbox there, checks the usage each provider reports and bills the 0G Account service. Providers are third parties and are not trusted to compute money: the broker computes every amount from the rate it quoted.

This round the account service is an in-process fake (`internal/acctbroker/accountfake`) driven by a JSON file. When a real account client exists it implements the same `AccountClient` interface in `internal/acctbroker`.

## Environment

| Variable | Meaning | Default |
|---|---|---|
| `BROKER_APP_ID` | this broker's tapp app id (required) | — |
| `PORT` | HTTP port | `8080` |
| `DB_PATH` | SQLite database file on the app's volume | `./acctbroker.db` |
| `RPC_URL` | chain RPC for `TappRegistry.getAppInfo` | — |
| `TAPP_REGISTRY` | TappRegistry contract address | — |
| `CHAIN_ID` | chain id | `16602` |
| `ACCOUNT_FAKE_FILE` | JSON file backing the fake account client (required this round) | — |
| `MOCK_TEE` | `true` for local development: signing key from `MOCK_APP_PRIVATE_KEY`, resolver from `APP_SIGNERS`, TLS pins not enforced, no chain reads required at boot | — |
| `MOCK_APP_PRIVATE_KEY` | secp256k1 private key in hex, used when `MOCK_TEE=true` | — |
| `APP_SIGNERS` | `<app id>=<address>,…` static app signers, honoured only with `MOCK_TEE=true` | — |

In production the signing key is the tapp socket app signer (`internal/tee`), and the resolver is the tapp app-identity discovery (`internal/tee`, `ResolveAppIdentity`) with a per-app lease.

## Routes

| Route | Who | What |
|---|---|---|
| `GET /healthz` | any | liveness |
| `GET /api/info` | any | app id and signer address |
| `POST /v1/listings`, `DELETE /v1/listings/:app_id`, `GET /v1/listings` | provider owner, public for GET | contract §4 listing management |
| `POST /v1/usage` | listed providers, app-signed per §1 | contract §5 usage reports |
| `POST /api/sandbox`, `GET /api/sandbox`, `GET /api/sandbox/:id`, `POST /api/sandbox/:id/start|stop|archive`, `DELETE /api/sandbox/:id` | users (§6 wallet signature) | sandbox lifecycle, forwarded to the provider on the account route (§2) |

Every other route answers 403. Background loops: listings refresh every 10 minutes, the account feed poll and the outbox drain every minute.

## Running locally with the fake

1. Create the account file, e.g. `/tmp/account.json`:

   ```json
   {
     "keys": {"0xUSER": {"account_id": "acc-1", "principal_id": "pr-1", "products": ["sandbox"]}},
     "balances": {"acc-1": 1000000000}
   }
   ```

   `0xUSER` is the address of the user's key; the key's id is its address.

2. Start the broker:

   ```sh
   BROKER_APP_ID=broker-1 PORT=8080 DB_PATH=/tmp/acctbroker.db \
   MOCK_TEE=true \
   MOCK_APP_PRIVATE_KEY=<hex key of the broker's app signer> \
   APP_SIGNERS='prov-1=<provider app signer address>' \
   ACCOUNT_FAKE_FILE=/tmp/account.json \
   go run ./cmd/acctbroker
   ```

   With `MOCK_TEE=true` no chain RPC is required; listing submissions fail until a real `RPC_URL`/`TAPP_REGISTRY` pair is configured, because the listing owner must be read from TappRegistry.

3. A provider lists itself with `POST /v1/listings`, body per contract §4 and header `X-Owner-Signature` = EIP-191 signature of the body bytes by the app's current TappRegistry owner.

4. A user creates a sandbox with `POST /api/sandbox` and the §6 wallet headers (`X-Wallet-Address`, `X-Signed-Message`, `X-Wallet-Signature`); the signed message must carry `body_sha256` and `provider` = the broker's signer address from `GET /api/info`.

5. Providers report usage every 60 s with `POST /v1/usage`, app-signed per §1, named after their `X-App-Id`. The broker answers with per-sandbox verdicts and, once the outbox drains, reduces the fake account's balances.

## Keys, sandboxes and charges

An account's keys share its sandboxes: any usable key of an account may view, start, stop, archive or delete a sandbox another key of the same account created. The charge always goes to the creating key: the order keeps the `(account, principal, key)` it was placed with, and usage is reported and billed under that triple no matter which key acted.

The broker keeps a per-key usability mark. Every read of a key goes through one path — the user routes' key check, a feed event of type `key`, and the verdict refresh of an open order's triple when the mark says unusable — which stores what it read, usable or not, stamped with the moment the read began. The store ignores a read that began before the newest one stored, so an older "usable" that finishes late cannot undo a newer "unusable". A key the account service does not know (`LookupKey` → `ErrKeyUnknown`) counts as unusable; any other read error changes nothing. While the newest read says unusable, start answers 403 `key_unusable` and every report for that key's order answers `stop`/`key_unusable` — and, restored, the mark lifts on the next feed event that names the triple or on the five-minute refresh of an open order's verdict, so a restored key works again within five minutes even when the feed is silent.

## Creates: the request and where the size comes from

A provider creates sandboxes from snapshots only (`internal/proxy/createpolicy.go` on the provider), so a create (`POST /api/sandbox`) names a snapshot and the size comes from the provider's advertisement, not from the user:

```json
{
  "snapshot": "agentdna-base",
  "name": "agent-7",
  "env": {"KEY": "value"},
  "sealed": true
}
```

- `snapshot` (required): the snapshot to create from. Top-level `cpu`, `mem_gb`, `disk_gb`, `memory` and `disk` are refused with 400 and a message pointing at `snapshot` and `size`.
- Besides the broker's own fields (`provider_app_id`, `providers`, `max_rate`, `size`), a create may carry exactly the fields a provider's create policy forwards: `snapshot`, `name`, `env`, `labels`, `sealed`, `seal_id`, `publicPorts`, `user`, `target`, `networkBlockAll`, `networkAllowList`. Any other field is refused with 400 naming it. The broker forwards those fields byte for byte. It sees a create's `env` in transit; it keeps the forwarded body only while the order is `placing` — at most 30 minutes (the reaper repeats the create for an uncertain one for up to 30 minutes, then gives up) — and the row is deleted in the same transaction that opens, abandons or closes the order, with `secure_delete` on and a WAL checkpoint after such deletes, so nothing of `env` survives the transition.
- `size` (optional) `{"cpu":N,"mem_gb":N,"disk_gb":N}`: when given, only providers advertising that snapshot at exactly this size are candidates; a different advertised size excludes the provider.
- `provider_app_id` (optional): use this provider only.
- `providers` (optional) `["app-id",…]`: choose among these providers.
- `max_rate` (optional): a ceiling per rate field.
- `max_hourly_micros` (optional): excludes candidates whose cost per hour for the order's size is above it. The create answer carries the order's `size`, the locked `rate` and `hourly_micros`, and `GET /v1/listings` shows each provider's snapshots with their size and `hourly_micros`, so the user sees what a sandbox costs before paying.

At every listing refresh the broker reads each listed provider's public `GET /api/snapshots` (same pinned, guarded client as `/api/info`), keeps the `cpu`, `mem` and `disk` (GiB counted as GB) of at most 500 snapshots in state `active` per provider, and stores them per provider and snapshot name. A candidate is a listed provider that advertises the named snapshot within 1–64 cpu, 1–256 GB memory and 1–1000 GB disk. Candidates are ordered by the hourly cost of the snapshot's own advertised size, and the candidate's advertised size is the order's size: routing, the pre-check and every usage check use it. The create forwarded to the provider holds the provider fields above and none of the broker's.

Answers to know about:

- `409 no_provider`: no candidate advertises the snapshot (or none at the requested `size`); the body carries how many providers each exclusion rule removed, including the snapshot rule.
- `409 size_mismatch`: the provider's create response (Daytona's sandbox object; the broker reads `id`, `cpu`, `memory` in GB and `disk` in GB) differs from the order's size. The broker queues that sandbox's delete, abandons the order and answers with both sizes (`sandbox` and `order`).
- The sealed create answer carries one variable of the provider's `env` and only for a create with `"sealed": true`: `SANDBOX_SEAL_ATTESTATION`, the provider-signed certificate of the container key, passed when it is a string and dropped otherwise. The attestor reads it from this answer and refuses to provision a container without it. No other variable of `env` reaches the user, a log or the store, and the get and list answers carry no `env` at all. A sealed create whose provider answer has no string certificate is still a success for the user; the broker logs one warning naming the provider and the order.

## Storage

One SQLite database (`modernc.org/sqlite`, pure Go) behind a single `Store` interface, with tables for listings, orders, usage windows keyed `(provider app id, sandbox id, window_start)`, the account outbox and account states. Every write that carries money or an order runs in a transaction.

A provider's answer for a sandbox is passed on field by field: `id`, `name`, `state`, `snapshot`, `cpu`, `memory`, `disk`, `labels`, `preview_urls`, `createdAt`, `updatedAt`, each only when it has the type Daytona gives it, plus — on the create answer of a sealed create only — the `env` variable `SANDBOX_SEAL_ATTESTATION` above. Once a provider has answered a create with an id and the order's size, the user's answer is 200.

## Deploy as a tapp app

This section is for an operator deploying `cmd/acctbroker` for the first time. Production means: no `MOCK_TEE`, a tapp socket, a chain RPC, and a TLS certificate the tapp daemon issues for the registered app id.

### Environment variables

Everything the broker process reads (`cmd/acctbroker`, `internal/acctbroker`, `internal/appauth`, `internal/tee` for the key and certificate). `internal/config` has a family of `BROKER_*` bindings (`BROKER_PORT`, `BROKER_MONITOR_INTERVAL_SEC`, …) — those belong to `cmd/broker`, a different binary; the account broker reads none of them.

| Variable | What it is for | Production | Missing / bad value |
|---|---|---|---|
| `BROKER_APP_ID` | this broker's tapp app id; identifies it to providers and in listings | required | startup fails: `BROKER_APP_ID is required` |
| `PORT` | HTTP port the broker serves | optional | defaults to `8080` |
| `DB_PATH` | SQLite database file; keep it on the `/data` volume | optional | defaults to `./acctbroker.db` in the working directory |
| `CHAIN_ID` | chain id of the registry | optional | defaults to `16602` (testnet); `16661` is mainnet; an unparsable value fails startup |
| `ACCOUNT_FAKE_FILE` | JSON file backing the in-process account fake | required this round | startup fails: `ACCOUNT_FAKE_FILE is required this round`; refused outright on mainnet (`CHAIN_ID=16661`) |
| `MOCK_TEE` | local development mode: key from `MOCK_APP_PRIVATE_KEY`, resolver from `APP_SIGNERS`, no TLS pins, insecure listings | never | refused on mainnet; without it production identity is required |
| `MOCK_APP_PRIVATE_KEY` | broker signing key in hex, used only with `MOCK_TEE` | never | with `MOCK_TEE` set, startup fails if it is empty or not a 32-byte hex key |
| `APP_SIGNERS` | `<app id>=<address>,…` static identity resolver, only with `MOCK_TEE` | never | an unparsable value fails startup with `bad APP_SIGNERS` |
| `RPC_URL` | chain RPC for `TappRegistry.getAppInfo` (listing owner checks) | required | startup fails in production; in mock mode listings answer 502 without it |
| `TAPP_REGISTRY` | TappRegistry contract address; also checked against each listing's `registry` field | required | startup fails in production; in mock mode listings answer 502 without it |
| `BACKEND_APP_NAME` | the app id the tapp daemon knows this process by | required | startup fails unless it equals `BROKER_APP_ID` |
| `BACKEND_TAPP_SOCKET` | unix socket of the tapp daemon (e.g. `/run/tapp/tapp.sock`); takes precedence over IP/port | required | startup fails in production; the daemon is then reached at `BACKEND_TAPP_IP`:`BACKEND_TAPP_PORT` (defaults `127.0.0.1:50051`) if a socket is not set |
| `BACKEND_TAPP_IP` | tapp daemon host when no socket is set | optional | defaults to `127.0.0.1` |
| `BACKEND_TAPP_PORT` | tapp daemon port when no socket is set | optional | defaults to `50051` |
| `ALERT_WEBHOOK_URL` | webhook for operator alerts (stuck orders, panics, usage gaps) | recommended | alerts go to logs only |
| `ALERT_DEDUP_WINDOW_SECS` | how long identical alerts are suppressed | optional | defaults to `300`; a negative or unparsable value silently falls back to `300` |
| `MOCK_APP_ETH_ADDRESS` | informational only; the broker derives the signer address from the key | never | unused |

With `MOCK_TEE=true` nothing chain-related is required at boot: the signer key comes from `MOCK_APP_PRIVATE_KEY`, app identities from `APP_SIGNERS`, provider URLs are not validated and TLS pins are not enforced. That mode exists for development and cannot run on mainnet.

### Compose service

The tapp socket is `root:root 0660`, so the container user must be in group 0 to read it. The database is the only record of open orders and of usage not charged yet, so it lives on a volume of its own with scheduled snapshots, and exactly one broker instance runs against it at a time.

```yaml
services:
  acctbroker:
    image: <the acctbroker image>
    restart: unless-stopped
    user: "1000:1000"
    group_add: ["0"]
    environment:
      BROKER_APP_ID: "<this broker's app id>"
      BACKEND_APP_NAME: "<same app id>"
      BACKEND_TAPP_SOCKET: "/run/tapp/tapp.sock"
      RPC_URL: "<chain rpc url>"
      TAPP_REGISTRY: "<TappRegistry address>"
      CHAIN_ID: "16602"
      PORT: "8080"
      DB_PATH: "/data/acctbroker.db"
      ACCOUNT_FAKE_FILE: "/secrets/account.json"
      ALERT_WEBHOOK_URL: "<optional webhook>"
    volumes:
      - /run/tapp/tapp.sock:/run/tapp/tapp.sock
      - broker-data:/data

volumes:
  broker-data:
```

- `/data` holds the SQLite database: the only record of open orders and of usage reported but not yet charged. Its disk needs scheduled snapshots; after a restore from a snapshot, the minutes between the snapshot and the crash are gone (usage re-reported by providers closes most of that gap; orders that were `placing` are re-created or given up by the reaper).
- One broker at a time per database. Two instances on the same file would race on orders and outbox writes; SQLite locking alone does not make that safe.
- The public port serves the attested TLS certificate itself (issued by the tapp daemon for the registered app id, loaded at startup). No TLS-terminating proxy may sit in front of it: providers pin the broker's TLS key, and a proxy's certificate breaks that pin. Publish the broker's port directly.

### First deployment, in order

1. Run the compose service on a tapp server with `BACKEND_TAPP_SOCKET` set. Wait for `GET /healthz` to answer `ok`.
2. Register the app in TappRegistry (owner = the address that will sign provider listings, if that is the same operator). The broker's app id in `BROKER_APP_ID`/`BACKEND_APP_NAME` must be the registered one.
3. Wait until scan verifies the app. The tapp daemon issues the TLS certificate and the app identity (signer, pins) only for a verified registration; until then the broker cannot serve providers.
4. Give the providers this broker's app id and public URL: on the provider side set `BROKER_APP_ID` to this broker's app id and `ACCOUNT_BROKER_URL` to `https://<this broker's public host>` (see `docs/ACCOUNT_ROUTE.md` on the provider). Without both, the provider accepts no account sandboxes and reports no usage.
5. Each provider's owner lists the provider (below). A listing shows up in the public `GET /v1/listings` once it passes the checks.

### Listing a provider

`POST /v1/listings`, body exactly the contract §4 JSON, header `X-Owner-Signature` = EIP-191 signature of the exact body bytes by the provider app's current TappRegistry owner. The owner is read from the chain at submit, and again on every refresh.

```sh
EXPIRES=$(($(date +%s) + 3600))
jq -nc --arg app "<provider app id>" --argjson expires "$EXPIRES" \
   --arg nonce "$(head -c16 /dev/urandom | xxd -p)" \
   --arg registry "<TappRegistry address>" --arg url "https://<provider public host>" \
   '{app_id:$app, chain_id:16602, expires_at:$expires, nonce:$nonce,
     payout:"", registry:$registry, type:"0g-sandbox-listing-v1", url:$url}' > listing.json
```

Sign the exact file bytes (no trailing newline — `jq -c` writes none, do not edit the file after signing):

```sh
cast wallet sign --private-key <owner private key> "$(cat listing.json)"
```

Submit:

```sh
curl -X POST "https://<broker public host>/v1/listings" \
  -H "Content-Type: application/json" \
  -H "X-Owner-Signature: <the signature>" \
  --data-binary @listing.json
```

- `200` — the provider is listed and trusted; `GET /v1/listings` (public, no signature) shows it with its rate.
- `400` — bad body: wrong `type`, a `registry`/`chain_id` that is not this broker's, an `expires_at` in the past or more than 24 h away, or a nonce already used (replaying the same body answers 400).
- `401` — the signature does not recover to the app's current TappRegistry owner.
- `502` — the chain read of the owner, the identity lookup, or the provider's `/api/info` failed; try again.

Delisting: same scheme with `type` `0g-sandbox-delisting-v1` and a fresh nonce, sent as

```sh
curl -X DELETE "https://<broker public host>/v1/listings/<provider app id>" \
  -H "Content-Type: application/json" \
  -H "X-Owner-Signature: <the signature>" \
  --data-binary @delisting.json
```

A removed or suspended listing leaves the trusted set at once; its open orders stay billable until closed.
