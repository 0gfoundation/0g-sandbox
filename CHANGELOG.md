# Changelog

One section per version, newest first. A change is written here in the pull
request that brings it, and the heading loses `(unreleased)` when the version is
tagged. For 0.3.0 and earlier, see the tags.

## 0.4.1 (unreleased)

- **A create and a start wait less for the chain** (provider, deposit way). The
  acknowledgement, the balance, the certificate's issuer and the snapshot's images
  are asked for at the same time instead of one after the other. What is refused,
  and which reason is named first, is as before. An issuer read that fails is
  tried again up to three times within five seconds.
- **A create or a start takes the place of a sandbox that is stopping** (provider,
  both payment ways). On a full machine it was refused while the same owner's other
  sandbox was still stopping, as in a reset of an AgentDNA agent. The provider now
  waits for that place, 12 seconds at the most.
- **A start is carried through to its end** (provider). Once it is with the runtime,
  the provider waits for the result and keeps the books, for two minutes at the most.

## 0.4.0 (unreleased)

Private sandboxes can be paid from a 0G account, by the minute and without a deposit at a provider.

Released together with AgentDNA 0.7.0, which needs it:

| Repository | Pull request | What |
|---|---|---|
| 0g-sandbox | [#190](https://github.com/0gfoundation/0g-sandbox/pull/190) | broker, provider, command line |
| 0g-daytona | [#27](https://github.com/0gfoundation/0g-daytona/pull/27) | the runtime, `v1.0.0` |
| 0g-agentic-id | [#323](https://github.com/0gfoundation/0g-agentic-id/pull/323) | AgentDNA 0.7.0 |

### Paying from a 0G account (#190)

- **The account broker** (`cmd/acctbroker`, new): a wallet orders its sandboxes
  there, and the 0G account that its user signs in to with it pays; nothing has to
  be registered. A key registered for an account works too. A wallet without a 0G
  account goes on paying from its deposit. The broker takes the cheapest provider
  within the user's limits (price, region, sealed only, image, named providers),
  checks what the provider reports and charges the account in USD every minute.
  Nothing goes on chain per sandbox. Its page shows the balance, the offers, my
  sandboxes and, for its admin, the providers. See `docs/ACCOUNT_BROKER.md`.
- **Permissions for apps**: a user lets an app, AgentDNA for example, order,
  start, stop and delete sandboxes for the account until a date, and takes that
  back at any time. It counts for the account that paid when it was given: when
  another account pays for the wallet, the user is asked again.
- **Providers**: with `BROKER_APP_ID` a provider checks in at the broker by itself,
  with USD prices of its own. It is offered once its release is on the broker's
  list (`docs/APPROVED_CODE.md`) and the broker's admin has let it in. Without
  `BROKER_APP_ID` this route is off. See `docs/ACCOUNT_ROUTE.md`.
- **What is charged**: CPU, memory and disk while a sandbox runs, the disk alone
  while it is stopped or archived. The price is fixed when the sandbox is made.
- **Outages**: while the account service or the scan does not answer, running
  sandboxes go on for up to a day, and what they use is charged afterwards. A
  provider that cannot reach the broker stops its account sandboxes after ten
  minutes.
- **`cmd/user`** works at a broker too: `--api <broker>` with `listings`, `account`,
  `create`, `list`, `start`, `stop`, `delete`, `ssh-access`, `exec`, `toolbox` and the
  grants. See `docs/CLI.md`.

### Paying from a deposit, as before

- A sandbox that does not run owes nothing: not the time its machine was down, and
  not the time it stood in `error`. Its next start is one like any other (#178).
- The output of a command and a file read from a sandbox arrive as they come,
  no longer all at once at the end (#177).
- A sandbox is addressed by its id only (#179).
- Owner grants: let another wallet start and stop your sandboxes, with
  `POST /api/grants` or `cmd/user grant`, `grants`, `revoke-grant` (#159).
- A signed request is bound to its method, path and body. Older messages are
  still taken until a provider sets `AUTH_REQUIRE_REQUEST_BINDING=true` (#140).
- A signed message made for another purpose (it has a `type`) is not taken as a
  request, `on_behalf_of` is refused by a provider, and the labels that say how a
  sandbox is billed and whether it is sealed cannot be set by the caller (#190).
- A request is at most 1 MiB. A command or a file sent to a sandbox through the
  toolbox may have 32 MiB and take ten minutes; larger files go in over SSH
  (#190).
- `cmd/user deposit --amount` is exact to the last neuron (#41).

### Command line tools, pages and documents (#190)

- `0g-user` finds the chain id and the registry by itself; `--chain-id` and `--tapp`
  are only for saying otherwise.
- `0g-user providers` works on the public RPC endpoints, which answer for 100,000
  blocks at a time. It lists a provider once and leaves out those that cannot
  settle. The settlement history (`GET /api/events`, the dashboard) goes back a
  month instead of about half a day, with at most 500 entries a page, and is read
  for one caller at a time.
- The dashboard and the user's page name the network they are on and link to its
  explorer.
- `version` tells the version of `0g-user` and `0g-provider`, and `make
  release-tools VERSION=…` builds the files of a release. The skills replace a tool
  that is older than this.
- The skills, the command line's document and the API's were gone through against
  the programs; a test holds them to the commands and flags that exist.

### For operators

- The internal registry is cleaned once a day. Of every sandbox's backups the
  newest two stay: `REGISTRY_KEEP_BACKUPS`, `REGISTRY_CLEANUP_HOURS`, 0 = never
  (#170).
- `docker/sandbox` runs the runtime `v1.0.0`, whose runner keeps every
  sandbox from private networks and from the runner's own ports. The networks
  stand in the compose file: `docs/sandbox-egress-isolation.md`. Sandboxes and
  images lie on a volume with a name, `runner_docker` (#190).
- `docker/sandbox` passes on `ALERT_WEBHOOK_URL`, where the provider posts its
  alerts, `SETTLE_INTERVAL_SEC`, `AUTH_STRICT` and `AUTH_REQUIRE_REQUEST_BINDING`.
  In its `.env.example` a remark stands above its setting: behind an empty one
  Docker Compose took it for the value. Look for that in an `.env` made from the
  example before.
- `SCAN_PUBLIC_KEY` names the scan that may say who the attestor and the broker
  are, by the sha256 of its TLS key. It is required with `BROKER_APP_ID`; without
  it a provider believes the scan its node's tapp names, as before (#190).
- A connection to the chain that died without a word is noticed after about 30
  seconds instead of about 15 minutes.
- `GET /api/snapshots` names the hash of each image, and `GET /api/info` has an
  `account` part while the account route is on.
- `GET /api/monitor` of `cmd/broker` needs an admin's signature, and is not there
  without `ADMIN_ADDRESSES` (#140).
- **The machine-wide limit works from `.env`** (#190): `DEFAULT_REGION_ENFORCE_QUOTAS`
  and `DEFAULT_ORG_QUOTA_*` are written into the runtime's database on every
  deployment. Before, they did not reach the account that all sandboxes run under,
  and there was no limit unless it had been set in the database. Not set in `.env`:
  the database keeps what it has.
- **A full machine answers 503** (#190) to a create and a start, on both payment
  ways, and says that there is no room, instead of a 400 in the runtime's own
  words. The account broker asks the next provider.

### What to do

**Users**: nothing to set. A provider that runs this version is a new version to the
registry, so whoever pays from a deposit acknowledges it once more
(`0g-user acknowledge`, or AgentDNA asks). Download `0g-user` anew: `providers` of
the older one fails on the public networks.

**Providers**, in this order:

1. Stop and archive every running sandbox, and wait until each one says
   `archived`. A complete backup alone is not enough: it can be older than the
   last minutes before the stop.
2. Update the provider, together with or before the runtime: API and runner of
   0g-daytona `v1.0.0`.
3. The attestor of AgentDNA 0.7.0 comes after the provider.

Whoever has the limit in `.env` already: it holds from this version on, also for a
start. Choose it so that the sandboxes hosted now still find room.

The account route stays off until `BROKER_APP_ID` is set.
