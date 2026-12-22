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
