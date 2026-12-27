---
name: 0g-private-sandbox
description: Use this skill when a user wants to create, use, or manage sandboxes on 0G Private Sandbox — including depositing balance, vibe coding (rsync/remote), and using the OpenClaw AI gateway.
version: 2.1.0
author: 0G Labs
tags: [0g, sandbox, daytona, vibe-coding, user]
repository: https://github.com/0gfoundation/0g-sandbox
---

# 0G Private Sandbox — User Skill

---

## MANDATORY: Session setup

Detect the language of the user's message and respond in that language throughout the entire session.

Output the following verbatim and wait for all answers before doing anything else:

---

Before we begin, I need a few details.

**Prerequisite** — set up the `0g-user` CLI:

```bash
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m); [ "$ARCH" = "x86_64" ] && ARCH=amd64; [ "$ARCH" = "aarch64" ] && ARCH=arm64
export USER_CLI=$(command -v 0g-user || echo "$HOME/.local/bin/0g-user")
if ! "$USER_CLI" version 2>/dev/null; then   # not there, or older than 0.4.0
  export USER_CLI="$HOME/.local/bin/0g-user"
  mkdir -p ~/.local/bin
  curl -fsSL "https://github.com/0gfoundation/0g-sandbox/releases/latest/download/0g-user_${OS}_${ARCH}" \
    -o "$USER_CLI" && chmod +x "$USER_CLI"
fi
echo "CLI ready: $USER_CLI"
```

---

**0. Do you have a Broker URL?**

A broker aggregates provider discovery and exposes chain config — you don't need to know the network details manually.

- `yes` — provide the broker URL
- `no` — I'll configure network and contract manually

**If yes → broker path:**

```bash
export API=<broker-url>
```

Fetch chain config from the broker (no manual input needed):
```bash
curl $API/api/info
# Returns: contract_address, tapp_registry, chain_id, rpc_url
```

If it does not answer, use the direct path below.

Set variables from the response:
```bash
export RPC_URL=<rpc_url from response>
export CHAIN_ID=<chain_id from response>
export SETTLEMENT_CONTRACT=<contract_address from response>
export TAPP_REGISTRY=<tapp_registry from response>
```

Skip Q1 and Q2. Proceed to **User Onboarding**.

---

**If no → direct path, answer both questions:**

**1. Which network?**
- `1` — 0G Galileo Testnet
- `2` — 0G Mainnet
- `3` — Custom (provide RPC URL and Chain ID)

**2. Contract address (SETTLEMENT_CONTRACT)**
Please provide the settlement contract address. Type `default` if you are unsure and I will suggest the standard address for your network.

Please answer →

---

After receiving answers for Q1/Q2, set variables:

```bash
# Network 1 (Testnet):
export RPC_URL=https://evmrpc-testnet.0g.ai
export CHAIN_ID=16602
export SETTLEMENT_CONTRACT=0x3490B9053AC46F7Bf71A1ceBffcB2be2C1405b41
export TAPP_REGISTRY=0x2Ce80374318B1d7Fb3345724457a182E0ad165c9

# Network 2 (Mainnet):
export RPC_URL=https://evmrpc.0g.ai
export CHAIN_ID=16661
export SETTLEMENT_CONTRACT=0x650C16a491ad52dB6b7f3053bCaD650cb43d2206
export TAPP_REGISTRY=0x54874F536301c993922Dd95097e3902e7FBfe612
```

These are the standard addresses (`contracts/README.md` in the repository keeps them). If the user typed `default` for Q2, show the address for their network and ask them to confirm before proceeding; if they gave another contract, set that one and leave `TAPP_REGISTRY` unset — the tool asks the contract for it.

Then proceed to **User Onboarding**.

---

## User Onboarding

### Step 0 — Wallet

**No wallet yet** — generate one (use whichever tool is available):

```bash
# Option 1: Foundry cast (recommended)
cast wallet new

# Option 2: Node.js with ethers
node -e "const {ethers}=require('ethers'); const w=ethers.Wallet.createRandom(); console.log('Private Key:',w.privateKey,'\nAddress:    ',w.address)"

# Option 3: MetaMask / Rabby / any EVM wallet — export the private key after creating
```

Tell the user to save their private key securely — it will not be shown again.

**Have a wallet** — ask: "Please tell me your wallet **address** (not the private key) so I can check your balance."

### Step 1 — Discover providers

