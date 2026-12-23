# Approved provider code

The account broker places sandboxes only at providers that run a version of this
repository's provider that 0G has released. It reads what a provider's machines
have really started from the scan, which verifies the TEE's measured log. The
hashes in TappRegistry are not used: the application's owner writes those.

## The list

`APPROVED_CODE_FILE` is part of the broker's deployment, so its hash is measured
like every other mounted file, and anybody can see which list a broker uses.

```json
{"releases":[
  {"name":"provider 0.6.0",
   "compose_hash":"<96 hex>",
   "images":{"sandbox":"sha256:<64 hex>","runner":"sha256:<64 hex>"},
   "files":{"config.yaml":"<96 hex>"},
   "free_files":[".env","fullchain.pem","wildcard.pem"]}
]}
```

- `compose_hash`, `images` and `files` have to be equal to what was measured,
  with no service and no file more or less.
- `free_files` are files of which each operator has its own. Nothing in them may
  weaken the isolation of a sandbox, or decide whose requests the provider takes:
  such settings (`BROKER_APP_ID` and `SCAN_PUBLIC_KEY` among them) belong into the
  compose file or into a file that is listed under `files`.
- `retired: true` keeps an old release as history. A machine may have started it
  before; it may not run it now.

A machine is approved when everything it has started of the provider since it
booted is on the list, and the newest start succeeded and is not retired. After
unknown code has run, only a reboot of the machine helps.

## A new release

1. Get its entry before it is deployed anywhere: start it on a test machine and run
   `go run ./cmd/appcode --scan https://<scan> --app <app id of the test machine>`.
   It prints an entry for every version that machine has started since it booted.
2. Compare the image digests with your build, give the entry a name, and add it to
   the list. Set `retired` on the releases that nobody should run any more.
3. Deploy the broker with the new list. Only then deploy the providers.
