# The account route contract

Shared text for the account broker round. Sections 1 and 4 are settled; the other agents (#734 the provider, #721 the page) build against this file.

## 1. App-to-app requests
Headers (distinct from the wallet route's, so neither can be replayed as the other):

    X-App-Id:              the caller's tapp app id
    X-App-Signed-Message:  base64 of the JSON below (keys sorted, no spaces)
    X-App-Signature:       EIP-191 signature of that JSON's bytes, by the caller's app signer

    {"action":"METHOD:path[?query]","audience":"<callee app id>","body_sha256":"<hex sha256 of the body bytes, empty body included>",
     "expires_at":<now+120>,"nonce":"<32 hex>","payload":{…},"type":"0g-app-request-v1"}

A request carrying both `X-App-Id` and `X-Wallet-Address` is 400. Otherwise the callee accepts only when all hold; a failure is 401
and consumes no nonce:
1. `type` is the literal above; `audience` is its own app id; `action` is this request's method and path; `body_sha256` matches.
2. `expires_at` is in the future and at most 300 s ahead (the caller writes now + 120, so the two clocks may differ by up to two
   minutes; a caller that wrote now + 300 would be refused as soon as its clock ran one second ahead); the nonce is unseen in the app nonce store (`auth:appnonce:<nonce>`,
   separate from the wallet store, kept until `expires_at`).
3. `X-App-Id` is trusted: the provider trusts exactly `BROKER_APP_ID`; the broker takes a check-in (§4) from any app and a usage report from an app that is
   `listed` or has open orders.
4. The recovered signer is that app's **app signer** from `AppResolver`.

`AppResolver.Resolve(ctx, appID) (signer, tlsPins, expiresAt, error)`:
- production: the provider's existing app-identity discovery (`internal/tee/identity.go`, `cmd/billing/attestor.go`), made generic
  over the app id: tapp `ResolveAppIdentity`, all nodes agreeing on `app_signer`, cached no longer than the lease, and the
  registration instance (`<registeredAt>:<owner>`) pinned exactly as for the attestor: `BROKER_INSTANCE` when set, else the first
  instance seen, kept in Redis. No signer, an instance change, or any error → refuse. Never the node signer.
- dev/test: `APP_SIGNERS=<app id>=<address>,…`, honoured only with `MOCK_TEE=true`.
- lookups for one app are shared (single flight), and a lease with less than 100 s left is refreshed in the background, so a request
  waits for a lookup only when there is no unexpired identity at all.
Outgoing calls pin the callee's TLS key to `tlsPins` (production only): the certificate the server presents **first** (the leaf, whose key
the handshake proved) must have a pinned SPKI hash. System roots, host name and expiry are not consulted: tapp's certificate is
self-signed. A pinned certificate further down the chain counts for nothing; anyone can append a public certificate. Both sides use
the one function `appauth.PinnedTLSConfig(pins)`.

## 4. Providers (broker)
**What a provider says about itself** (`GET /api/info`, public, over pinned TLS): `sealed_only`, and under `account`: `broker_app_id`, `rate` (§3), `payout`
(address, or empty = the app's owner), `region` (one of the names below, or empty), `checkin` (`{"state","note","at"}`, the broker's last answer). `GET /api/snapshots`
gives each snapshot an `image_hash` (`sha256:` + 64 hex, or empty when it could not be read): the digest that a sealed create's certificate names.
The region is the provider's own claim; nobody can prove where a machine stands. Names (`appauth.Regions`): `us-east`, `us-central`, `us-west`, `canada`,
`south-america`, `eu-west`, `eu-central`, `eu-north`, `middle-east`, `africa`, `india`, `asia-east`, `asia-southeast`, `australia`.

**Check-in.** `POST /v1/checkin`, app-signed (§1), body exactly `{"url":"https://…"}`. The provider sends it when it starts, then every minute until the first 200, then every
10 minutes. Nobody signs a listing; a provider that does not want to join sets no `BROKER_APP_ID`.
Answer 200: `{"app_id":"…","state":"…","note":"…","code":"…"}`. Others: 400 (body, url, app id), 401 (signature, or the app is not verified), 413, 429 `busy`, 503 (lookup).
`url` must be `https://` with a public host (no IP literal in a private, loopback or link-local range; re-checked at connect); no redirect is followed; every
call to a provider is pinned to the resolver's TLS pins outside mock mode, so the url can only lead to the app itself.

**The code that runs there.** The registry's `composeHash` is what the owner wrote; what a node really started is in its measured log, which the scan
verifies. The resolver's answer names the scan it used (`scan_url`, `scan_public_key`) and the app's nodes. For every node the broker reads
`GET {scan_url}/api/apps/{app_id}/events?signer={node}&operation=start_app&scope=all&limit=1000`, and the same with `operation=start_service`, over TLS pinned to
`scan_public_key`. Each event carries `digest_matches` and `payload` (`app_id`, `result`, `timestamp`, `compose_hash`, `volumes_hash`: file → hash, `image_hash`: service → digest).
- The approved releases stand in the file `APPROVED_CODE_FILE`, part of the broker's deployment, so its hash is measured too:

      {"releases":[{"name":"provider 0.6.0","retired":false,"compose_hash":"<96 hex>","images":{"sandbox":"sha256:…",…},
                    "files":{"config.yaml":"<96 hex>",…},"free_files":[".env","fullchain.pem","wildcard.pem"]}]}

- A start **matches** a release when the compose hash is equal, the images are the same services with the same digests, every measured file is in `files` with the same hash or
  in `free_files`, and every one of `files` was measured.
- A node's code is **approved** when every start of the app since the node's boot matches a release (also a failed start: it may have left containers running), every event of the
  answer has `digest_matches`, and the newest start (by `timestamp`; several with the same one: all of them) succeeded and matches a release that is not retired.
  An app is approved when all its nodes are. Its code name is that of the newest start; two nodes on two releases: both names, joined with `, `.
- Other apps that the same machine has started are kept as `other_apps`: they can reach into the provider's containers. The admin sees them; a new one raises an alert.
- With `MOCK_TEE` there is no scan: the check is off and the code is called `unchecked`.

**Admission.** A new provider with approved code waits for the broker's admin. Admins: the owner of `BROKER_APP_ID` in TappRegistry (read live, at most a minute old) and
`ADMIN_ADDRESSES`. An admission holds for the app and its owner: other approved code, another url, price or payout does not end it; another owner does (back to `pending`, alert).
`AUTO_ADMIT=true` admits by itself (as `auto`); default false.

**State**, the first that applies:
| state | when | create | start | stop, delete, usage of open orders |
|---|---|---|---|---|
| `stopped` | an admin stopped it | no | yes | yes |
| `suspended` | the last check failed for good, or three times for a passing reason | no | yes, but not when the code is not approved: 403 `provider_code_not_approved` | yes |
| `pending` | not admitted yet | no | yes | yes |
| `listed` | admitted, last check good | yes | yes | yes |

**Checks.** At every check-in, 10 minutes after the last one, every minute while failing, and for every provider once when the broker starts (the stored code is compared with
the list before the port opens). In this order: identity (§1), code, owner, `/api/info`, `/api/snapshots`. A passing failure (lookup or scan unavailable, an answer older than 15
minutes, timeout, connection error, 5xx) leaves everything as it is; the third in a row suspends. A definite one acts at once: code not approved, app no longer verified,
another `broker_app_id`, a rate below 0 or above 10^9. The next good check ends the suspension. `note` is one of a fixed set of texts.
The set of trusted app ids is rebuilt from the store at start, before the listener opens.

**Admin routes**, signed like a user's (§6), 403 `not_admin` for anybody else:
- `GET /v1/admin/providers` → `{"admins":["0x…"],"auto_admit":false,"releases":[{"name","retired"}],"providers":[…]}`, each provider:
  `app_id`, `url`, `state`, `note`, `owner`, `payout`, `region`, `rate`, `sealed_only`, `code` (name or empty), `running_code` (per node its newest start: `node`, `at`, `result`, `proven`, `release`, `compose_hash`,
  `images`, `files`: what the scan measured, also when it is not approved; `code_note` says why it is not), `other_apps`, `snapshots` (as in the price list), `first_seen_at`, `last_checkin_at`, `last_report_at`,
  `checked_at`, `open_orders`, `admission` (`{"state":"pending|admitted|stopped","by","at","reason"}`), `decisions` (the last 20: `at`, `by`, `action`, `reason`, `owner`).
- `POST /v1/admin/providers/{app_id}/admit`, body `{"owner":"0x…"}`: the owner the admin saw. Ends a stop too. 409 `owner_changed` when it is another one now, 409
  `code_not_approved` when the last check says so; admitting an admitted one answers 200 and changes nothing.
- `POST /v1/admin/providers/{app_id}/stop`, body `{"reason":"…"}` (1 to 200 characters).
  Both answer 200 with the provider's entry.

**Limits against strangers.** Anybody can send a check-in in any app's name. An app id has 1 to 128 characters of `A-Za-z0-9._-`; one the registry does not know is refused before the scan
is asked; at most 4 lookups of unknown apps run at once (else 429); a refusal is remembered for a minute; at most 200 providers that were never admitted are kept, the one
silent for longest gives way, and one that has been silent for 7 days is dropped.
**Time.** A check takes at most 30 s, and a check-in is answered after the check or, when one is under way already, at once with what is stored; a provider waits 45 s for the answer.
A url other than the stored one is taken over when `/api/info` answered there, so a wrong one cannot cut off running sandboxes. A code reading that fails for a passing
reason counts only when the last good one is more than 10 minutes old, as long as an identity lookup holds.

**Price list.** `GET /v1/listings`, public: admitted providers that are `listed` or `suspended`: `app_id`, `url`, `state`, `refresh_note`, `owner`, `region`, `code`, `rate`,
`sealed_only`, `snapshots` (`name`, `image_hash`, `cpu`, `mem_gb`, `disk_gb`, `hourly_micros`; empty for a suspended one). `pending` and `stopped` ones are not shown.
