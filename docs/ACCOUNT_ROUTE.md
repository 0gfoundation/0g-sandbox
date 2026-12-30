# Account route (broker-placed sandboxes)

The 0G broker (a tapp app) places sandboxes on this
provider for a 0G Account, and the provider reports each account sandbox's
usage to the broker every minute instead of writing on-chain vouchers. The
wallet (chain) path keeps its routes, its prices and its settlement.

## When it is on

The account route is off unless `BROKER_APP_ID` is set. With it unset the
provider answers every app-signed request with 401 and behaves as before.

## Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `BROKER_APP_ID` | empty (off) | The broker's tapp app id. The provider accepts app requests only from this id. |
| `ACCOUNT_BROKER_URL` | (none) | Where usage reports and check-ins are sent (`POST <ACCOUNT_BROKER_URL>/v1/usage`, `POST <ACCOUNT_BROKER_URL>/v1/checkin`). Required with `BROKER_APP_ID`, and `https://` outside `MOCK_TEE`: the process refuses to start otherwise. |
| `ACCOUNT_PUBLIC_URL` | (none) | The address at which users and the broker reach this provider (`https://provider.example`). Required with `BROKER_APP_ID`; `https://` with a public host (no `localhost`, no private or reserved address), port 443 or 1024 to 65535, no user, query or fragment; a trailing `/` is dropped. The broker applies the same rule, so an address it would refuse stops the start. Under `MOCK_TEE` also `http://` and a local host. It is the url the check-in carries. |
| `ACCOUNT_REGION` | empty | One of `us-east`, `us-central`, `us-west`, `canada`, `south-america`, `eu-west`, `eu-central`, `eu-north`, `middle-east`, `africa`, `india`, `asia-east`, `asia-southeast`, `australia`. The provider's own claim; empty = not named. |
| `ACCOUNT_PAYOUT` | empty | The address the broker pays the provider's earnings to: `0x` and 40 hex digits, not the zero address, and in mixed case only with the right checksum, which finds a mistyped character; empty = the app's owner is paid. |
| `BROKER_INSTANCE` | empty | `<registeredAt>:<owner>` of the broker app registration this provider authorizes. Empty pins the instance first seen (kept in Redis). A re-registration or ownership transfer stops app requests until it is set. |
| `PRICE_USD_CPU_KSEC_MICROS` | (none) | Micro-USD per 1000 CPU-seconds. Integer ≥ 0. Required with `BROKER_APP_ID`: a price that was forgotten would sell for nothing, so 0 has to be written. |
| `PRICE_USD_MEM_GB_KSEC_MICROS` | (none) | Micro-USD per 1000 GB-seconds of memory. Integer ≥ 0, required likewise. |
| `PRICE_USD_DISK_GB_KMIN_MICROS` | (none) | Micro-USD per 1000 GB-minutes of disk. Integer ≥ 0, required likewise. |
| `ACCOUNT_MAX_STALE_SECS` | 600 | Seconds without a successful usage report after which every started account sandbox is stopped (reason `broker_unreachable`) and account-route create and start answer 503, until a report succeeds. Integer ≥ 0. An outage of the identity lookup alone does not count: a usage report that both sides send and answer under the known identity (§1, `IDENTITY_MAX_AGE_SECS`) keeps the provider fresh. |
| `IDENTITY_MAX_AGE_SECS` | 86400 | How long after its last verification the provider still goes by the broker's **known** identity - who signed a request and which TLS keys the broker has - for everything except a create and a start, while the lookup does not answer. Whole seconds, 0 to 604800, anything else refuses to start naming the setting; 0 keeps only a current identity, as before. The registry instance is still asked at every use; a word about the app ends the known identity at once. Log line when the provider begins to go by it, one when that ends, and an `identity_unverified` alert (warning, at most one an hour) after an hour. |
| `SCAN_PUBLIC_KEY` | (none) | The sha256 of the TLS key of the tapp scan that may name the broker's identity: 64 hex characters, with or without `0x`. Required with `BROKER_APP_ID` outside `MOCK_TEE`. Any other value refuses to start the process. |
| `APP_SIGNERS` | empty | Dev/test only (`MOCK_TEE=true`): `<app id>=<address>,…` used as the app-signer resolver instead of the tapp app-identity discovery. |