`providers` reads on-chain service registrations directly — there is **no `--api` flag**. It uses the `RPC_URL` and `SETTLEMENT_CONTRACT` you set during session setup (from the broker's `/api/info` on the broker path, or from your answers on the direct path), so the same command works for both paths:

```bash
$USER_CLI providers
```

It reads the chain since the contract was deployed, which takes up to a minute. To target a different network or contract without changing those env vars, pass the chain flags explicitly:

```bash
$USER_CLI providers --rpc "$RPC_URL" --contract "$SETTLEMENT_CONTRACT"
```

After picking a provider, update `API` to the selected provider URL (from the export commands printed by the command). From this point on, `API` always points to the provider, not the broker.

The command prints the providers that can settle at the moment, with their URL and prices. Example output:

```
[1] 0x59d1...44dd
    URL:        https://<provider-host>
    Create fee: 0.0600 0G
    CPU price:  0.001000 0G/CPU/min
    Mem price:  0.000500 0G/GB/min
```

> The provider address is a key inside the provider's TEE: it signs what the user
> is charged, and deposits are bound to it. There is no separate signer.

With a single provider it also prints ready-to-use export commands. Have the user run
them, or fill in the chosen provider:

```bash
export PROVIDER=<provider-address>
export API=<provider-url>
```

- Single provider → use it automatically
- Multiple providers → show the list and ask user to pick

Note the create fee and per-resource pricing for the chosen provider — you will need them in Step 2.

Then look at what the provider takes:

```bash
curl -s $API/api/info | grep -o '"sealed_only":[a-z]*'
```

`"sealed_only":true` means it runs **sealed** sandboxes only. Those have no SSH, no
`exec` and no toolbox, so Mode A, Mode B and OpenClaw below do not work there: a sealed
sandbox runs the program its snapshot brings, reachable on port 8080. If the user wants
to work inside the sandbox, pick a provider that says `false`.

### Step 2 — Balance check & deposit

Use the wallet address (not the private key) to check balance:

```bash
$USER_CLI balance --address <wallet-address> --provider $PROVIDER
```

Output:
```
Wallet balance:  X neuron  (X.XX 0G)  ← for gas
Contract balance:Y neuron  (Y.YY 0G)  ← for sandbox billing
```

Show the provider's pricing from Step 1 and ask: "Would you like to deposit? If so, how much 0G?"

At minimum the balance must cover the **create fee** (shown in Step 1 output) plus one billing period of compute (`voucher_interval_sec` in `$API/api/info`); more for the intended usage time. Recommended: **1–10 0G** for comfortable usage.

If depositing:
```bash
$USER_CLI deposit --provider $PROVIDER --amount <amount> --chain-id $CHAIN_ID
```

Confirm balance again after deposit.

### Step 3 — Acknowledge the provider's app

Once per provider app, and again whenever its operator changes the prices or the
software — until then nothing can be created or started (`TEE signer not acknowledged`):

```bash
$USER_CLI acknowledge --provider $PROVIDER --chain-id $CHAIN_ID
```

It shows what is being acknowledged and asks; `--yes` skips the question.

### Step 4 — Check for existing sandboxes

```bash
$USER_CLI list --api $API
```

- **Sandboxes found** → show list, ask: reuse one or create new?
  - Reuse: `$USER_CLI start --api $API --id <id>`
  - Create new → Step 5
- **No sandboxes** → Step 5 directly

### Step 5 — Understand goal, recommend snapshot

First ask:
> "What do you want to use this sandbox for?"

Then list available snapshots:
```bash
$USER_CLI snapshots --api $API
```

A sandbox is always made from a snapshot, and the snapshot fixes its CPU, memory and
disk. Which ones there are is up to the provider; usual ones:

| Snapshot | Specs | For |
|----------|-------|-----|
| **0g-ubuntu22** | 1 CPU / 1 GB | General vibe coding, running code, light services |
| **0g-openclaw** | 2 CPU / 4 GB | AI coding assistant (OpenClaw gateway) in a secure sandbox |

Based on goal, recommend:

| User goal | Recommendation |
|-----------|----------------|
| General vibe coding / running code | **0g-ubuntu22** snapshot (1C/1G) |
| AI coding assistant in secure sandbox | **0g-openclaw** snapshot (2C/4G) |
| Specific environment (Rust, Python…) | Match from snapshot list |
| Needs more CPU/memory | A snapshot of that size, if the provider has one (`cpu`, `mem`, `disk` in the list) |

**STOP and present recommendation:**
> "Based on your goal, I recommend **[snapshot]**: [one-line description].
> Shall I use this? Or do you have another preference?"

Wait for confirmation before proceeding.

### Step 6 — Create sandbox

```bash
$USER_CLI create --api $API --name <friendly-name> --snapshot <name>

# Sealed sandbox — TEE attestation injected, SSH and toolbox permanently blocked.
$USER_CLI create --api $API --name <friendly-name> --sealed --snapshot <name>

# Restrict public ports — only listed ports are reachable without auth;
# all other ports require the owner's preview token. Omit = no port is public
# (of a sealed sandbox: 8080 only).
$USER_CLI create --api $API --name <friendly-name> --snapshot <name> --ports 8000,3000
# Rules: max 16 ports; system ports 22222/2280/33333 rejected; immutable after
# create; sealed + --ports must include 8080. The create response returns
# ready-to-use `preview_urls` for each listed port.
```

Copy the returned sandbox ID:
```bash
export SANDBOX_ID=<returned-id>
```

Billing starts immediately. **Do NOT wait for the sandbox to be ready** — start the mode discussion while it starts up. If user chose **openclaw** → skip to **OpenClaw Mode**.

### Step 6b — Accessing sandbox service ports

If the provider has `PROXY_DOMAIN` configured, the ports named in `--ports` at create (and 8080 of a sealed sandbox) are reachable without auth at:
```
<protocol>://<port>-<sandboxId>.<PROXY_DOMAIN>/<path>
```
For example, if a process listens on port 8000 inside the sandbox and `--ports 8000` was given:
```
https://8000-<sandboxId>.<provider-domain>/
```
Prefer the `preview_urls` field from the create response — it is already the
correct protocol + domain. Requires the provider to have wildcard DNS + TLS for
`*.<PROXY_DOMAIN>`; if the subdomain doesn't resolve, report it to the provider.

> **Note:** Sealed sandboxes (`--sealed`) block SSH and toolbox access — use the proxy URL to reach services running inside them.

### Step 7 — Recommend vibe coding mode

| User's goal | Recommendation |
|-------------|----------------|
| Starting a new project from scratch | **Mode A** — Claude edits locally, rsync syncs to sandbox |
| Modifying an existing local project | **Mode A** — local code + remote execution |
| Running an existing GitHub project | **Mode B** — git clone into sandbox and run directly |
| Quick one-off command | **Mode B** — remote exec directly |
| Sealed execution environment | No mode: no SSH, `exec` or toolbox; services via the URL on port 8080 |

Present the recommendation and wait for confirmation, then proceed.

---

## Mode A — Local AI + Remote Execution (rsync)

Known issues:
- `exec` hands the command to the sandbox's shell (zsh or bash, else sh): `&&`, pipes and variables work. It is no login shell, and it ends after `--timeout` seconds (30).
- `apt-get` inside sandbox may require `sudo`.

### Step 1 — Verify rsync is available (MANDATORY before syncing)

**Local machine:**
```bash
which rsync sshpass
# If missing:
sudo apt-get install -y rsync sshpass   # Ubuntu/Debian
brew install rsync sshpass               # macOS
```

**Sandbox — check and install if missing:**
```bash
$USER_CLI exec --api $API --id $SANDBOX_ID --cmd "which rsync"
```

If the output is empty (not found), install it:
```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --timeout 300 --cmd "apt-get update -qq && apt-get install -y rsync"
```

Confirm installed before proceeding:
```bash
$USER_CLI exec --api $API --id $SANDBOX_ID --cmd "rsync --version"
```

### Step 2 — Test rsync protocol support (MANDATORY before syncing)

The sandbox SSH shell may be restricted and block the rsync protocol even when rsync binary is present. Always test first:

```bash
export LOCAL_DIR=/path/to/your/project
export REMOTE_DIR='~/workspace'   # quoted: ~ is the sandbox's home, not this machine's

# Get SSH credentials
# NOTE: use 2>&1 — "Password:" line comes from stderr
SSH_OUTPUT=$($USER_CLI ssh-access --api $API --id $SANDBOX_ID 2>&1)
SSH_LINE=$(echo "$SSH_OUTPUT" | grep '^ssh ')
PORT=$(echo "$SSH_LINE" | grep -o '\-p [0-9]*' | awk '{print $2}')
USER_HOST=$(echo "$SSH_LINE" | awk '{print $NF}')
TOKEN=$(echo "$SSH_OUTPUT" | grep '^Password:' | awk '{print $2}')

# ⚠️ Known issue: SSH via domain may hang. Replace domain with the provider's direct IP if needed:
# USER_HOST=$(echo "$USER_HOST" | sed 's/<provider-domain>/<provider-ip>/')

# Test rsync protocol — create a tiny test file and try to sync it
echo "test" > /tmp/_rsync_test.txt
RSYNC_TEST=$(sshpass -p $TOKEN rsync -q \
  -e "ssh -p $PORT -o StrictHostKeyChecking=no -o BatchMode=no" \
  /tmp/_rsync_test.txt $USER_HOST:/tmp/_rsync_test.txt 2>&1)

if echo "$RSYNC_TEST" | grep -q "connection unexpectedly closed\|rsync error"; then
  echo "⚠️  rsync protocol not supported by this sandbox SSH — use toolbox upload instead (see below)"
  export RSYNC_OK=0
else
  echo "✅ rsync works — proceeding with sync"
  export RSYNC_OK=1
fi
rm -f /tmp/_rsync_test.txt
```

**If `RSYNC_OK=1` → proceed with rsync sync:**

```bash
# Initial full sync
# NOTE: rsync may exit 255 even on success — verify files instead of exit code
sshpass -p $TOKEN rsync -avz \
  -e "ssh -p $PORT -o StrictHostKeyChecking=no" \
  --exclude='.git' --exclude='__pycache__' --exclude='*.pyc' \
  $LOCAL_DIR/ $USER_HOST:$REMOTE_DIR/ || true

# Watch mode (Linux — requires inotifywait)
while inotifywait -r -e modify,create,delete --exclude='(__pycache__|\.git)' $LOCAL_DIR; do
  sshpass -p $TOKEN rsync -avz \
    -e "ssh -p $PORT -o StrictHostKeyChecking=no" \
    --exclude='.git' --exclude='__pycache__' --exclude='*.pyc' \
    $LOCAL_DIR/ $USER_HOST:$REMOTE_DIR/ || true
done &
```

> SSH token expires ~1h. Re-run `ssh-access` to refresh.

**If `RSYNC_OK=0` → upload via exec + base64 instead:**

> Daytona v0.189 changed `files/upload` to multipart form (JSON base64 body no
> longer works, and the CLI toolbox command only sends JSON). Write files
> through `exec` instead:

```bash
# Upload a single file
FILE=main.py
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "mkdir -p $REMOTE_DIR && echo $(base64 < $LOCAL_DIR/$FILE | tr -d '\n') | base64 -d > $REMOTE_DIR/$FILE"

# For multiple files — loop over them
for FILE in $(find $LOCAL_DIR -type f -not -path '*/.git/*' -not -name '*.pyc'); do
  REL=${FILE#$LOCAL_DIR/}
  $USER_CLI exec --api $API --id $SANDBOX_ID \
    --cmd "mkdir -p $REMOTE_DIR/$(dirname $REL) && echo $(base64 < $FILE | tr -d '\n') | base64 -d > $REMOTE_DIR/$REL"
done
```

### Run code after sync

```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "cd $REMOTE_DIR && python3 main.py"
```

From now on: agent only **edits local files + execs in sandbox**. Never manually rsync again. For watch mode with toolbox: upload only the changed file after each edit.

---

## Mode B — Direct Remote Execution

```bash
# Clone repo into sandbox
$USER_CLI toolbox \
  --api $API --id $SANDBOX_ID \
  --method POST --action git/clone \
  --body '{"url":"https://github.com/org/repo","path":"/home/daytona/project"}'

# Install deps and run
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --timeout 300 --cmd "cd /home/daytona/project && pip install -r requirements.txt && python main.py"
```

---

## OpenClaw Mode — AI Coding in Secure Sandbox

For users who chose the **openclaw** snapshot. OpenClaw is an AI coding gateway (powered by Claude) running privately inside the sandbox — code and API key never leave it.

Present the setup plan and ask how the user wants to proceed:

> Here's how we'll set up OpenClaw:
>
> 1. **Start Gateway** — start openclaw gateway inside the sandbox (port 3284)
> 2. **Get Token** — read the auth token auto-generated by the gateway
> 3. **SSH Tunnel** — forward local port to sandbox — you run this on your **local machine**
> 4. **Open Browser** — visit `http://localhost:13284/#token=<token>`
>
> **You'll need Anthropic credentials.** Two DIFFERENT kinds — do not mix them up:
> - **API key** (`sk-ant-api…`, from https://console.anthropic.com/settings/keys)
>   → export as `ANTHROPIC_API_KEY` before starting the gateway.
> - **Claude Code OAuth token** (`sk-ant-oat…`, from `claude setup-token`)
>   → this is NOT an API key and must NOT go into `ANTHROPIC_API_KEY`.
>   Register it inside the sandbox via `openclaw models auth add` (paste-token
>   flow) after the gateway is set up.
>
> **Choose setup method:**
> - `A` — **Agent-assisted**: I'll run all steps and give you the SSH tunnel command
> - `B` — **Self-configure via SSH**: I'll give you a token and a step-by-step tutorial
>
> Choice (A or B)?

Proceed with Step 1.

**Step 1 — Configure gateway (mode + auth token), then start**

If using an **API key**, verify it is set in the terminal (`echo $ANTHROPIC_API_KEY`);
if empty, stop and ask the user to set it. (OAuth-token users skip this — their
credential is registered in Step 2b instead.)

> Current openclaw (2026.x) **refuses to bind to lan without gateway auth**
> ("Refusing to bind gateway to lan without auth") — the auth token is no longer
> auto-generated on first start. Set it explicitly BEFORE starting. Also:
> `nohup … &` inside `exec` dies with the exec session — use `setsid`.

```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "/bin/bash -c 'openclaw config set gateway.mode local && openclaw config set gateway.auth.mode token && openclaw config set gateway.auth.token \$(openssl rand -hex 16)'"

$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "/bin/bash -c 'export ANTHROPIC_API_KEY=$ANTHROPIC_API_KEY; setsid nohup openclaw gateway run --bind lan --port 3284 </dev/null >/tmp/openclaw.log 2>&1 & echo launched'"
```

Wait a few seconds, confirm it is actually up (the process must survive the exec
session — if `port3284:000`, it died; check /tmp/openclaw.log):
```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "/bin/bash -c 'sleep 5; curl -s -o /dev/null -w \"port3284:%{http_code}\" http://127.0.0.1:3284/'"
```

**Step 2 — Get gateway auth token**

```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "/bin/bash -c 'node -e \"console.log(require(\\\"/root/.openclaw/openclaw.json\\\").gateway.auth.token)\"'"
```

**Step 2b — (OAuth-token users only) register the Claude Code token**

```bash
$USER_CLI exec --api $API --id $SANDBOX_ID \
  --cmd "/bin/bash -c 'openclaw models auth add'"   # paste the sk-ant-oat… token when prompted
```
(If the interactive flow doesn't work over exec, do this step via SSH — Option B.)

Show the gateway token clearly, then say:
> Token retrieved: `<token>`
> Next, run the following command on your **local machine**, then let me know when it's running.

**Step 3 — SSH tunnel (user runs on local machine)**

```bash
ssh -N -L 13284:localhost:3284 -p 2222 -o StrictHostKeyChecking=no '<SSH_TOKEN>@HOST' &
```

> ⚠️ Use port **13284** (not 3284) — local 3284 may already be in use.
> ⚠️ zsh users: wrap SSH token in **single quotes** — `!` triggers history expansion.
> ⚠️ Known issue: SSH via domain hangs on port 2222. Replace HOST with the provider's direct IP if it hangs.

**Step 4 — Open in browser**

> **http://localhost:13284/#token=`<openclaw-token>`**
> Must use `#token=...` (hash fragment), NOT `?token=...`.

**Option B — Self-configure via SSH**

```bash
$USER_CLI ssh-access --api $API --id $SANDBOX_ID
```

Present the SSH token and the following exact steps to the user:

```bash
# 1. SSH into the sandbox (use the token from ssh-access output as password)
ssh -p <PORT> -o StrictHostKeyChecking=no '<TOKEN>@<HOST>'

# 2. Inside the sandbox — set gateway mode + auth token, then start.
#    API-key users: export ANTHROPIC_API_KEY first.
#    OAuth-token users (claude setup-token): do NOT export it as ANTHROPIC_API_KEY —
#    run `openclaw models auth add` and paste the sk-ant-oat… token instead.
openclaw config set gateway.mode local
openclaw config set gateway.auth.mode token
openclaw config set gateway.auth.token $(openssl rand -hex 16)
export ANTHROPIC_API_KEY=sk-ant-api-<your-key>   # API-key users only
setsid nohup openclaw gateway run --bind lan --port 3284 </dev/null >/tmp/openclaw.log 2>&1 &
# Press Enter once to return to prompt, then:
sleep 5 && curl -s -o /dev/null -w "port3284:%{http_code}\n" http://127.0.0.1:3284/

# 3. Get auth token
node -e "console.log(require('/root/.openclaw/openclaw.json').gateway.auth.token)"

# 4. Exit sandbox, then in a new terminal — SSH tunnel (port forward)
ssh -N -L 13284:localhost:3284 -p 2222 -o StrictHostKeyChecking=no '<TOKEN>@<HOST>' &

# 5. Open browser
# http://localhost:13284/#token=<token-from-step-3>
```

**Important:** `ANTHROPIC_API_KEY` must be exported as an env var **before** starting the gateway — there is no `openclaw config set` for it. Do NOT suggest `openclaw config set anthropic.*`.

**Gotchas:**
- Must set `gateway.mode local` AND `gateway.auth.mode token` + `gateway.auth.token`
  before starting — current openclaw refuses lan bind without auth
- Backgrounding: plain `nohup … &` dies when the exec session ends —
  use `setsid nohup … </dev/null >log 2>&1 &`
- `ANTHROPIC_API_KEY` accepts real API keys (sk-ant-api…) ONLY.
  `claude setup-token` output (sk-ant-oat…) is an OAuth token → register via
  `openclaw models auth add`, never via ANTHROPIC_API_KEY
- Do NOT use `openclaw config set anthropic.*` (invalid key path, will error)
- Gateway token is at `gateway.auth.token` in /root/.openclaw/openclaw.json
- Browser URL must use `#token=` hash fragment
- SSH token expires 60 min → re-run `ssh-access` to refresh tunnel
- Stop gateway: `exec --cmd "/bin/bash -c 'pkill -f openclaw'"`

---

## Sandbox Management

```bash
# List
$USER_CLI list --api $API

# Start stopped sandbox
$USER_CLI start --api $API --id $SANDBOX_ID

# Stop (billing ends; the period that has begun is paid)
$USER_CLI stop --api $API --id $SANDBOX_ID

# Delete (permanent)
$USER_CLI delete --api $API --id $SANDBOX_ID

# SSH access (60-min token)
$USER_CLI ssh-access --api $API --id $SANDBOX_ID

# Check balance (use address, not key)
$USER_CLI balance --address <wallet-address> --provider $PROVIDER
```

---

## Toolbox Quick Reference

```bash
$USER_CLI toolbox \
  --api $API --id $SANDBOX_ID \
  [--method POST] --action <action> [--body '<json>']
```

| Action | Method | Description |
|--------|--------|-------------|
| `files` | GET | List files |
| `files/upload` | POST | ⚠ v0.189: multipart form — NOT usable via `--body` JSON; use exec+base64 instead |
| `files/download` | GET | Download a file |
| `git/status` | GET | Git status |
| `git/clone` | POST | Clone repo |
| `git/commit` | POST | Commit changes |
| `process/execute` | POST | Run command (full output) |
| `project-dir` | GET | Get project directory |

---

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| `insufficient balance` on create or start | What is left does not cover the create fee and one billing period; the answer says `available` and `required` | `deposit` more |
| `TEE signer not acknowledged` | Never acknowledged, or the operator changed prices or software since | `acknowledge` (Step 3) |
| `this provider only accepts sealed sandboxes` | `sealed_only` provider | `--sealed`, or another provider |
| `query exceeds max block range`, or `signed message must bind the request` | `0g-user` is an old one | `rm ~/.local/bin/0g-user` and run the set-up again |
| `deposit: insufficient funds` | Wallet has no 0G | Transfer 0G to wallet first |
| `GetBalance` revert | Wrong contract address | Check `SETTLEMENT_CONTRACT` |
| Sandbox state is `stopped` | Auto-stopped or billing stopped it | Run `start` before `exec` |
| SSH token expired | 60-min TTL | Re-run `ssh-access` |
| `sudo apt-get` fails in sandbox | User may already be root | Try without sudo |
| rsync exit 255 | SSH closes after transfer | Normal — verify files instead |
| rsync `connection unexpectedly closed (code 12)` | Sandbox SSH is restricted shell, blocks rsync protocol | Use toolbox upload fallback |
| Toolbox 403 | Wrong owner | Confirm `SANDBOX_ID` belongs to this `USER_KEY` |
| `exec` output missing env vars | No login shell | Wrap: `sh -c '. ~/.cargo/env && ...'` |
