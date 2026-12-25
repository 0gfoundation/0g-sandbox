# Account broker

`cmd/acctbroker` is the account broker: users holding a 0G Account signed key ask it for sandboxes; it picks a listed provider, places the sandbox there, checks the usage each provider reports and bills the 0G Account service. Providers are third parties and are not trusted to compute money: the broker computes every amount from the rate it quoted.

Until the account service can be reached, the implementation of `AccountClient` (`internal/acctbroker`) used in tests and local rigs is an in-process fake driven by a JSON file (`internal/acctbroker/accountfake`), refused on mainnet; `internal/acctbroker/accounthttp` speaks to the real service over its HTTP interface.

## For users

Users reach this broker with `cmd/user`, exactly as they reach a provider: the same `create`, `list`, `start`, `stop` and `delete` commands, with `--api` pointing at the broker. What differs — pinning the broker's TLS key, choosing between providers, limiting the price, reading the price list, and what the error codes mean — is documented in [CLI.md](CLI.md): `listings`, the new `create` flags, `--tls-pin` and a worked example against a broker.

The TLS pin a user needs for `--tls-pin` (or `USER_TLS_PIN`) is the SHA-256 of the TLS key of the broker's app id, from the scan: the broker serves the app's own attested TLS certificate, which no public authority signed, and the tool refuses the connection until the user names that key.

## Environment

Everything the program reads.

| Variable | What it is for | Default | In production |
|---|---|---|---|
| `BROKER_APP_ID` | this broker's tapp app id; providers name it in their own `BROKER_APP_ID` | — | required |
| `BACKEND_APP_NAME` | the app id the tapp daemon runs this process under | — | required, equal to `BROKER_APP_ID` |
| `BACKEND_TAPP_SOCKET` | the tapp daemon's socket, `/run/tapp/tapp.sock`: the signing key, the TLS certificate and other apps' identities come from it | — | required |
| `CHAIN_ID` | chain of the registry | `16602` | `16661` is mainnet |
| `RPC_URL` | chain RPC, only read: who owns a provider's app (`TappRegistry.getAppInfo`) | — | required |
| `TAPP_REGISTRY` | TappRegistry contract, where the owner of a provider's app stands | — | required |
| `ACCOUNT_URL` | the account service's root, `https://host[:port]`, with no path, query, fragment or user; plain `http://` only while `MOCK_TEE` is set. Exactly one of this and `ACCOUNT_FAKE_FILE` must be set. The database is bound to one kind of account service, and a `DB_PATH` once used with the stand-in — also one from before this rule that has orders — is refused with a message that says to point `DB_PATH` at a new file | — | required |
| `ACCOUNT_FAKE_FILE` | JSON file of the stand-in for the account service (below); required while the real account service is not used, and exactly one of this and `ACCOUNT_URL` must be set. The database is bound to one kind of account service, and a `DB_PATH` that belongs to the real one is refused with a message that says to point `DB_PATH` at a new file, or set `ACCOUNT_URL` | — | refused on mainnet |
| `ACCOUNT_MAX_ITEM_AGE_SECS` | how old a usage item may be when the account service looks at it; a whole number from 3600 to 2592000 | `604800` | choose it with the service's operator |
| `ACCOUNT_STALE_SECS` | how old a stored verdict may be before it answers `stop` with `account_unreachable`; a whole number from 600 to 604800 | `86400` | one day: what runs goes on through an outage and is answered for a while after it |
| `IDENTITY_MAX_AGE_SECS` | how long after its verification an identity still counts when no current one can be brought; `0` means only a current one does; a whole number from 0 to 604800 | `86400` | what runs goes on while nobody can verify a provider |
| `DB_PATH` | the SQLite file | `./acctbroker.db`; `/data/acctbroker.db` in the image | on a volume |
| `PORT` | the port the program listens on | `8080` | serves TLS |
| `ALERT_WEBHOOK_URL` | webhook for alerts | empty: alerts are only logged | recommended |
| `ALERT_DEDUP_WINDOW_SECS` | how long the same alert is held back | `300` | |
| `USAGE_KEEP_DAYS` | how many days of per-minute usage windows are kept; a whole number from 7 to 3650 | `30` | bigger means a bigger file, smaller means a shorter audit trail |
| `MOCK_TEE` | development: the key from `MOCK_APP_PRIVATE_KEY`, identities from `APP_SIGNERS`, plain HTTP, no TLS pins. **Any** value switches it on, `false` too | empty | leave it empty; refused on mainnet |
| `MOCK_APP_PRIVATE_KEY` | with `MOCK_TEE`: the signing key, hex | — | never |
| `APP_SIGNERS` | with `MOCK_TEE`: `<app id>=<address>,…` | — | never |
| `APPROVED_CODE_FILE` | the JSON list of approved releases (`docs/APPROVED_CODE.md`); part of the deployment, so its hash is measured too | — | required |
| `ADMIN_ADDRESSES` | comma list of wallets that may administer providers, beside the owner of `BROKER_APP_ID` | empty | optional |
| `AUTO_ADMIT` | admit a pending provider by itself at the end of a good check, recorded as `auto`; it never ends a stop | `false` | optional |
| `GRANTEE_APPS` | comma list of the only app ids that a key may allow to order for it (below); an empty name or the same name twice stops the start | empty: nobody | optional |
| `TLS_CERT_FILE` | a PEM chain to serve instead of the attested app certificate. The broker serves it only while its leaf was issued for the attested key and is valid now; anything else — another key, expired, not yet valid, not PEM, unreadable — falls back to the attested one with one log line that says why, and a bad file never stops the start. When the served chain expires while running, the broker goes back to the attested one by itself; callers pin the key, so nothing breaks for them. The file is read once, at start: a renewed certificate needs a restart | empty: the attested app certificate | optional |

A required setting that is missing stops the start with a message that names it. In production the signing key is the app's key from the KMS, not the node's, and the TLS certificate is the app's attested one: both stay the same after a restart and on another machine.

## The account service

The broker asks the account service five things over HTTPS: which account, principal and key stand behind a wallet; a fresh verdict for the three of a start; whether a usage report was taken; the feed of changes; and whether an account's data may be reclaimed. Every call is signed by the broker's app signer and tried once, so the caller decides what to do when it fails.

While the scan or the account service cannot be reached, what runs goes on. Usage reports, a list, a get, a stop, an archive, a delete and the way into a running sandbox go by what was verified last: an app's identity for `IDENTITY_MAX_AGE_SECS`, and a wallet's key for `ACCOUNT_STALE_SECS`. Every minute that arrives is written down and charged later. What begins something waits: a create, a start, a check-in, a new grant and the account view answer 503 until the service they need answers again. A definite no counts at once: an app that is not verified any more, or a wallet that has no key, is forgotten.