Non-integer or negative price values, and a negative `ACCOUNT_MAX_STALE_SECS`,
refuse to start the process.

With `BROKER_APP_ID` set, outside `MOCK_TEE` the account route cannot work
without the rest of the production identity, so the process refuses to start
naming the setting: `PROVIDER_KEY_SOURCE` must be `kms` (the broker cannot
verify a local key's signature), `TLS_ENABLED` must be true (the broker cannot
pin this provider's TLS key), `BACKEND_TAPP_SOCKET` must be set (app
identity discovery and the app TLS certificate both need the tapp daemon),
`SCAN_PUBLIC_KEY` must be set (it names the scan that may say who the broker
is), and `ACCOUNT_PUBLIC_URL` must be the provider's public address (the check-in
carries it and the broker reads everything else from it). In `MOCK_TEE=true`
all combinations load, except a missing or malformed `ACCOUNT_PUBLIC_URL`, a
missing price, an `ACCOUNT_REGION` outside the names above and an
`ACCOUNT_PAYOUT` that is not an address.

The three prices also appear in `GET /api/info` as
`account.rate` (with `account.broker_app_id`) when `BROKER_APP_ID` is set.

The provider takes the broker's identity and the attestor's identity only from
the scan that `SCAN_PUBLIC_KEY` names. An identity read through another
scan is a failed lookup: nothing is cached, the stored registration instance
in Redis is not touched, requests get what a failed lookup gives today (503
`{"error":"identity lookup failed"}`), the error is logged once a minute and
the `broker_scan` alert goes out once. A cached right identity keeps serving
until its lease ends, so a scan that changes under a running provider counts
only after that. An operator chooses his node's scan himself, and his own scan
could call anybody the broker: that is why a provider with a broker has to name
the scan. Without a broker the setting may stay empty; the attestor's identity
then comes from whichever scan the node's tapp names, and one line at startup
says so.

## Joining the broker

Nobody signs a listing. A provider that wants to join sets `BROKER_APP_ID`
(and `ACCOUNT_BROKER_URL`, `ACCOUNT_PUBLIC_URL` and its prices); when the
provider starts it sends `POST <ACCOUNT_BROKER_URL>/v1/checkin` with only its
public url, app-signed like a usage report. Until the first 200 it retries
every minute, then every 10 minutes, and every minute again after a failure.
The broker reads the rest — prices, region, payout, `sealed_only`, the
snapshot list — from the provider's own public routes (`GET /api/info` gives
`account.broker_app_id`, `account.rate`, `account.payout`, `account.region`
and `account.checkin`; `GET /api/snapshots` gives each snapshot an
`image_hash`).

`image_hash` is the digest in the certificate of a sealed sandbox of that
snapshot, found by the same check as a sealed create: the runner starts the copy
that Daytona made when the snapshot was created, so the copy has to hold the
image that the tag names. It is empty for a snapshot whose sealed creates are
refused: not active, built from a Dockerfile, with an entrypoint of its own, or
made before its tag moved to another image (create the snapshot again). The log
then says why. A hash is read at most every ten minutes. While the registry
cannot be read, the last one stands for up to an hour.

A new provider with approved code waits for the broker's admin, so the first
status is `pending`. The dashboard shows how the broker sees this provider on
the "0G Account" card: broker, status with the broker's note, prices, region
and payout. Each status and what to do:

| Status | Meaning | What to do |
|---|---|---|
| not checked in yet | No answer has come back from the broker. | Read the error line on the card; check that `ACCOUNT_BROKER_URL` is reachable. |
| pending | The broker knows this provider and is waiting for its admin to let it in. | Wait; the broker's admin admits or refuses it. Nothing is wrong on this side. |
| listed | Admitted and healthy: the broker can place sandboxes on this provider. | Nothing. |
| paused (suspended) | The broker suspended this provider (its last check failed for good, or three times for a passing reason). | Read the note on the card; fix what it names (often the code release or the identity) and let the next check-in end the suspension. |
| stopped (stopped) | A broker admin stopped this provider. | Talk to the broker's admin; running sandboxes keep running, no new ones are placed. |

