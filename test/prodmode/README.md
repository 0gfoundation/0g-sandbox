# The account route with the real images

`go test ./internal/acctbroker/e2e` runs broker and provider in one process, in mock mode, in about a minute. This directory runs the two *images* in production mode instead (no `MOCK_TEE`), around stand-ins for what is not ours to start here: the tapp socket, the chain, the scan, Daytona and the image registry (`fakes/`).

```bash
go run ./test/prodmode/drive -build                      # every suite, each in its own Docker network, side by side
go run ./test/prodmode/drive -suites billing,grants      # some of them, with the images as they are
```

| Suite | What has to hold |
|---|---|
| `billing` | full minutes are billed to the micro-USD; a stopped sandbox pays its disk only; a delete closes the bill |
| `restarts` | broker and provider restart while a sandbox runs: no charge is lost and the bill goes on |
| `outages` | the identity lookup is down for `-outage` and the sandbox runs on. **Red with the default of 5 minutes**: a provider that has not heard from the broker for `ACCOUNT_MAX_STALE_SECS` (3 minutes here, 10 by default) stops what accounts pay for. `-outage 2m` passes |
| `creates` | one create gives one sandbox; one whose container dies at its start is an error and leaves nothing behind |
| `entry` | other code on a provider's machine pauses it, an approved release brings it back, another owner waits again, an admin stops it and lets it in |
| `wishes` | an order by image finds the snapshot whatever it is called; a wish nobody fits says what was in the way |
| `grants` | a wallet lets an app order for it, the app does, the wallet takes it back; then the app creates and starts nothing and still stops and deletes |
| `record` | not in the default list: writes what both programs answer to `recorded.json`, for tests of the programs that call them |

Before its own steps every suite lets the provider check in and an admin let it in, checks both attested certificates, and at the end looks for secrets in the logs.

Flags: `-minutes` (how long to bill, 3), `-outage` (5m), `-keep` (leave everything running), `-at` (first network index, to run beside another drive). `PRODMODE_OVERRIDE` names one more compose file. The last line says how many steps held; every step that did not is printed with its reason.

The networks use a public-looking range (45.90.x.0/24) on the Docker host, because the broker refuses a provider at a private address. All keys are derived from fixed words and are worth nothing.
