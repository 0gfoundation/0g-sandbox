# 0G Sandbox — Client SDKs

Client libraries for [0G Private Sandbox](../README.md). They wrap the two things every client
must otherwise do by hand:

1. **EIP-191 request signing** — each request carries a signed
   `{action, body_sha256, expires_at, nonce, payload, provider, resource_id}` message in the
   `X-Wallet-Address` / `X-Signed-Message` / `X-Wallet-Signature` headers.
2. **On-chain billing** — deposit / acknowledge / balance / refund against SandboxServing +
   TappRegistry.

## Languages

| Dir | Package | Status |
|-----|---------|--------|
| [`ts/`](ts/) | `@0gfoundation/sandbox-sdk` | TypeScript (Node ≥ 18 + browser). See [ts/README.md](ts/README.md). |

Go and Python may follow as sibling directories; the signing protocol is pinned by shared
golden vectors (see below) so every language stays byte-compatible.

## Interact with the provider

The provider does the actual work. Connect directly with `createSandboxSDK({ providerUrl })`.

- `sandbox.*` — create / list / get / exec / toolbox / start / stop / delete / archive / sshAccess
- `chain.*` — deposit / acknowledge / balance / requestRefund / withdrawRefund (on-chain, straight to RPC and the `(you, provider)` bucket)
- `provider.info()` / `provider.snapshots()`

## Interact with the broker

The broker fronts many providers through one endpoint. Connect with `new Broker({ brokerUrl })`.

- `broker.info()` — chain config the broker indexes
- `broker.providers()` — provider list
- `broker.sandbox.*` / `broker.chain.*` — the same provider operations, each taking an optional
  `target` (`{ provider?, strategy? }`); the broker selects a provider (explicit address today;
  snapshot-aware default; strategy reserved) and reverse-proxies to it (browsers avoid CORS).
  A created sandbox is pinned to its origin provider.

## Signing protocol contract

The signed message is compact JSON with alphabetical keys; the server verifies the signature
over the exact bytes sent in `X-Signed-Message`, so key order is not load-bearing (the SDK
still emits alphabetical order to match `cmd/user`). This is pinned by golden vectors in
`ts/test/vectors.json`, which the Go test `internal/auth/sdk_vectors_test.go` re-verifies with
the server's actual `auth.Recover` — if either side drifts, a test fails.

## What a signature covers

A signed message carries the request it stands for: `action` (`METHOD:/path`), `body_sha256`, the
`provider` it is meant for and the `resource_id`. The server refuses it for any other request, and a
second time. Messages without `body_sha256` or `provider`, from older clients, are taken until a
provider sets `AUTH_REQUIRE_REQUEST_BINDING=true` and `AUTH_STRICT=true`; the SDK always sends both.
See [API_REFERENCE.md](../docs/API_REFERENCE.md).