A check-in that fails sets an error line on the card with its time
(`account.checkin.error` and `failed_at`); the last good answer stays with its
own time. The log has the cause.

| Error | Meaning |
|---|---|
| `the broker's identity cannot be read` | The scan does not say which TLS key the broker has. |
| `another machine answers in the broker's place: it has another TLS key` | What answers at `ACCOUNT_BROKER_URL` is not the machine the scan has verified. |
| `the broker does not answer` | No connection, or no answer in time. |
| `the broker refused it: <status>` | 401: the broker cannot verify this app; 400: it does not take `ACCOUNT_PUBLIC_URL`; 429, 503: it is busy or cannot ask the chain or the scan, the next try follows in a minute. |
| `the answer cannot be read` | It is not an answer of an account broker. |
| `the check-in cannot be written` | `ACCOUNT_BROKER_URL` is malformed. |

While the page cannot reach `/api/info` the card keeps what it has, with its
growing age, and says so. A pause raises `broker_suspended_us` and a stop
`broker_stopped_us`, again when the broker's note changes; an hour without a
successful check-in raises `checkin_silent` once. The check-in is its
own loop, 45 s at most each, one at a time, and starts when the server listens,
because the broker answers it by reading `/api/info` and `/api/snapshots`. A
slow broker delays no usage report, no request and no shutdown.

## Restarting the provider, and switching the account route off

- **An orderly stop archives every running sandbox**, account and wallet alike,
  because the containers do not outlive the node's runner. The order stays open:
  the run minutes end, the disk is billed on, and the user starts the sandbox
  again.
- **Before `BROKER_APP_ID` is emptied, or an image from before the account route
  is started, no account sandbox may be left.** Without the route nothing
  samples, reports or deletes them: they would stay on the node, unbilled, and
  only an admin wallet could remove them. So delist the provider, have the
  sandboxes deleted through the broker, and wait until
  `GET /api/account/orders` lists nothing: a record goes when the broker has
  taken its last item. Let the `stop:sandbox:*` keys drain too; the older image
  does not read their format.

## What the account route serves

App-signed requests from `BROKER_APP_ID` carry a payload with
`account_id`, `principal_id`, `key_id` (and `order_id` plus `rate` on
create, `rate` on start). The routes served:

- `POST /api/sandbox` — create. Sets the labels `daytona-owner=acct:<account_id>`,
  `0g-billing=account`, `0g-principal`, `0g-key`, `0g-order`, `0g-rate`.
  The order id is taken atomically before Daytona is called: a repeat of an
  in-flight order answers 409 `order_in_progress`, a finished order returns
  the existing sandbox, an order whose sandbox was deleted answers 409
  `order_closed`. A `rate` other than the provider's current one answers 409
  `rate_mismatch` with the current rate in the body.
- `GET /api/sandbox` — this account's sandboxes only.
- `GET /api/sandbox/:id`, `POST /api/sandbox/:id/start|stop|archive`,
  `DELETE /api/sandbox/:id` — only for the caller's own account sandboxes;
  every other route on the account plane answers 403 (labels, passthrough,
  ensure-billing). A sandbox the runtime no
  longer has answers 404: the broker takes it as a confirmed delete. When the
  lookup fails, or the labels do not decide and the ledger record cannot be
  read, the answer is 503, not 403.
- `POST /api/sandbox/:id/ssh-access` — enters the sandbox, as the wallet
  route does. The answer is the runtime's own token answer; any other method
  answers 405.
- any method on `/api/toolbox/:id/<rest>` with its query — the sandbox's own
  answer, streamed to the caller as it arrives, with the runtime's status,
  headers and body kept as they are.

Only `sealed` decides who can be entered, as on the wallet route. A plain
sandbox can be entered through both routes. A sealed sandbox never can: SSH
answers 403 `{"error":"sealed sandbox: SSH access not allowed"}` and the
toolbox answers 403 `{"error":"sealed sandbox: external access not allowed"}`.
A request with an `Upgrade` header answers 403 on the account route:
interactive work is what SSH is for, and there is no WebSocket.