The broker registers itself at its start with its app id, and again when a call is answered as if nobody knew it. It listens at once. Until the registration is answered, and whenever the service cannot be reached, requests that need it are answered as during an outage, 503 `account_unavailable`, and sandboxes that run go on for as long as `ACCOUNT_STALE_SECS` allows. The log says why it is not registered yet (`not registered with the account service yet`), once for each reason and then every ten minutes.

Three alerts belong here, each at most once an hour:

- `account_registration_refused`: the service refused the registration, with the status, code and message of its answer; the broker tries again every 5 minutes. Usually its app id is not known there, its key is registered for another app, or what answers at `ACCOUNT_URL` is not the account service. "Not yet" is no refusal: while the scan has not seen the broker's node (403 `not_attested`) and during an outage it tries again every 30 seconds and tells nobody.
- `account_unreachable`: the feed of changes has failed for five minutes, with since when, the last error, and when the first sandbox will be stopped for it: the oldest stored verdict of an open order plus `ACCOUNT_STALE_SECS`. Look at the URL and at the service.
- `identity_unverified` (warning): the broker has gone by the identity of an app it cannot verify for an hour, with the apps, the last error, and when the first one's day is over (`IDENTITY_MAX_AGE_SECS` after its verification); at most one an hour for the whole broker. The log says when each app began to go by its last identity and when that ended.

Whoever operates the account service gives the broker's app id a product `sandbox` with the scopes `lookup` and `usage` and three charges: `cpu` per 1000 cpu-seconds, `mem` per 1000 GB-seconds and `disk` per 1000 GB-minutes, which goes on while a sandbox is stopped. An item carries the quantity, the provider's rate and the amount the broker computed from them; the service computes the amount again and refuses an item where the two differ.

## Routes

