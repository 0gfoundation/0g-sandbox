# Sandbox Egress Isolation

## Summary

User sandboxes run untrusted, tenant-supplied code. By default a container's
**outbound network** is unrestricted — Docker isolates filesystem, process, and
cgroup resources, but not egress. In the 0G single-host deployment the runner
and every control-plane service share one Docker network (`app-net`,
`172.25.0.0/24` on our nodes), so a sandbox could reach far beyond the public
internet.

This document records the exposure, why it exists, and the mitigation: the
runner keeps every sandbox to the internet, with a denylist of private networks
(`BLOCKED_EGRESS_CIDRS`).

## What a sandbox could reach without it (confirmed on dev)

Probed from inside a running sandbox (`172.20.0.x`, the runner's inner bridge):

| Target | Result | Impact |
|---|---|---|
| GCP metadata `169.254.169.254` | reachable; **live service-account token pulled** (`ya29.…`, default compute SA) | Potential full GCP project takeover |
| Host VM tapp-daemon `:50051` | reachable | TEE key service — the root of the confidentiality model |
| Host VM SSH `:22` | reachable | Host access surface |
| Other project VMs (`:22`) | reachable over `10.128.0.0/9` | Lateral movement |
| Control plane `172.25.0.0/24` | minio `:9000`, redis `:6379` (no password), api `:3000` reachable | Cross-tenant data / billing-state tampering |
| Public internet | reachable | Expected — must stay reachable |

The realistic attacker is the **sandbox** — the only tenant-controlled,
untrusted component. Everything else on `app-net` (api, runner, minio, …) is
operator-owned.

## Root cause

1. **Egress is open by default.** Container network isolation is opt-in; nothing
   restricted sandbox outbound traffic.
2. **Collapsed topology.** Upstream Daytona expects the runner on a separate
   network tier from the control plane, so sandboxes physically cannot reach it.
   The 0G single-host compose co-locates everything on `app-net`, turning the
   whole internal network into reachable surface.
3. **No usable native knob.** Daytona's per-sandbox egress control
   (`networkAllowList`) is a positive allow-list capped at 10 CIDRs — it cannot
   express "allow all public, block the internal ranges" (that needs ~26 CIDRs
   as an allow-list). The block has to be an explicit firewall rule.

## Mitigation: the runner's own rules

With `BLOCKED_EGRESS_CIDRS` set, the 0g-daytona runner (`v0.189.0-0g.4` and
later) puts two chains into its network namespace before it takes its first job.
It does not start when it cannot set them. Every ten seconds it looks whether they
are still whole and still asked first, and puts back in one step what others
changed; its log then says so. The runner needs no container beside it for this,
and the rules are there again after every restart of the runner.

`SANDBOX-EGRESS`, asked first in `DOCKER-USER` — the chain every sandbox FORWARD
packet transits. Only the runner's own lists for single sandboxes (`DAYTONA-SB-…`)
may stand before it; they let nothing pass by themselves:

```
-A SANDBOX-EGRESS -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A SANDBOX-EGRESS -d 169.254.0.0/16 -j DROP
-A SANDBOX-EGRESS -d 100.64.0.0/10 -j DROP
-A SANDBOX-EGRESS -d 10.0.0.0/8 -j DROP
-A SANDBOX-EGRESS -d 172.16.0.0/12 -j DROP
-A SANDBOX-EGRESS -d 192.168.0.0/16 -j DROP
```

`SANDBOX-TO-RUNNER`, asked first in `INPUT` — for what a sandbox sends to an
address of the runner itself, which never passes FORWARD. `eth0` is the interface
of the runner's default route, the control plane's side:

```
-A SANDBOX-TO-RUNNER -i lo -j RETURN
-A SANDBOX-TO-RUNNER -i eth0 -j RETURN
-A SANDBOX-TO-RUNNER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A SANDBOX-TO-RUNNER -p udp -m udp --dport 53 -j RETURN
-A SANDBOX-TO-RUNNER -p tcp -m tcp --dport 53 -j RETURN
-A SANDBOX-TO-RUNNER -j DROP
```

The blocked set is a **denylist** — five entries, versus the ~26 an allow-list
would need. It covers the clouds' metadata services (`169.254/16`, `100.64/10`),
host + lateral (`10/8`), control plane + inner sandbox bridge (`172.16/12`), and
the remaining private range (`192.168/16`). Sandboxes that are linked with each
other are inside it too: they do not reach each other while the rules are on.

### Why answers have to pass

Without the first rule, the denylist also breaks **all** sandbox egress,
including public. A sandbox (`172.20.0.x`) opening a connection to a public host
receives the reply addressed back to its own private client address
(`172.20.0.x`, inside `172.16/12`). On the FORWARD path that reply matches
`-d 172.16.0.0/12 -j DROP`, so the SYN-ACK is dropped and the handshake never
completes — the sandbox appears to have no internet at all. NEW connections the
sandbox opens *to* a private destination are still dropped, so the block holds.

### What stays reachable

- **Public internet** — sandbox-initiated flows and their replies.
- **Preview / exposed ports** — external → daytona-proxy → runner → sandbox. The
  final hop is runner-originated (or established return traffic), not a NEW
  forwarded packet to `172.20.0.x`, so the DROP never matches it.
- **Runner's own control-plane connections** (registry/minio/api) — these leave
  via the runner's OUTPUT chain, not FORWARD, so the DROP does not apply.

### What the list does not cover

- **The machine's own address when it is a public one** on its own network card:
  a sandbox then reaches the machine's services (SSH, tapp on 50051) from inside,
  past a firewall that stands in front of the machine. Add the address to the list.
  Where the card has a private address and the provider of the machine translates
  it, as on GCP, the list covers it.
- **A cloud's service address outside the private ranges**, Azure's
  `168.63.129.16` for example. Add it.
- **Neighbours on one bridge**: they are kept apart by
  `INTER_SANDBOX_NETWORK_ENABLED=false`, which has to stand beside the list.
- **IPv6**, when an operator turns it on in a `daemon.json` of their own.

## Deployment

`docker/sandbox/docker-compose.yml` sets `BLOCKED_EGRESS_CIDRS` for the runner to
the five networks above. They cover any private assignment of `app-net`, so the
mitigation does not depend on its subnet. The list stands in the compose file
and not in `.env`, because the app's registration on chain covers the first and
not the second.

**IPv6**: the rules are IPv4-only by design, and the runner refuses an IPv6
network in the list. Docker gives a container on a bridge without IPv6 no IPv6
address, not even a link-local one, and the runner makes no bridge with IPv6.

## Verification

1. From a sandbox, the metadata service, the control plane (`minio:9000`,
   `redis:6379`, `api:3000`, by address), the runner's own ports at the bridge
   (`3003`, `2220`, `2376`), the host and another sandbox: nothing answers.
2. Public egress (`1.1.1.1:443`, DNS, github/npm by name) stays reachable.
3. Sandbox preview URL (`http://<port>-<id>.<PROXY_DOMAIN>/…`), commands and SSH
   work.
4. The same after `docker compose restart runner`.

## Residual hardening (defense-in-depth, optional)

The rules close the sandbox-reachable path. The following weak configs are
**unreachable from a sandbox** but remain as belt-and-suspenders items,
valuable only if the rules are bypassed (e.g. a sandbox escape to the runner
host, where FORWARD rules do not apply):

- **Passwordless redis** — `sandbox-redis` runs `--requirepass "${REDIS_PASSWORD}"`
  with an empty value; setting `REDIS_PASSWORD` is a one-variable change (server
  and the billing client read the same var).
- **Unauthenticated internal registry** — `registry` has no `REGISTRY_AUTH`.
  Enabling it requires an htpasswd file **and** giving the runner's inner dockerd
  credentials to pull, or sandbox creation breaks; do it carefully or defer.