The wallet route does not change for its users: same statuses, same bodies,
and its two lookups on SSH access are unchanged.

The broker's signature binds the method, the path and the query, and its
`X-App-Id`, `X-App-Signed-Message` and `X-App-Signature` headers are consumed
by the provider and never forwarded into the runtime. The body of an
app-signed request is at most 8 MiB on a toolbox path and 1 MiB on every
other app route; it is read only when the signature is right.

Whoever signs, a request is given 10 seconds for its header and 60 seconds for
its body, which is at most 1 MiB. A toolbox path takes 32 MiB in 10 minutes.
The answer may take any time.

An app-signed request whose identity lookup fails answers 503
`{"error":"identity lookup failed"}` (a failed nonce store 503
`{"error":"nonce store unavailable"}`), with the failure's detail in the log
only, so the broker retries rather than taking the request as finally refused.

Wallet users never see account sandboxes: they answer as a sandbox the caller
does not own, and they are excluded from wallet lists, chain billing, the
generator's billable set and the legacy broker session hooks. Admin routes
(archive-all, force-stop, force-delete, sessions) keep covering every
sandbox.

`SEALED_ONLY` and sealed creates apply on the account route as on the wallet
route.

## Usage reporting

A sampler lists Daytona sandboxes every 15 seconds (one list call per tick)
and records, per account sandbox and per whole minute, the seconds it was in
state `started`. A sandbox missing from the list is closed only on a positive
confirmation: a 404 on its own lookup, or a delete the provider itself
forwarded for it. Nothing is sampled for it meanwhile, so a close can be
late and bills no run time for the gap.

Two rules fill the windows a gap leaves (contract section 5):

- The record itself stores `missing_since` (the first) and `absent_last`
  (the most recent) when the sandbox is absent from a successful list
  (both cleared when it is listed again), so the marks survive a provider
  restart, a Redis outage or a sampler restart. When a gap of more than
  five minutes was one during which the record was missing and unconfirmed
  — more than five minutes between `missing_since` and `absent_last` — its
  windows are billed as not running.
- Every other gap — a provider outage, a Redis outage, a failing Daytona
  list — follows contract section 5: `run_secs` = 60 for each gap window if
  the last sample before and the first after both saw the sandbox
  `started`, else 0.

Whenever windows are filled for a gap longer than five minutes exactly one
alert says which rule was applied and how many windows it filled:
`acctusage_reappearance_gap` for the missing-and-unconfirmed rule,
`acctusage_gap_filled` for the contract rule. A batched alert carries the
first order id as its subject, so a second batch within the hour still
reaches the operator. A sandbox missing and
unconfirmed that repeats fires `acctusage_missing_unconfirmed` again every
six hours naming the order, the sandbox and how long it has been missing.
Windows are
sent to `POST <ACCOUNT_BROKER_URL>/v1/usage` oldest first, one request per minute
window, signed with the provider key; a non-200 leaves the window queued.
The broker accepts a window up to 6 hours 10 minutes old, so a window
kept for the full six hours still goes through. Unsent windows are kept
for 6 hours and then dropped with an error log and an
alert.

A close outlives its window: when the broker refuses it (400 or 422), or when
it is still unsent after those 6 hours, the close is stated again in the
current minute with `run_secs` 0 and `present` false. Refused a second time it
is given up and the record ends.

A minute and its ledger record are written by one script, and so are an
acknowledgement or a refusal and the window's removal from the queue, so a
crash or a failing Redis leaves both or neither. A read that fails is never
taken for a missing value: the report, or that record's sample, ends with the
error and is tried again on the next cycle. The other records are still
sampled; after three failures in a row the tick stops until the next one.

A minute with more than 5,000 sandboxes goes out as several reports of at
most 5,000 items, each acknowledged by itself. An answer that breaks off or
is longer than 4 MiB acknowledges nothing: that part is sent again.