| Route | Who | What |
|---|---|---|
| `GET /` | any | the broker's own page: the offers, the caller's sandboxes and, for an admin wallet, the providers waiting to be let in |
| `GET /healthz` | any | liveness |
| `GET /api/info` | any | `app_id`, `signer`, and `provider_address`, the same address under the name that the clients of the wallet route sign for |
| `POST /v1/checkin` | any app, app-signed per §1 | a provider reports itself; the broker checks it (contract §4). A provider's name is its app id: at most 64 characters of letters, digits, dot, underscore and hyphen, because that is what the account service takes of the provider of a charge; a longer name that an older database holds takes no new creates (`provider_not_listed` in `tried`), and what runs there goes on |
| `GET /v1/listings` | public | the price list: every provider an admin has let in once, with its `state` (only `listed` ones take orders and show `snapshots`), `signer` (its app signer, empty until the broker has looked it up), `owner`, `region`, `code`, `rate`, `sealed_only` and each snapshot's `image_hash` |
| `GET /v1/admin/providers`, `POST /v1/admin/providers/:app_id/admit`, `POST /v1/admin/providers/:app_id/stop` | the admin wallets | the admin view, admitting a provider and stopping it |
| `POST /v1/admin/usage/resend` | the admin wallets | ask for the charged minutes since a moment to be sent to the account service again, after it was restored from a backup (below) |
| `POST /v1/usage` | listed providers, app-signed per §1 | contract §5 usage reports; at most 4 MiB and 20,000 items |
| `POST /api/sandbox`, `GET /api/sandbox/:id`, `POST /api/sandbox/:id/start|stop|archive`, `DELETE /api/sandbox/:id` | users (§6 wallet signature), or a grantee app on its own orders (below) | sandbox lifecycle, forwarded to the provider on the account route (§2) |
| `GET /api/sandbox` | users (§6 wallet signature); `?on_behalf_of=0x…` lists what a grantee app ordered for that key | an array of the account's sandboxes, each as its provider describes it now, with the order's size, `provider_app_id`, `rate`, `hourly_micros`, `stopped_hourly_micros` (what an hour costs while the sandbox is stopped or archived: the disk alone, by the same formula and rounding) and `ordered_at` (unix seconds of the broker's clock). `stopped_hourly_micros` stands wherever `hourly_micros` stands: create answer, list, get, account and the price list. The providers are asked side by side, 10 seconds in all; a sandbox whose provider does not answer or does not name it has the state `unknown`. A deleted one is no longer listed |
| `POST /api/sandbox/:id/ssh-access` | users (§6 wallet signature) | an SSH token of an open sandbox of the account (below): any usable key of the account may ask, the connection then goes from the user straight to the provider, and entering moves no order to another payer. The answer is built by the broker: `sshCommand` must be `ssh`, at most one `-p <port>` with a port 1–65535, and one `<token>@<host>` — a token of `A-Z a-z 0-9 . _ -` up to 256 characters not beginning with `-`, a host of letters, digits, dots and hyphens not beginning with `-`, no repeated spaces, tabs or line breaks — with the same token as the answer's `token` and an `expiresAt` that is a time; anything else is 502 `provider_answer_invalid`. `localhost` stands for the provider's own host, a name or an IP address. The command the user reads is put together again from these parts, so no third-party provider gets text into a user's shell |
| every method on `/api/toolbox/:id/<rest>` | users (§6 wallet signature) | commands and files, forwarded to the sandbox's own toolbox as the user wrote the path and the query (below) |
| `GET /v1/account` | users (§6 wallet signature) | what the account sees about itself, one signature for everything: the verdict (`serve`, `reason`, `left_micros`, `resets_at`), its own three fields (`key_address`, the lower-case wallet of the key that signed; `sponsored`, true when another account pays for this one; `resets_at`, the unix seconds at which the broker's stop of this account ends by itself, 0 when no stop is in force), the open orders' count and `running_hourly_micros` (the same at-rest rule as the pre-check), `spent` as `today_micros` and `month_micros` by UTC day from `account_spend`, and `sandboxes`, the same array as `GET /api/sandbox`. `left_micros` is the smallest remainder of the verdict's scopes this key may see, `null` when none it may see has a limit: the `payer` scope — what the account that pays still has — is shown only to an owner (`role` `owner`) of an account that pays for itself, and to nobody else, so a member never learns the balance of the company. A key that is not usable gets the error every user route gives it; when the account service does not answer, 503 `account_unavailable` |

Every other route answers 403 `not_offered`, and so does a websocket (an `Upgrade` header) on the toolbox route. Background loops: listings refresh every 10 minutes (a failing or suspended listing is retried every minute), the outbox drain, the delete pass and the reaper every minute; the account service's feed is followed all the time. Each drain that charged something logs one line, `usage charged`, with the number of accounts and windows, the sum in micro-USD and the oldest and newest window: on a TEE node nobody can open the database. The delete pass and the reaper walk their rows provider by provider, the providers side by side with four calls at a time for each and sixty-four calls in all, where a provider that waits for its own slot takes none of the sixty-four; the per-provider slots persist across passes, so calls left over from the last pass count against their provider, and one provider that hangs or refuses starves nobody else's deletes and nobody else's reaping.

## Into a sandbox

Any usable key of a sandbox's account may enter it, as it may start, stop and delete it; entering moves no order to another payer. The body of every user route is read only after the message, its signature and the key were found good and its hash was compared with the message's `body_sha256`, so nobody makes the broker hold a body.

`POST /api/sandbox/:id/ssh-access` (no body): the order must be `open` — a sandbox of another account, a deleted one or one still `placing` answers 404 `not_found`. The provider is asked once with the broker's own signature; a provider's 401 is about the broker, never the user, so the user gets 502 `provider_unreachable`. The provider's error answers keep their status (a sealed sandbox: 403 `sealed sandbox: SSH access not allowed`).

Every method on `/api/toolbox/:id/<rest>`: the path goes on as the user wrote it (`r.URL.EscapedPath()` and the raw query), after the check that it reads only one way, which is the provider's own rule (`internal/proxy/pathguard.go`): a backslash, or `%2e`, `%2f`, `%5c`, `%25` in the path answer 400; a segment `.` or `..` and `//` are answered with a redirect to the path without them, which needs a signature of its own. The query is free. The request body is at most 8 MiB (413 `too_large`), the answer at most 256 MiB and 10 minutes, and past either the connection is cut, so the user's client sees a broken transfer and never a short file. Of the request's headers only `Content-Type` goes on. The status and the body are the sandbox's own, each piece handed on as it comes; of its headers only `Content-Type`, `Content-Length`, `Content-Disposition` and `Cache-Control` pass. An `Upgrade` header answers 403 `not_offered`, HTTP/1.0 505 `http_1_1_needed`: there an answer that breaks off ends like a whole one. A provider's 401 is 502 `provider_unreachable`.

Time: a transfer may take long as long as it moves. An upload has 10 minutes and may pause 30 seconds, then 408 `too_slow`; an answer has 10 minutes, and a user who leaves a piece of it (32 KiB at most) lying for 30 seconds loses the connection and the place. A sandbox that says nothing for a while costs the user nothing. The server's own limits (a minute to send a request, 10 minutes for its answer) hold everywhere else, and over HTTP/2 a connection that takes no byte for 30 seconds ends.

What a provider may do to the broker: no answer is taken with a status below 200 or above 599 — a 101 would hand over the bare connection, which no limit ends — nor with headers of more than 64 KiB, and no connection is kept for the next call, since what a provider sends on an idle one would land in the broker's log. All of it counts as no answer: 502 `provider_unreachable`.

Places: at most 8 transfers at a time for one account and 64 in all, SSH included; one more, of the account or in all, answers 429 `busy` with `Retry-After: 1`. A place is taken after the key is checked and the order found and before the body is read, and given back on every way out, also when the user goes away. Nothing is written per request but the nonce: transfers hold no database connection, so while 64 transfers hang a provider's usage report is still answered within a second and a charge pass still runs, and 64 hanging transfers cost the broker no more than their request bodies and 64 KiB each for the answer.

The broker keeps nothing of a transfer: one log line per request with order, provider, route, status, bytes and duration — never the path behind `/api/toolbox/<id>/`, a body, an answer or a token. Bigger files go over SSH, which the broker never touches.

## Grants: an app may order for a key

One signature lets an application order sandboxes for the key that signed the grant, so AgentDNA's attestor can start and stop agents while nobody is at the wallet. Who may be allowed is fixed by the broker's operator: only an app named in `GRANTEE_APPS` (its app id, resolved like every app), never a page or an admin route. `GET /api/info` names them as `grantee_apps`.

The routes are the provider's owner grants, signed by a key that may use `sandbox`:

| Route | What |
|---|---|
| `POST /api/grants` | allow an app. The body is `{"actions":["create","start","stop","delete"],"valid_until":<unix seconds>}`; `valid_until` is required, in the future and at most 366 days ahead. The signed message's `payload` repeats the body, so the wallet shows what is allowed and until when; otherwise 400 `bad_request` with `"field":"payload"`. Each field stands there once and is spelled as here, without escapes, and so does the name of each field of the message itself, with nothing behind the message: what the wallet shows is what is stored. (Outside `payload` a value may be escaped as JSON allows; it counts unescaped.) The grantee the message's `resource_id` names must be the signer address of an app in `GRANTEE_APPS` (the zero address and the signer itself are refused); an address nothing matches is 403 `grantee_not_allowed`, and a broker whose registry does not answer is 503 `registry_unavailable`. The registry is asked here only: using a grant never waits for it. One grant per key and app; a new one replaces it. What the key revokes or grants while an older request still waits for something stays: the older one is answered 409 `superseded`. The answer adds `app_id` |
| `GET /api/grants` | the key's grants, ended ones left out. Needs the signature only |
| `DELETE /api/grants/:grantee` | revoke. Needs the signature and the store only: neither a suspended key nor an account service that does not answer stands in the way of a revocation |
| `GET /api/grants/:owner/:grantee` | one grant, signed by one of the two; everybody else gets the 404 |

**Who pays:** the key that signed the grant, with its account, its principal and all their limits, as if it had sent the request itself. The broker keeps no limit of its own for a grant, no share and no second budget. A grantee's request is signed like every other, with its own address, and names the key that pays in the query, which is part of the signed `action`: `POST /api/sandbox?on_behalf_of=0x…` needs a live grant naming `create`, `GET /v1/account?on_behalf_of=0x…` any live grant, otherwise 403 `no_grant` (403 `grantee_not_allowed` where the key's grant is for an app that `GRANTEE_APPS` does not name any more: another signature would not help); `GET /api/sandbox?on_behalf_of=0x…` lists the open orders the app placed for that key and needs none; it is signed without a body. The query given twice, with no address, with the caller's own address, or on any other route, and a query that cannot be read, is 400 `bad_request` with `"field":"on_behalf_of"` (behind `/api/toolbox/:id/` the query belongs to the sandbox). On the routes of one sandbox nothing is added: an order remembers who created it and for which key, and after the signature the broker looks for an open order with this sandbox id that this caller ordered.

**What goes on after the end.** A grant that ends or is revoked stops new creates and starts at once: the broker looks at it again in the transaction that writes the order or the start, for every provider it tries, so a request that was under way when the revocation was answered gets 403 `no_grant`. Only an order or a start that was written by then goes on. What already runs goes on and is billed until a key of the account or the grantee stops it: get, list, stop, archive and delete of what the app created need neither a grant nor an answer of the account service, they only end spending. An app taken off `GRANTEE_APPS` may do nothing at all, whatever its grants say: every request about a sandbox it ordered that is neither deleted nor being deleted is 403 `grantee_not_allowed`, and the key that pays, or another of its account, stops and deletes it. So take an app off when its sandboxes are gone, or when its key is no longer safe; and never let an app on the list lose its last node in the registry, or its app id is free for somebody else. A `start` needs a grant naming `start` of the key the order was placed for, also when another key of the account has started the sandbox since; the app still in `GRANTEE_APPS`; and that key still usable and still on the order's account (403 `payer_moved` when it has gone to another one). A caller that no account knows but that a grant or an order names as grantee gets 404 `not_found` for a sandbox that is gone or not its own, never `unknown_key`; a repeated delete is answered 202 while it is under way. Never for a grantee: what somebody else created, SSH and commands (there it is what its own address is, as today), admin routes.

A create and a start by the grantee move the order's spending to the paying key like the key's own calls, and every entry of `GET /api/sandbox` and `GET /v1/account` that was ordered by an app carries `"ordered_by":"<app id>"`. The app that ordered a sandbox is the only one that starts it: a start by a key of the account is 409 `{"error":"ordered_by_app","app_id":"…"}` before anything is written or anybody asked — only the app knows what has to run in it, and on its own a start would cost money and do nothing. The keys of the account stop, archive, delete and read it. Every create and start by a grantee is one log line: app, action, order, key that pays.

## Stops

`POST /api/sandbox/:id/stop`, by a key of the account or by the app that ordered the sandbox: the broker first writes `stop_asked_at` (its own clock) into the order, in the database before the provider hears of it; when that write fails the answer is 500 and nothing was sent. A client that leaves does not take it back. A report that names the sandbox with run seconds while a stop is in force is answered `{"verdict":"stop","reason":"stop_asked"}` — the provider learns of the stop with every report until it has stopped the sandbox. Whatever the provider answers, the stop stays in force; a start that is taken on ends it, one that is taken back because the provider refused it leaves it as it was. One start of an order is under way at a time: another one waits for it 10 s at most, then it is 409 `start_under_way`. A start gives way to every stop that came in after it, also while it waited or while the account service was asked: 409 `stopped_since`, nothing was sent, the stop stays.

**What a stop does to the bill.** Nothing ran before it was ordered: seconds from before the create was taken on are never charged, so a provider whose clock is behind goes without what it is behind. From the moment a stop counts no run seconds are charged until the order is started again, and from then on the order counts as at rest. It counts from the moment it was asked for, with one exception, the two minutes after the order's last start: there a stop that the provider confirms (with a 2xx, or a 404 of its own) counts from that answer, and one that it has not confirmed counts from the end of the two minutes. A runtime refuses to stop what is still coming up, and at the provider a stop waits behind what came in before it; what runs meanwhile would run for nothing. The create is the first start, from the moment its provider answered; a start that the provider refused is one too while a stop is in force, so the two minutes after pressing start are charged as they ran, whatever became of it. (A stop that the provider carried out while such a start was under way counts as not confirmed: nothing ran, so nothing is charged, but the account's limits count the sandbox as running until the two minutes are over.) The broker keeps from when to when each ended stop counted for seven hours, longer than a minute may arrive late, so a late minute is measured against the stops of its own time: of a window's 60 seconds those outside every stop can be charged. A delete ends the bill by the same rule; the queue's next try counts when it is confirmed. Disk is billed as always.

