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

## Storage

One SQLite database (`modernc.org/sqlite`, pure Go) behind a single `Store` interface, with tables for listings, orders, usage windows keyed `(provider app id, sandbox id, window_start)`, the account outbox and account states. Every write that carries money or an order runs in a transaction.