A `stop` verdict from the broker stops that one sandbox; account-route
stops are stop only — an account sandbox is never archived by them. They
do not go through the wallet route's stop handler: up to eight are carried
out next to each other, each from the marker `stop:sandbox:<id>` (a value
that ends in `|account`). One that waits for its turn (below) takes none of
these eight places, and while all are taken the broker's requests for its
sandbox go first. One that Daytona refuses, or after which the
sandbox does not come to rest within two minutes, is given up, and the
answer to the next report brings it again.
The broker may name the same sandbox with `stop`/`stop_asked` on every
report until this provider has stopped it: a user's stop counts on the
broker whether the provider confirmed it or not (one that was not
confirmed from two minutes after the last start at the earliest), and the
broker answers its stop route within ten seconds no matter what this
provider does.

The broker's requests to start, stop, archive or delete one account sandbox
and the stops above take turns, in the order in which they came in: the
next one is looked at when Daytona has answered the one before, and not sent
at all when its caller has given up by then. An operator's own requests
(an admin's on the wallet route, `/force`, `/force-stop`, `archive-all`),
the stop for the size of a disk and the archive at an orderly stop take no
turn. A start that Daytona took, or may have taken (a 5xx other than 503, no
answer), ends every such stop that waits here or is under way; one that
Daytona refused leaves it. For that the marker is taken away before Daytona
is asked and put back after a refusal; when Redis does not answer, the start
is refused with 503 and not sent. The marker of a stop for the size of the
disk stays. The answer to a
report that went out before such a start came in may be older than the
start: a `stop` in it is left out, and the next report brings the word of
then. A create this provider refuses because
it has no room — Daytona's 400 whose message says `No available runners`
— is answered to the broker as 503
`{"error":"this provider has no room for another sandbox right now"}`, so
the broker moves the create on to another provider instead of handing the
400 to the customer.

A sandbox that is stopping counts for CPU and memory until it has stopped. So
when Daytona refuses a create or a start for one of the two, the provider sends
the same request once more a quarter of a second later, and while another sandbox
of the same owner is stopping or being deleted it waits for that, 12 seconds at
the most, and sends it again then. It stops waiting when the caller hangs up. A
stop frees no disk: a refusal for the disk is answered at once.

## Redis keys added

| Key | Purpose |
|---|---|
| `acct:ledger:<sandboxID>` | The account sandbox's ledger record (order, account, rate, spec, closed flag). |
| `acct:ledger:idx` | ZSET of ledger record ids by creation time. |
| `acct:win:<sandboxID>:<window>` | One sampled minute of one sandbox. |
| `acct:win:idx`, `acct:win:q` | ZSET indexes of windows; `q` holds the unsent ones. |
| `acctorder:<orderID>` | `inflight`, the sandbox id, or `closed`. A closed key is kept for 30 days after its sandbox was last listed. |
| `acct:report:last_ok` | Unix time of the last successful usage report (drives the stale rule). |
| `acct:hand:<sandboxID>` | The start of the last window handed to a report; a later write at or below it is refused. |
| `acct:ack:<sandboxID>` | The start of the last window the broker acknowledged. |
| `acct:aside:<sandboxID>` | The start of the last window moved aside after a broker refusal. These three marks expire after 7 days without a change. |
| `acct:retint:<orderID>` | A retire that is decided and not finished; the request or the next tick finishes it. |
| `auth:appnonce:<nonce>` | Seen app-request nonces (separate from the wallet store). |
| `identity:broker:<chain>:<registry>:<appID>:instance` | The broker app's pinned registration instance. |

The value of the shared stop marker `stop:sandbox:<sandboxID>` is `reason|token` since
0.4.0, before it was the bare reason. The token lets a give-up delete only the
marker its own signal chain owns. A stop queued by the account route appends a third
segment (`reason|token|account`): the stop handler then stops, never archives, without
asking anyone, also when the stop is picked up again after a restart; markers without it
are decided by labels plus the ledger as before.

### Rollback note

A rollback to a version before 0.4.0 must first let pending stops drain (an
empty `stop:sandbox:*`): an old build reads the whole `reason|token` value as the
reason, so a `disk_over_size|<token>` stop would be treated as an unknown, non-keep
reason and archived — copying a disk-over-size sandbox's filesystem into the
registry and MinIO — instead of only stopping it.

## When something is stuck

Two admin routes give the operator a way out when a record can never be confirmed
gone (`acctusage_missing_unconfirmed` keeps firing every six hours):

- `GET /api/account/orders` — wallet-signed, admin only. Lists ledger records with
  order, sandbox, account, order-key state, last sample time and missing-since
  (when a sandbox is absent from Daytona's list), newest first, at most 500; the
  body carries `"truncated":true` when more exist. Both routes answer 404 when
  `BROKER_APP_ID` is unset.
- `POST /api/account/orders/:order_id/retire` — wallet-signed, admin only. The
  signature must be request-bound (action `POST:/api/account/orders/<order>/retire`,
  `body_sha256`, resource id = the order) and must name this provider, whatever
  `AUTH_STRICT` says. Body: `{"reason":"…", "force":false}`.
  - **Decide.** Retire looks the sandbox up by id. A 404 or a `destroyed` answer
    allows it. Any other answer refuses it with 409 `sandbox_exists` and the
    sandbox's state; a failing lookup answers 503. `"force":true` allows it in
    both cases. A refused request, and one whose client left before the
    decision, changes nothing, then or later.
  - **Record.** An allowed retire is stored as an intent (order, sandbox, reason,
    wallet, force, whether a stop is due, time) before anything else changes. When
    the store does not confirm it the answer is 503, and the retire may still be
    carried out within 15 seconds: look at `GET /api/account/orders` first, then
    repeat the request.
  - **Finish.** When the sandbox may still exist (only with force) a stop, never
    an archive, is queued first and the answer says `"stop_queued":true`. Then the
    record closes through the sampler's one closing path: one `closed` item for
    the current minute (for the next one after a queued stop, or when that minute
    was already handed to a report), the order key `closed`, the delete intent
    cleared. The audit entry (`GET /api/audit-log`) is written and the intent
    removed in one step. When a step fails the answer is 500; the next tick, or
    a repeated request, goes on from the intent with the first request's reason,
    wallet and force.
  - A repeated request answers 200 while the intent is there and 409
    `order_closed` afterwards; an order this provider does not know answers 404.
  - Retire runs under the sampler's one mutex: it waits at most 20 s for a tick
    and then answers 503 `sampler busy`. Without the account route's sampler it
    answers 404. The record leaves the ledger once the broker acknowledges the
    closed window.

Alerts this route raises, and what each means:

| Alert | Meaning |
|---|---|
| `acctusage_missing_unconfirmed` | An order's sandbox is missing from Daytona's list and its lookup never answers 404. Names the order, the sandbox and how long it has been missing; repeats every six hours; retire the order once you know it is gone. |
| `acctusage_order_retired` | An operator retired a stuck order through the admin route. |
| `acctusage_reappearance_gap` | Windows were filled for a gap over five minutes during which the record was missing and unconfirmed; the gap is billed as not running. Says the window count. |
| `acctusage_gap_filled` | Windows were filled for a gap over five minutes under contract section 5 (run_secs 60 when started on both sides, else 0). Says the window count. |
| `acctusage_closed_order_listed` | A closed order's sandbox is still listed ten minutes after closing; the sampler queues a stop. |
| `acctusage_adoption_failed` | A listed account sandbox has broken labels and no ledger record; it could not be adopted. |
| `acctusage_unsent_window_aged` | The oldest unsent usage window is over thirty minutes old. |
| `acctusage_report_refused` | The broker refused a usage report (4xx); the windows were moved aside. |
| `acctusage_provider_stale` | Usage reports have failed past `ACCOUNT_MAX_STALE_SECS`; started account sandboxes were stopped. |
| `acctusage_provider_recovered` | The provider is reporting again after a stale episode. |
| `acctusage_windows_dropped` | Aged windows were dropped after the aside expiry. |
| `broker_suspended_us`, `broker_stopped_us` | The broker's answer moved this provider to `suspended` or `stopped`: it gets no new sandboxes, those that run go on. Once per change of the status or of the broker's note, which is in the alert. |
| `checkin_silent` | No check-in has succeeded for an hour, once per silent episode. The alert carries the last error. |
| `stop_label_decision_gave_up` | The stop handler could not decide account vs chain ten times in a row; the alert says whether the marker was removed, left to a newer signal, or the store errored. |