**A minute that arrives twice** (its answer was lost) is billed once and answered as things stand now: a sandbox that was started since is told `continue`, not the older `stop`. Other numbers in the repetition raise an alert, the first ones stay.

**A provider that goes on.** Once it has been told `stop`, for whatever reason, it is paid for five more windows that began afterwards; the next ones are recorded without run seconds, and the first of them raises one `provider_ignores_stop` alert. A `continue` or a start wipes the slate. Windows from before it was told are billed as they ran, however late they come.

**The answer.** The caller is answered after 10 s at the latest: with the provider's answer when it is there by then and is a 2xx or a 404 of the provider's own (JSON; a proxy's page is not its word), otherwise with 202 `{"id":"…","state":"stopping"}`; the call goes on outside the request under its own 60 s limit, one call at a time per stop, and whoever asks again meanwhile waits for the one under way; a stop after another start is a stop of its own. One archive of a sandbox is on its way at a time too, so that a crowd of them does not stand in front of a stop. A broker that dies between the write and the call has the stop in its database: the next usage report stops the sandbox, no repair job is needed. While a stop is in force the list, the account and the single get add `stop_asked_at` and `run_charged_until`, the moment it counts from (unix seconds), and `stop_reason` when the broker had the sandbox stopped (`no_funds`, `key_unusable`, `account_unreachable`, `stop_asked`, …).

A delete answers within the same 10 s: what the provider confirms (a 2xx, or a 404 of its own) is handed on as it came, everything else is 202 `{"id":"…","state":"deleting"}` while the call goes on under its claim, so a provider that says nothing holds a caller for 10 s and no longer. Of these 10 s the account service gets 5 s to name the key, as on every signed request, and on a create and a start 10 s for its verdict; after that the answer is 503 `account_unavailable`.

**Clients that leave.** Once its signature is verified, a create, start, stop, archive or delete goes on without its client: what the provider made is an open order that the list shows and the account pays for. Whoever got no answer looks at the list before asking again.

## Who is asked next on a create

The broker tries up to three candidates, cheapest first. It moves on after every answer that says "not here" — any 4xx except a 409 that is not `rate_mismatch` (a 401 is about the broker's own signature), a 503, and a create that could not be sent. A 5xx other than 503, an answer that never came and a 2xx with an unusable answer end the create (something may have been created there); such a provider, and one that took more than 20 s to refuse, is tried after all others for the next 10 minutes, until it answers a create another way, and a create that names it still goes there. No further provider is asked once 60 s have passed since the request came in, the time of the account service included. When nobody took it, the customer hears 409 `rate_mismatch` if a price changed on the way, else the first refusal that was about the request (a 4xx except a 401), as that provider gave it, else 503 `create_failed` with `tried`.

## Deletes

`DELETE /api/sandbox/:id` closes the order and queues the provider delete in one write before the provider is called; when that write fails the answer is 500 `internal_error` and nothing was sent. The row is then sent at once by the one sender that serves the user's delete, the queue, the reaper and a create answer that is not accepted. Confirmed (a 2xx, or a 404 of the provider's own) the user reads the provider's answer as it came; anything else — the provider could not be reached or did not confirm — is 202 `{"id":"…","state":"deleting"}`, and the queue repeats the delete with its backoff until it is confirmed, up to 24 hours and one alert. A second delete of the same sandbox while the first is under way or queued answers 202 `deleting`, not 404, until the delete is confirmed. Right before a queued delete is sent, the broker asks whether another open order holds that sandbox at that provider; the row is finished, nothing is sent and one alert of the kind `queued_delete_hits_open_order` names both orders.

A usage item that names a sandbox of an order the broker abandoned, placed at this provider for this account, queues the delete of that sandbox, retried like every queued delete. At most three leftover deletes are ever queued for one order: a fourth raises one alert of the kind `leftover_delete_cap` and queues nothing. An order id the broker has no record of never causes a delete.

## Running locally with the fake

1. Create the account file, e.g. `/tmp/account.json`:

   ```json
   {
     "keys": {"0xUSER": {"account_id": "acc-1", "principal_id": "pr-1", "products": ["sandbox"]}},
     "balances": {"acc-1": 1000000000}
   }
   ```

   `0xUSER` is the address of the user's key; the key's id is its address. Once a balance is
   used up the fake answers like the account service: `stop`, reason `no_funds`. Balances are
   kept in memory, so a restart starts them again from the file.

2. Start the broker:

   ```sh
   BROKER_APP_ID=broker-1 PORT=8080 DB_PATH=/tmp/acctbroker.db \
   MOCK_TEE=true \
   MOCK_APP_PRIVATE_KEY=<hex key of the broker's app signer> \
   APP_SIGNERS='prov-1=<provider app signer address>' \
   ACCOUNT_FAKE_FILE=/tmp/account.json \
   go run ./cmd/acctbroker
   ```

   With `MOCK_TEE=true` no chain RPC is required and the code check is off (the provider's code reads `unchecked` and counts as approved); without `MOCK_TEE` a real `RPC_URL`/`TAPP_REGISTRY` pair is required, because a provider's owner is read from TappRegistry.

3. A provider joins with `POST /v1/checkin`, app-signed per §1, body `{"url":"https://…"}`: it is sent when the provider starts, then every 10 minutes, and every minute after one that failed. The answer is `{"app_id","state","note","code"}`. With `MOCK_TEE=true` the url may be plain http; otherwise it must be `https://` with a public host, port 443 or 1024 to 65535. A new provider waits in `pending` until an admin admits it (or `AUTO_ADMIT=true` admits it at the end of a good check): send `POST /v1/admin/providers/<app id>/admit` with body `{"owner":"0x…"}` and the wallet headers of §6, signed by the owner of `BROKER_APP_ID` or a wallet in `ADMIN_ADDRESSES`.

4. A user creates a sandbox with `POST /api/sandbox` and the wallet headers of §6 (`X-Wallet-Address`, `X-Signed-Message`, `X-Wallet-Signature`), the same as on a provider's wallet route; the signed message must carry `body_sha256` (with or without `0x`) and `provider` = the broker's address from `GET /api/info`. `cmd/user` signs like this: `USER_KEY=<the account's key> go run ./cmd/user create --api http://localhost:8080 --snapshot <name>`; `list`, `start`, `stop` and `delete` work the same way.

5. Providers report usage every 60 s with `POST /v1/usage`, app-signed per §1, named after their `X-App-Id`. The broker answers with per-sandbox verdicts and, once the outbox drains, reduces the fake account's balances.

## Keys, sandboxes and charges

An account's keys share its sandboxes: any usable key of an account may view, start, stop, archive or delete a sandbox another key of the same account created. Whoever starts it pays for it: a start needs a serving verdict for the `(account, principal, key)` that asks, and moves the order to them, so a sandbox outlives the key that made it and nobody spends another member's limit. The order moves before the start is sent, because a report that arrives meanwhile would otherwise be answered with the old key's `stop`; it moves back when the provider refuses the start or it could not be sent. No other action moves an order.

What the broker knows about a payer, whether its key is usable and whether it may run, is read by the key's wallet and stored with the moment the question was asked. It is read at every signed request, create and start of that wallet, when an event of the feed names it, and every five minutes while it has an open order, at most eight payers at a time. The feed is followed all the time: a change at the account service reaches the broker within seconds, and a payer who could not be read then is asked again by the next pass, a minute later. When the service no longer has the place in the feed the broker had read up to, after a restore for example, every payer with an open order is read once. The service gives its answers the place in the feed they belong to: a stored answer is replaced by every later one, only not by one that is older by its place and by its moment, so an older "usable" that finishes late cannot undo a newer "unusable". A wallet the account service does not know counts as unusable; any other error changes nothing. While the newest answer says unusable, start answers 403 `key_unusable` and every report for that key's order answers `stop`/`key_unusable`; a restored key works again with the event that names it, or within five minutes when the feed says nothing.

## Creates: the request and where the size comes from

A provider creates sandboxes from snapshots only (`internal/proxy/createpolicy.go` on the provider), so a create (`POST /api/sandbox`) names a snapshot or the image it has to run, and the size comes from the provider's advertisement, not from the user:

```json
{
  "snapshot": "agentdna-base",
  "name": "agent-7",
  "env": {"KEY": "value"},
  "sealed": true
}
```

- `snapshot`: the snapshot to create from; required unless `image_hash` is given. Top-level `cpu`, `mem_gb`, `disk_gb`, `memory` and `disk` are refused with 400 and a message pointing at `snapshot` and `size`.
- Besides the broker's own fields (`size`, `provider_app_id`, `providers`, `max_rate`, `max_hourly_micros`, `image_hash`, `sealed_only`, `regions`), a create may carry exactly the fields a provider's create policy forwards: `snapshot`, `name`, `env`, `labels`, `sealed`, `seal_id`, `publicPorts`, `user`, `target`, `networkBlockAll`, `networkAllowList`. Any other field is refused with 400 naming it. The broker forwards those fields byte for byte. It sees a create's `env` in transit; it keeps the forwarded body only while the order is `placing` — at most 30 minutes (the reaper repeats the create for an uncertain one for up to 30 minutes, then gives up) — and the row is deleted in the same transaction that opens, abandons or closes the order, with `secure_delete` on and a WAL checkpoint after such deletes, so nothing of `env` survives the transition.
- `size` (optional) `{"cpu":N,"mem_gb":N,"disk_gb":N}`: when given, only providers advertising that snapshot at exactly this size are candidates; a different advertised size excludes the provider.
- `provider_app_id` (optional): use this provider only.
- `providers` (optional) `["app-id",…]`: choose among these providers. A `providers` that is not a list, or an empty one, is refused with 400 naming `providers` — an empty allow-list never admits every provider.
- `max_rate` (optional): a ceiling per rate field. A field absent from `max_rate` has no ceiling; a `max_rate` that names no field, an unknown field, a negative or non-numeric value is refused with 400 naming it.
- `image_hash`: create from a snapshot that runs this image, whatever the provider calls it — `sha256:` followed by 64 lowercase hex, else 400 naming `image_hash`. A create needs `snapshot` or `image_hash`; with both, a provider counts only when the snapshot it advertises under that name also carries that image. Of one provider's snapshots with the image and a fitting size the cheapest counts, then the first by name. The request sent to the provider carries that provider's own snapshot name, whatever the user wrote; `image_hash` itself never reaches a provider.
- `sealed_only` (optional): only providers that take nothing but sealed sandboxes, so no stranger sits on the same machine with a shell. It must be `true` or `false`, anything else is refused with 400 naming `sealed_only`; `false` is no wish.
- `regions` (optional) `["eu-west",…]`: one of these region names. The region is the provider's own claim; the broker filters by it and proves nothing. A list that is empty or names a place the broker does not know is refused with 400 naming `regions`, and a provider that names no region never fits a wish for one.
- `max_hourly_micros` (optional): excludes candidates whose cost per hour for the order's size is above it. A value of 0 or less — or one that is not a whole number — is refused with 400 naming `max_hourly_micros`; it is never treated as "no ceiling". The create answer carries the order's `size`, the locked `rate` and `hourly_micros`, and `GET /v1/listings` shows each provider's snapshots with their size and `hourly_micros` (only those within 1–64 cpu, 1–256 GB memory and 1–1000 GB disk, as routing accepts them), so the user sees what a sandbox costs before paying. Suspended providers appear too, with `state` `suspended`, their `refresh_note` reason and no snapshots. A limit that is present is applied or refused, never ignored, and nothing reaches a provider for a refused one.

At every listing refresh the broker reads each listed provider's public `GET /api/snapshots` (same pinned, guarded client as `/api/info`, bodies limited to 64 KiB for `/api/info` and 8 MiB for the snapshot list), keeps the `cpu`, `mem` and `disk` (GiB counted as GB) of at most 500 snapshots in state `active` per provider, and stores them per provider and snapshot name. A candidate is a listed provider that advertises the named snapshot within 1–64 cpu, 1–256 GB memory and 1–1000 GB disk. Candidates are ordered by the hourly cost of the snapshot's own advertised size, and the candidate's advertised size is the order's size: routing, the pre-check and every usage check use it. The create forwarded to the provider holds the provider fields above and none of the broker's.

A refresh that fails for a passing reason (lookup or scan unavailable, timeout, connection error, 5xx) leaves the listing as it is and counts in memory; the third failure in a row suspends it, and a failing or suspended listing is retried every minute and returns with the first success. A definite answer acts at once: the code is not approved, the app has another owner now (the admission goes back to `pending` and waits for the admin), another `broker_app_id`, a rate out of range, the app no longer verified. A check takes at most 30 s; providers that were never admitted are checked in a lane of their own, four at a time, so a hundred strangers that hang delay nobody else's check, and a check stores its outcome only while the row still holds the version it began with. The broker keeps at most 200 providers that were never admitted: the one silent for longest without open orders gives way, and one silent for seven days is dropped. A url other than the stored one is taken over only when `/api/info` answered there, so a wrong one cannot cut off running sandboxes.

A create and a start are allowed only while every scope of the verdict that names a remainder covers ten minutes of the new sandbox **and** of everything that scope already runs. The account scope counts every order of the account, a principal scope only the orders of that principal, a key scope only that key's orders, a sponsorship scope only the orders of the account the verdict belongs to, and a scope of any other kind counts every order of the account.

An account may be paid for by another one: a verdict names its payer, and a scope of kind `payer` is that payer's money. A `payer` scope counts an order when the order's own stored verdict names that payer — whatever account the order belongs to — and an order that belongs to the payer's own account when its stored verdict names nobody else. So all the sandboxes a company pays for, its own and its people's, draw on the same remainder: with money for one, of ten requests at once exactly one goes through. The check reads the payer's orders with one query and their newest minutes with one, however many accounts the payer pays for. The write that places the order, or moves it to the starter, keeps the account's lock first and then, when the verdict has a `payer` scope with a limit, the payer's own lock under a name no account id can have; the payer's lock is given back first, so two accounts of one sponsor never both pass on the same money. An order counts as running when it is still `placing` or when it is `open` and not at rest; at rest means its newest stored usage window reports `run_secs` 0 and began after the order's last start (its create is the first one), and that the sandbox has run since that start, or that the start is more than 30 minutes ago; and it is at rest from the moment a stop counts. A create or a restore can take minutes, and the provider reports those minutes with `run_secs` 0: without the second condition an account with money for one sandbox could start one more in each of them. An order without a window counts as running. Every start records its moment before the provider is asked. A start that the provider refused (any 4xx, or 503) or that never left the broker is taken back: the order gets its former payer and moment again, and the stop it had. After any other 5xx, and without an answer, the sandbox may be starting, so whoever sent the start stays the payer. The check and the write that makes the order count — the order a create places, the moment of the new start — happen under one lock per account, so a hundred creates at once with money for three place exactly three. When a candidate answered 503 and its order was abandoned, the next candidate is checked again under the same lock, and an abandoned or closed order no longer counts. A sum that does not fit is treated as not covered.

Answers to know about:

- `403 insufficient_balance`, with `needed_micros` and `left_micros`: a scope's remainder does not cover ten minutes of the new sandbox plus the ten-minute cost of everything that scope already runs (`needed_micros` names what it would take, `left_micros` what the scope has left); the numbers are left out when the sum does not fit. When the short scope is a `payer` scope the key may not see, `left_micros` is left out and `needed_micros` is what this sandbox needs by itself: nobody is told the balance of an account that pays for another one, nor what others run on it. Nothing is sent to the provider and the order is unchanged.

- `403 verdict`, with `reason` and, when the stop ends by itself, `resets_at`: the account service does not let the account run sandboxes at all — its money is out, a budget is used up or its sponsor has ended the sponsorship. Nothing is sent to the provider and the order is unchanged; a sandbox that already runs goes on until its provider's next report.

- `409 no_provider`: no candidate was left. The body carries how many providers each exclusion rule removed, each provider counted once under the first rule that leaves it out, in this order: `not_listed`, `sealed` (it takes only sealed ones and the create is not sealed), `sealed_only` (the create wishes sealed-only providers), `regions`, `providers`, `max_rate`, `snapshot` (no such snapshot or image, or another size), `max_hourly`.
- `409 image_mismatch`: a sealed create's certificate names another image than the one the provider advertised for the chosen snapshot. The broker queues that sandbox's delete, abandons the order in one write and answers with both hashes (`sandbox` is the certified one, `order` the advertised one). A create that named an `image_hash` is refused the same way when its sealed answer has no certificate that can be read, with `sandbox` empty. One alert an hour per provider, `sealed_image_mismatch`.
- `409 size_mismatch`: the provider's create response (Daytona's sandbox object; the broker reads `id`, `cpu`, `memory` in GB and `disk` in GB) differs from the order's size. The broker queues that sandbox's delete, abandons the order and answers with both sizes (`sandbox` and `order`).
- `502 create_failed`: a create answer that does not name a usable sandbox id — 1 to 128 characters out of `A-Z a-z 0-9 . _ -`, the first a letter or digit. The order stays `placing` for the reaper as for an answer without an id, one alert of the kind `invalid_sandbox_id` is raised and the id is never sent.
- `502 create_failed` also for a reused id: a create answer that names a sandbox id another order of this broker holds or held (`open`, `closed` or `abandoned`, at any provider). The order is abandoned and that provider's sandbox is deleted; when the id is held at the same provider nothing is deleted, since it is that order's sandbox. One alert of the kind `sandbox_id_reused` names both orders.
- `409 rate_mismatch`, `"tried":[…]`: a provider changed its price after the broker last read it, and no other provider took the create. The broker has stored the new price: read `GET /v1/listings` again and repeat the create.
- `503 create_failed`, `"tried":[…]`: when every candidate answered 503 or 401, or the create could not be sent to it, the answer names each provider tried with `"provider_app_id"`, `"status"` (0 when the provider could not be reached) and `"error"` — the provider's own `error` text, at most 200 characters, control characters removed. A create that was sent and not answered is not part of this list; it still ends `504 create_unanswered`.
- `504 create_unanswered`: the create was sent and not answered. The sandbox may exist, so the broker does not try another provider; it finds it and deletes it. For that it repeats the create, but only while the provider is `listed`, because the body holds the customer's `env`. For the next 10 minutes automatic routing tries this provider after all others, until it answers a create again. A create that names it still goes there. Reports of windows up to 6 h 10 min old are accepted — a provider keeps a window for six hours — while the queue to the account service keeps its own, shorter bound.
- A provider that refuses the broker's own signature (401) is passed over like one that answers 503. The user never sees a 401 for it: on the routes of one sandbox the answer is `502 provider_unreachable`, and the broker logs the provider's text.
- The sealed create answer carries one variable of the provider's `env` and only for a create with `"sealed": true`: `SANDBOX_SEAL_ATTESTATION`, the provider-signed certificate of the container key, passed when it is a string and dropped otherwise. The attestor reads it from this answer and refuses to provision a container without it. No other variable of `env` reaches the user, a log or the store, and the get and list answers carry no `env` at all. A sealed create whose provider answer has no string certificate is still a success for the user; the broker logs one warning naming the provider and the order.

## User route errors

Every error on a user route (`POST /api/sandbox`, `GET /api/sandbox`, `GET /api/sandbox/:id` and its start/stop/archive/delete actions) is JSON with an `error` text and `Content-Type: application/json`, never an empty body. The broker's own codes: `bad_request` (400, with the offending `field` for a refused create field or limit), `unauthorized` (401), `unknown_key` (403: the signature is good but the account service does not know the key), `key_not_usable` (403: it does not let the key use `sandbox` — suspended, expired or without the product), `verdict` (403, with its `reason`), `insufficient_balance` (403), `key_unusable` (403, the usability mark, when starting the order that carries it), `not_found` (404), `too_large` (413), `not_offered` (403: a route that the account route does not have), `provider_unreachable` (502), `internal_error` (500) and `account_unavailable` (503: the account service did not answer; only this is worth a retry).

An error a provider answered keeps its status: `error` is the text of its `message` when it has one, otherwise of its `error` (Daytona puts "Bad Request" in `error` and the cause in `message`), at most 300 characters with control characters removed; an error answer that carries neither text is answered with `provider_error`. A field of the provider's answer that is not a sandbox field — `message`, `statusCode`, an honourable `error` in a 2xx answer that is not null — never reaches the user.

## Storage

One SQLite database (`modernc.org/sqlite`, pure Go) behind a single `Store` interface, with tables for listings, orders, usage windows keyed `(provider app id, sandbox id, window_start)`, the account outbox and account states. Every write that carries money or an order runs in a transaction.

Each running sandbox adds about 4.3 kB a minute to `usage_windows` and `account_outbox`, 186 MB a month. A pass each minute deletes what is old:

- usage windows whose minute began more than `USAGE_KEEP_DAYS` days ago (a report of a minute older than 6 h 10 min is refused, so a deleted minute cannot be charged again), and never one whose minute began within `ACCOUNT_MAX_ITEM_AGE_SECS` (by default seven days) and one day more, so a minute can always be sent again while the account service still takes it;
- the times of stops that ended more than seven hours ago;
- outbox rows sent more than three days ago, and refused ones as old as the windows.

It keeps, whatever its age, a window that is still to be charged, the closing window of an order (`item_closed`) and the newest window of an order that is `open` or `placing`. Before a charged window goes, its amounts are added to `usage_days`: one row per provider, account and UTC day with the number of minutes, what the account was charged and what the provider is owed. An item the account service refused is not part of them (`usage_windows.refused_items`). Both happen in one transaction, so `usage_days` plus the windows left is the exact sum of everything ever charged. The file does not shrink; its free pages are used again.

What an account was spent is kept in `account_spend`, one row per account and UTC day, written inside the same transaction that stores a report's windows (one statement per report) and reduced again when the account service refuses an item. A day is dropped 62 days later. Nothing decides by these numbers; they are there to look at.

What a report, a pass or a create reads does not grow with the history (`TestAMinuteCostsTheSameHoweverLongTheHistory`).

The outbox goes to the account service once a minute, in a pass of at most 50 s. A call carries many minutes of one account (at most 200 items) and has 15 s. Four accounts are reported at the same time, never one account twice, and the account with the oldest charge goes first. One of the four calls is kept for accounts whose last call failed, got no answer or left an item without an outcome; among these the one whose last call is the longest ago goes first. So accounts that do not answer take at most one of the four calls away from the others, and an account that answers again is found even when the others fill the pass.

A call that failed is tried again with half its items: at once when an error came back (after a second error in a row the other accounts go first), in the next pass when no answer came in time. The calls grow again with the answers, by a single minute at a time once they take more than three quarters of their time limit. An item without an answer keeps only its own minute waiting. Minutes older than `ACCOUNT_MAX_ITEM_AGE_SECS` (seven days by default) go when nothing else waits, because the account service may refuse what is too old: its limit has to be at least seven hours, or a minute that a provider kept through an outage is lost. When charges wait for more than half of that time one alert an hour, `account_charges_waiting`, says how many minutes of how many accounts. A minute that waits because it was asked for again does not count for that alert.

The three charges have the names the account service takes, and they never change: `cpu` (1000 cpu-seconds), `mem` (1000 GB-seconds) and `disk` (1000 GB-minutes), of the product `sandbox`. The event id of a minute's charge is made of its name, so a rename would change whose charge it is.

Some days the account service cannot take a charge today, for a reason that says nothing about the item: `unknown_sku` or `over_item_max` (a setting over there) or `in_future` (a clock behind). Such a minute is not written off. It waits and goes out again in the next pass, whole: what was applied the first time comes back as `duplicate`, and once the setting is right the minute is charged once, with its items in the day's total once. Every pass in which that happens raises at most one alert an hour per reason, `account_items_waiting`, naming the reason, an account and an event id. What to do: read the reason in the alert, fix the setting or the clock it names on the account service; the broker sends the minute again by itself. Every other reason, `too_old` among them, is the last word: the item is kept and never sent again.

When the account service was restored from a backup, its operator asks for what was reported since the backup: sign `POST /v1/admin/usage/resend` with `{"since":<unix seconds>,"reason":"…"}` as an admin wallet. Every charged minute that began at or after `since` is made to wait again — without the items the service refused the first time — under its own event ids, oldest first. The answer says how many minutes were made to wait again. `since` is at most `ACCOUNT_MAX_ITEM_AGE_SECS` ago (seven days by default) and not in the future, else 400 `bad_request` naming `since`; a `reason` is required. Asking again is harmless. One that the broker's database ended early answers 500 `internal_error` with the `minutes` done so far: whatever was made to wait before that goes out, ask again for the rest. No total of the broker changes by a resend, whatever the service answers: `account_spend`, `usage_days` and the `charged` mark of a window say what was charged the first time, and a service that lost nothing answers `duplicate` and changes nothing either. Do it when the service comes back from a backup, and only then: a live service holds every charge already, so a resend only makes it answer `duplicate`. Because the minutes to send again are read from `usage_windows`, the pass that deletes old minutes keeps a minute for `ACCOUNT_MAX_ITEM_AGE_SECS` and one day more, whatever the smaller `USAGE_KEEP_DAYS` says, so every minute that can still be sent again is there to be asked for.

A provider that has checked in may always send an empty report. One with usage is taken from every provider that an admin has let in once, whatever its state is now, so the last minutes of a closed sandbox still arrive; each item is held against its order. A refused report is logged at most once a minute per provider. In the third minute in a row without an accepted report one alert `provider_reports_refused` names the app id and the error. A listing that is suspended raises one alert `listing_suspended` with the reason.

A provider's answer for a sandbox is passed on field by field: `id`, `name`, `state`, `snapshot`, `cpu`, `memory`, `disk`, `labels`, `preview_urls`, `createdAt`, `updatedAt`, each only when it has the type Daytona gives it, plus — on the create answer of a sealed create only — the `env` variable `SANDBOX_SEAL_ATTESTATION` above. Once a provider has answered a create with an id and the order's size, the user's answer is 200.

## Deploy as a tapp app

### Compose service

```yaml
services:
  broker:
    image: <the image of the Dockerfile target acctbroker, by digest>
    restart: unless-stopped
    group_add: ["0"]
    ports:
      - "<public port>:8443"
    environment:
      BROKER_APP_ID: <this broker's app id>
      BACKEND_APP_NAME: <the same app id>
      BACKEND_TAPP_SOCKET: /run/tapp/tapp.sock
      CHAIN_ID: "16602"
      RPC_URL: <chain RPC>
      TAPP_REGISTRY: <TappRegistry address>
      ACCOUNT_FAKE_FILE: /etc/account/fake.json
      APPROVED_CODE_FILE: /etc/broker/approved-code.json
      ADMIN_ADDRESSES: <wallets beside the app's owner, or empty>
      ALERT_WEBHOOK_URL: <webhook, or empty>
      PORT: "8443"
    volumes:
      - /run/tapp/tapp.sock:/run/tapp/tapp.sock
      - ./account:/etc/account:ro
      - ./approved-code.json:/etc/broker/approved-code.json:ro
      - broker_data:/data

volumes:
  broker_data:
```

- **Group 0.** The tapp socket is `root:root 0660` and the image runs as `nobody`, which owns `/data`. Set no other `user`.
- **The port serves the app's attested TLS certificate itself.** Callers pin the key that scan reports for the app, so no proxy that ends TLS may sit in front of it. A browser shows a warning, because no public authority signed the certificate; `TLS_CERT_FILE` gives it one that a browser knows, issued for the same key.
- **`/data` is the only record** of open orders, locked prices and usage that is not charged yet. Put it on a disk with scheduled snapshots. After a restore everything since the snapshot is gone: usage that was confirmed in that time is not reported again, and the providers are told to stop the sandboxes created in that time, because the broker does not know their orders.
- **One instance.** Two brokers under one app id place and charge from two databases that know nothing of each other. Replace a machine, never add one.

### First deployment, in order

1. Start it with `tapp-cli start-app --register-onchain`. That measures the files, registers the app in TappRegistry and then starts it. Registration comes first: the key and the certificate are handed out only to a registered app, and without them the program does not start.
2. Wait until scan shows the app as verified. `GET /api/info` answers with the app id and the signer, which must be the app signer that scan shows.
3. Each provider's operator points the provider at it (`docs/ACCOUNT_ROUTE.md`): `BROKER_APP_ID` = this broker's app id, `ACCOUNT_BROKER_URL` = `https://<host>:<public port>`, `ACCOUNT_PUBLIC_URL` = the provider's own address, the three prices `PRICE_USD_*` and `PROVIDER_KEY_SOURCE=kms`. The provider's release has to be in `approved-code.json` before it starts.
4. The provider checks in by itself, the broker checks its code and its owner, and it waits in `pending` until an admin admits it: `POST /v1/admin/providers/<app id>/admit`, body `{"owner":"0x…"}` with the owner the admin saw. That needs approved code and the same owner. `POST /v1/admin/providers/<app id>/stop` with `{"reason":"…"}` ends its new orders at once; a stopped provider is admitted again the same way.

To bring out a new version of the provider, put its release into `approved-code.json`, restart the broker, and only then deploy the provider; the version before it stays in the list as `retired`. The other way round the provider is suspended until the broker knows the release.

### The states and the alerts

A listed provider whose snapshot's `hourly_micros` rises by half or more from one stored price to the next, or goes from free, raises one `provider_price_raised` alert naming the provider, every such snapshot and both prices. Every provider sets its own prices whenever it likes; the broker does not cap them — what a customer pays at most is what the customer's create says.

The first row that applies is the state: `stopped` (an admin stopped it; no new orders, its reason is the note), `suspended` (the last check failed for good, or three times for a passing reason), `pending` (not admitted yet), `listed` (admitted, last check good; the only state that gets new orders). Stop, delete and the usage of open orders go on whatever the state is. No sandbox starts on a provider whose code was read and is not approved, 403 `provider_code_not_approved`, whatever the state is.

A check runs at every check-in (not when the same address was checked less than 20 seconds ago), 10 minutes after the last one, every minute while failing, and once for every provider at the broker's start, before the port opens: identity, code, owner, `/api/info`, `/api/snapshots`, in this order. The approved releases stand in `APPROVED_CODE_FILE`; what the list does not approve is suspended at once. That includes an app whose measured starts take more than 256 KiB together: a restart of the same code adds nothing, and a start of the sandbox provider takes about 4 KB. Alerts: `listing_suspended` when a provider is suspended, `provider_waits` when a provider begins to wait for the admin (it says whether that is because the app has another owner now), `provider_other_app` when a machine of a provider started another app that was not there at the last reading, `provider_reports_refused` in the third minute of refused usage reports.
