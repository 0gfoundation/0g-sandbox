# 0G Sandbox — SDK 与 API 参考

> English version: [API_REFERENCE.md](API_REFERENCE.md)

> 计费代理:通过 EIP-191 钱包签名认证用户、管理 Daytona 沙箱,并用 0G 代币在链上结算用量费用。

---

## 目录

1. [快速开始](#快速开始)
2. [认证](#认证)
3. [HTTP API 参考](#http-api-参考)
4. [Toolbox API(远程执行)](#toolbox-api远程执行)
5. [CLI 参考](#cli-参考)
6. [链上合约 API](#链上合约-api)
7. [数据类型与对象](#数据类型与对象)
8. [错误参考](#错误参考)
9. [计费概念](#计费概念)

---

## 快速开始

### 1. 在链上充值

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ deposit \
  --provider 0x<provider-address> \
  --amount 0.01 \
  --rpc https://evmrpc-testnet.0g.ai \
  --contract 0x<contract-address>
```

### 2. Acknowledge(确认)TEE signer

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ acknowledge \
  --provider 0x<provider-address> \
  --rpc https://evmrpc-testnet.0g.ai \
  --contract 0x<contract-address>
```

### 3. 创建沙箱

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ create \
  --api http://<0g-sandbox>:8080 \
  --snapshot <snapshot-name>        # 从这里选: go run ./cmd/user/ snapshots --api …
```

### 4. 在沙箱里执行命令

```bash
USER_KEY=0x<your-private-key> go run ./cmd/user/ exec \
  --api http://<0g-sandbox>:8080 \
  --id <sandbox-id> \
  --cmd "python3 --version"
```

---

## 认证

除公开端点外,所有 `/api/` 端点都需要三个由 **EIP-191** 钱包签名派生的 HTTP 头。

### 必需的请求头

| Header | 格式 | 说明 |
|--------|------|------|
| `X-Wallet-Address` | `0x<hex>` | 你的以太坊钱包地址 |
| `X-Signed-Message` | Base64 字符串 | 签名的请求对象,先 JSON 编码再 base64 |
| `X-Wallet-Signature` | `0x<hex>` | 65 字节 ECDSA 签名(R\|\|S\|\|V,V ∈ {27,28}) |

### 签名请求对象

构造以下 JSON 对象,并**严格按此字段顺序**序列化:

```json
{
  "action":      "POST:/api/sandbox",
  "body_sha256": "0x6f2a…",
  "expires_at":  1709500000,
  "nonce":       "a3f8c2d1e4b7069512345678abcdef01",
  "payload":     {},
  "provider":    "0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e",
  "resource_id": ""
}
```

| 字段 | 类型 | 规则 |
|------|------|------|
| `action` | string | 请求的 `METHOD:path`:大写方法 + provider 收到的 API 路径(`/api/...`),有查询参数时带上 `?query`,例如 `POST:/api/sandbox/<id>/stop`。旧客户端签的是动词(`create`、`list` 等),这种写法只在不带 `body_sha256` 的消息里被接受。 |
| `body_sha256` | string | 实际发送的请求体字节的 SHA-256(`0x` 开头的 hex);没有请求体时是空字节的哈希(`0xe3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`)。它把签名绑定到这一个请求:`action` 或哈希与实际请求不符时,服务端返回 `401`。只有兼容旧客户端的消息可以省略。 |
| `expires_at` | int64 | Unix 时间戳(秒)。必须 `> now` 且 `≤ now + 5 分钟`。 |
| `nonce` | string | 32 字符 hex(16 随机字节)。每个 nonce 只接受一次(存在 Redis 直到过期)。 |
| `payload` | JSON | 仅供参考,服务端不校验(请求体由 `body_sha256` 绑定)。填请求体 JSON 或 `{}`。 |
| `provider` | string | 目标 provider 的链上地址(`GET /api/info` 的 `provider_address`),把签名绑定到这个 provider。兼容旧客户端时**整个省略该字段**(不要填 `""`)。 |
| `resource_id` | string | 资源相关操作的沙箱 ID;`create` / `list` 用空字符串。填写时必须等于请求路径里的 `:id`。 |

> **迁移 — `AUTH_STRICT` 与 `AUTH_REQUIRE_REQUEST_BINDING`。** provider 设置
> `AUTH_STRICT=true` 后,不带 `provider`(以及 `:id` 路由上不带 `resource_id`)的消息
> 会被拒绝。带 `body_sha256` 的消息无论服务端处于什么模式都会被校验;不带它的消息
> 在 provider 设置 `AUTH_REQUIRE_REQUEST_BINDING=true` 之前仍被接受,之后返回
> `401`。两个开关相互独立。所有官方客户端(cmd/user、cmd/provider、TS SDK、网页端)
> 都已发送这三项绑定。

### 签名算法

```
1. 构造 SignedRequest JSON 对象(字段顺序如上)
2. 序列化为 UTF-8 JSON 字节  →  msgBytes
3. 计算 EIP-191 哈希:
     prefix = "\x19Ethereum Signed Message:\n" + len(msgBytes)   (十进制,非 hex)
     hash   = keccak256(prefix + msgBytes)
4. 用私钥对 hash 做 ECDSA 签名
5. 追加 V: sig = R||S||V,其中 V ∈ {27, 28}  (go-ethereum 返回 0/1 时加 27)
6. X-Signed-Message  = base64StdEncode(msgBytes)
   X-Wallet-Signature = "0x" + hex(sigBytes)
   X-Wallet-Address   = checksumHex(publicKeyToAddress(privKey))
```

### Go 实现

```go
import (
    "crypto/rand"
    "crypto/sha256"
    "encoding/base64"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "time"

    "github.com/ethereum/go-ethereum/crypto"
)

type signedRequest struct {
    Action     string          `json:"action"`
    BodySHA256 string          `json:"body_sha256"`
    ExpiresAt  int64           `json:"expires_at"`
    Nonce      string          `json:"nonce"`
    Payload    json.RawMessage `json:"payload"`
    Provider   string          `json:"provider,omitempty"`
    ResourceID string          `json:"resource_id"`
}

// path 是 API 路径("/api/...",含查询参数);body 是实际发送的字节(无请求体传 nil)。
func signRequest(privKey *ecdsa.PrivateKey, provider, method, path, resourceID string, body []byte) (xSignedMessage, xSignature, xWalletAddr string) {
    addr := crypto.PubkeyToAddress(privKey.PublicKey)

    nonceBuf := make([]byte, 16)
    rand.Read(nonceBuf)
    bodySum := sha256.Sum256(body)

    req := signedRequest{
        Action:     method + ":" + path,
        BodySHA256: "0x" + hex.EncodeToString(bodySum[:]),
        ExpiresAt:  time.Now().Add(3 * time.Minute).Unix(),
        Nonce:      hex.EncodeToString(nonceBuf),
        Payload:    json.RawMessage(`{}`),
        Provider:   provider,
        ResourceID: resourceID,
    }
    msgBytes, _ := json.Marshal(req)

    prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(msgBytes))
    hash := crypto.Keccak256([]byte(prefix), msgBytes)

    sigBytes, _ := crypto.Sign(hash, privKey)
    sigBytes[64] += 27 // normalize V

    return base64.StdEncoding.EncodeToString(msgBytes),
        "0x" + hex.EncodeToString(sigBytes),
        addr.Hex()
}
```

### JavaScript / ethers.js 实现

```js
import { ethers } from "ethers";

// path:API 路径("/api/...",含查询参数);bodyStr:实际发送的请求体(无则 "")。
async function signRequest(wallet, provider, method, path, resourceId, bodyStr = "") {
  const nonce = ethers.hexlify(ethers.randomBytes(16)).slice(2); // 32 hex chars
  const expiresAt = Math.floor(Date.now() / 1000) + 180; // 3 min

  const req = {
    action: `${method}:${path}`,
    body_sha256: ethers.sha256(ethers.toUtf8Bytes(bodyStr)),
    expires_at: expiresAt,
    nonce,
    payload: {},
    provider,
    resource_id: resourceId,
  };
  const msgBytes = new TextEncoder().encode(JSON.stringify(req));

  // ethers.signMessage prepends the EIP-191 prefix automatically
  const signature = await wallet.signMessage(msgBytes);

  return {
    "X-Wallet-Address":   wallet.address,
    "X-Signed-Message":   btoa(String.fromCharCode(...msgBytes)),
    "X-Wallet-Signature": signature,
  };
}

// Usage
const wallet = new ethers.Wallet("0x<private-key>");
const body = JSON.stringify({ snapshot: "0g-ubuntu22" });
const headers = await signRequest(wallet, "0x<provider_address>", "POST", "/api/sandbox", "", body);
const resp = await fetch("http://<proxy>/api/sandbox", {
  method: "POST",
  headers: { ...headers, "Content-Type": "application/json" },
  body,
});
```

---

## HTTP API 参考

### 公开端点(无需认证)

#### `GET /healthz`
存活探针。
```json
{ "ok": true }
```

#### `GET /api/info`
服务器配置与定价。
```json
{
  "contract_address":     "0x...",
  "provider_address":     "0x...",
  "provider_key_source":  "kms",
  "node_address":         "0x...",
  "provider_endorsement": "0x...",
  "provider_key_material":"70726f7669646572",
  "provider_in_evidence": true,
  "owner_address":        "0x...",
  "app_id":               "0g-sandbox-provider",
  "chain_id":             16602,
  "rpc_url":              "https://evmrpc-testnet.0g.ai",
  "create_fee":           "60000000000000000",
  "compute_price_per_sec":"0",
  "voucher_interval_sec": 60,
  "min_balance":          "60000000000000000",
  "sealed_only":          false
}
```

> `compute_price_per_sec` 是 flat-rate 兜底值;当链上配置了 per-resource 定价
> (`price_per_cpu_per_min` / `price_per_mem_gb_per_min`)时它为 `"0"`。
> `min_balance` = `create_fee + compute_price_per_sec × voucher_interval_sec`。
>
> `sealed_only` 反映 provider 的 `SEALED_ONLY` 环境变量。为 `true` 时,任何未设
> `"sealed": true` 的 create 请求都会被 HTTP 400 拒绝。
>
> `provider_address` 是充值、ack、请求签名绑定用的地址。它是什么,看 `provider_key_source`:
> - **`local`:** 节点的 TEE signer,和 `node_address` 相同。tapp-server 每次重启都会变。
> - **`kms`:** app 的 KMS key,每次启动、app 的每个节点都一样。这时 `node_address` 是节点的
>   TEE signer,也就是 TappRegistry 里登记的那个。另外多三个字段:
>   - `provider_endorsement`:该节点给 `addOrUpdateKmsService` 用的背书签名。
>   - `provider_key_material`:KMS material,即 `provider` 的 hex。
>   - `provider_in_evidence`:tapp 是否明确确认 app signer 已被度量。验证
>     `runtime_data.identities` 中的 `app_signer` 条目，从其压缩 secp256k1 公钥派生
>     `provider_address`，并核对 `key_ref` 同时出现在 `runtime_data.key_commitments`
>     和重放通过的 event log 中。

#### `GET /api/attestor-tls`
attestor 当前的 TLS SPKI pin,由本 provider 的 key 签名。sealed 容器经 attestor 转发取得
该声明,只接受 pin 中的 key 作为 attestor 的 TLS 身份。字段顺序固定;响应体为紧凑 JSON,
末尾无换行(此处展开显示)。
```json
{
  "version":          3,
  "chain_id":         16602,
  "registry_address": "0x79d11d8d71784dfed781124e219ad3c62b3a17f6",
  "tls_spki_sha256":  ["2b4d268f…b933", "2bffeb0c…501c"],
  "issued_at":        1793318460,
  "expires_at":       1793318748,
  "signature":        "0x0d07…0e851c"
}
```

| 字段 | 说明 |
|------|------|
| `chain_id`、`registry_address` | EIP-712 domain 范围:provider 所在链与 TappRegistry |
| `tls_spki_sha256` | 1–16 个 attestor TLS SubjectPublicKeyInfo 的 SHA-256;小写 hex,无 `0x`,严格升序 |
| `issued_at`、`expires_at` | Unix 秒;`issued_at < expires_at <= issued_at + 300` |
| `signature` | `provider_address` 对 EIP-712 `AttestorTLS(bytes32[] tlsSpkiSha256,uint64 issuedAt,uint64 expiresAt)` 的签名,domain 为 `0G Sandbox AttestorTLS`、version `3` |

- **`200`:** 已签名的声明。临近过期前,所有调用者拿到相同字节。
- **`429`:** `{"error":"too many requests"}`,带 `Retry-After: 1`。提供缓存的声明不消耗限流令牌。只有需要等待进行中刷新的请求共享一个限额(所有调用者合计每秒 20 个请求,突发 50);超出的请求只在没有可提供的缓存声明时得到 `429`。
- **`503`:** `{"error":"attestor tls unavailable"}`。未同时设置 `ATTESTOR_APP_ID` 与
  `PROVIDER_KEY_SOURCE=kms` 时始终如此。否则会带 `Retry-After: 5`,表示当前没有剩余有效期
  超过 5 秒的声明,例如 attestor app 重新注册或转移所有权后尚未重新授权
  ([APP_IDENTITY.zh.md](APP_IDENTITY.zh.md))。

所有响应都带 `Cache-Control: no-store`。签名与缓存规则见
[APP_IDENTITY.zh.md](APP_IDENTITY.zh.md#attestor-tls-声明get-apiattestor-tls)。

#### `GET /api/providers`
本 billing 实例所服务的那个 provider(provider key 的地址,运行时派生,见上面的 `provider_key_source`)的链上 service 数据。返回一个
数组——目前只有一条——实时读自 `SandboxServing.services`。若该 provider 没有有效的
service 注册(例如调用 `removeService` 之后),返回 `[]`。
```json
[
  {
    "address":                "0x...",
    "url":                    "https://...",
    "app_id":                 "0g-sandbox-provider-testnet",
    "price_per_cpu_per_min":  "1000000000000000",
    "price_per_cpu_per_sec":  "16666666666666",
    "price_per_mem_gb_per_min":"500000000000000",
    "price_per_mem_gb_per_sec":"8333333333333",
    "create_fee":             "60000000000000000"
  }
]
```
所有金额单位为 **neuron**(1 0G = 10¹⁸ neuron)。

> **多 provider 发现(市场视图):** broker 暴露自己的 `GET /api/providers`,由一个
> 链上 indexer 支撑——它扫描 `ServiceUpdated` 事件并列出**所有活跃 provider**,且按
> TappRegistry 过滤:一个 provider 只有在仍是其 `appId` 的当前 owner 时才出现
> (已注销 / 被取代的会被剔除)。市场视图用 broker 端点;本 billing 端点只报告自己的
> provider。

#### `GET /api/snapshots`
provider 的 snapshot 列表,沙箱只能从这里面选一个来创建。
```json
[
  {
    "id":         "d84f3918-...",
    "name":       "ubuntu-2c",
    "imageName":  "registry:6000/daytona/ubuntu:d-09cf0b5747d6a069",
    "state":      "active",
    "cpu":        2,
    "mem":        4,
    "disk":       10,
    "image_hash": "sha256:..."
  }
]
```
`cpu` 单位是核,`mem` 和 `disk` 单位是 GB;由它创建的沙箱就是这个规格,也按这个规格计费。
`image_hash` 是镜像的内容摘要,sealed 容器的证书证明的就是它;镜像暂时读不到时为空。

#### `GET /api/sandbox_list?wallet=0x…`
某个钱包在该 provider 的沙箱。不带 `wallet` 返回 `400`。

#### `GET /api/registry/images`
provider 内部 registry 里的镜像,形如 `registry:6000/<name>:<tag>`。

#### `GET /api/events` — 结算事件
结算合约的 `VoucherSettled` 事件,最新的在前。

**Query 参数:** `since`(unix 秒;默认和 `0` 都是最近 7 天;最多往前 31 天)、`page`(从 `0` 起)、
`page_size`(默认 `50`，最多 `500`)。回答里会写明实际用的 `since` 和 `page_size`。

链上记录一次只为一个调用者读取：一分钟内没轮到返回 `503`，链读不出来返回 `502`。

**响应 `200`:**
```json
{
  "current_block": 7700000,
  "since":         1708895200,
  "total":         1,
  "page":          0,
  "page_size":     50,
  "events": [
    {
      "user":      "0x...",
      "provider":  "0x...",
      "total_fee": "60001200",
      "nonce":     "42",
      "status":    "SUCCESS",
      "tx_hash":   "0x...",
      "block":     7654321,
      "timestamp": 1709500000
    }
  ]
}
```

---

### 余额(需认证)

#### `GET /api/balance` — 调用者能花多少

**Headers:** 认证头(action = `"GET:/api/balance"`,resource_id = `""`)

**响应 `200`:**
```json
{
  "provider":           "0x...",
  "balance":            "100000000000000000",
  "reserved":           "0",
  "outstanding_debt":   "0",
  "pending_settlement": "4000000000000000",
  "available":          "96000000000000000"
}
```

| 字段 | 含义(单位都是 neuron) |
|---|---|
| `balance` | 在该 provider 的链上余额 |
| `reserved` | 正在进行的创建和启动所占用的 |
| `outstanding_debt` | 余额付不起的费用,等充值后补扣 |
| `pending_settlement` | 还没有上链的费用 |
| `available` | `balance` 减去其余三项,最低为 0。创建和启动看的就是它 |

---

### 沙箱端点(需认证)

#### `POST /api/sandbox` — 创建沙箱

**Headers:** 认证头(action = `"POST:/api/sandbox"`,resource_id = `""`)

**Body:**
```json
{
  "snapshot":    "ubuntu-2c",
  "sealed":      false,
  "publicPorts": [8080, 3000]
}
```
只有 `snapshot` 必填。自定义资源字段(`image`、`cpu`、`memory`、`disk`、`gpu`、`class`、`buildInfo`,任意大小写)一律 **400** 拒绝:计费规格始终取自 snapshot 记录。字段名按原样读取:body 中两个字段名只差大小写(`"Snapshot"`,或用 U+017F 的 `"ſnapshot"`)时 **400** 拒绝;`snapshot` 写成其他任何拼法也 **400** 拒绝。

body 只能包含以下顶层字段(任意大小写):`snapshot`、`name`、`env`、`labels`、`sealed`、`seal_id`、`publicPorts`、`user`、`target`、`networkBlockAll`、`networkAllowList`、`public`、`autoStopInterval`、`autoArchiveInterval`、`autoDeleteInterval` 和 `volumes`。其他字段(如 `linkedSandbox`、`gpuType`)一律 **400** 拒绝。无论调用方传什么,provider 都会设置 `public`(见下)、`autoStopInterval` = 0、`autoArchiveInterval` = 60 和 `autoDeleteInterval` = -1(永不自动删除),并移除 `volumes`。`name` 含 `.` 时 **400** 拒绝:Daytona 把沙箱名用作关联沙箱之间的 DNS 别名,带点的名字可能冒充公网主机名。

| 字段 | 类型 | 说明 |
|------|------|------|
| `snapshot` | string | 用来创建的 snapshot 名或 id |
| `name` | string | 显示名称;不能含 `.` |
| `sealed` | bool | `true` 则创建 sealed 沙箱(见下) |
| `publicPorts` | int[] | 公开端口白名单:只有名单内端口可经预览代理公开访问,其余端口回落到预览认证(owner 的 token 仍可用)。不传 = 不公开任何端口(sealed 沙箱只公开 8080)。最多 16 个,范围 1-65535,系统端口 22222/2280/33333 拒绝,创建后不可改。sealed 沙箱的名单必须包含 8080 |

**端口级公开预览**(`"publicPorts": [...]`):
- 要求 provider 运行 0g-daytona fork 镜像;对官方 Daytona 该请求返回 **502**
  (`publicPorts is not supported by this provider's Daytona backend`),且不会留下运行中的沙箱
- `200` 响应会回显 `publicPorts` 并附上
  `preview_urls: {"8080": "http://8080-<id>.<PROXY_DOMAIN>"}`
- 名单外端口返回 **307 跳转**到 provider 的 OIDC 端点(对公众等于被拦)

**Sealed 沙箱**(`"sealed": true`):
- 把 `snapshot` 按名字或 id 解析为唯一一条 snapshot 记录,并把该记录的 id 转发给 Daytona。可能指向多条记录的引用(两条记录同名,或某条记录的 id 是另一条记录的名字)**400** 拒绝
- 通过内部 registry 把镜像解析为 content digest(无法解析则硬失败)
- 拒绝(**400**)不运行镜像自身 entrypoint 的 snapshot:记录中的 entrypoint 与镜像 config 不同,或由 Dockerfile 构建(`buildInfo`)。证书只证明镜像 digest。创建 snapshot 时未指定 entrypoint 的,Daytona 会从镜像填入
- 拒绝(**400**)runner 镜像(记录的 `ref`,即 Daytona 实际启动的副本)的镜像 config digest 与被认证 manifest 不同的 snapshot,或尚无 `ref` 的 snapshot;任一镜像无法读取时返回 **422**。见 [APP_IDENTITY.zh.md](APP_IDENTITY.zh.md#sealed-容器证书v3)
- 生成一个临时 secp256k1 密钥对作为容器的签名身份
- 只接受以下调用者 `env` 键,即 sealed runtime 从其 attestor 读取的键:`ATTESTOR_URL`、`SEAL_BOOT_TICKET`、`SEAL_SECRET_ENV`、`API_KEY`、`CHAIN_RPC_URL`、`AGENTIC_ID_ADDR`、`VERIFIED_FEEDBACK_ADDR`、`INDEXER_URL` 和 `AGENT_FRAMEWORK`。删除调用者 `env` 中所有以 `SANDBOX_` 开头的键,其他任何键(如 `BASH_ENV`、`LD_PRELOAD` 或 `SSL_CERT_FILE`)均 **400** 拒绝。非 sealed 创建可携带任意 `env`。provider 的 runner 必须不经 Daytona daemon 直接启动镜像 entrypoint(`USE_SNAPSHOT_ENTRYPOINT=true`);见 [APP_IDENTITY.zh.md](APP_IDENTITY.zh.md#sealed-容器证书v3)
- 注入 `SANDBOX_SEAL_KEY`(私钥;从响应中剥除)、`SANDBOX_SEAL_ATTESTATION`(v3 证书:`version`、`chain_id`、`registry_address`、`app_id`、`registered_at`、`seal_id`、`pubkey`、`image_hash`、`ts`,以及 provider key 的 EIP-712 `signature`;见 [APP_IDENTITY.zh.md](APP_IDENTITY.zh.md#sealed-容器证书v3)),并在 provider 设置了 `PROXY_DOMAIN` 时注入 `SANDBOX_PROXY_DOMAIN`
- 设置标签 `0g-sealed: "true"` 和 `0g-seal-id: <64-char hex>`
- 在沙箱整个生命周期内**阻断 SSH 和 toolbox 访问**

**Provider 侧 `SEALED_ONLY=true`:** 运营方在 billing 服务器设了这个环境变量后,任何
**不带** `"sealed": true` 的 create 请求都会被 HTTP 400 拒绝
(`{"error": "this provider only accepts sealed sandboxes; set \"sealed\": true in the create request"}`)。可先查 `GET /api/info` 的 `sealed_only` 字段。

**响应 `200`:** Sandbox 对象(见 [数据类型](#数据类型与对象))

**响应 `402`:** 未 acknowledge TEE signer,或余额不足:
```json
{
  "error":              "insufficient balance",
  "available":          "1000000000000000",
  "required":           "63999999999999840",
  "outstanding_debt":   "0",
  "pending_settlement": "0"
}
```

**计费:** 收取创建费和第一个计费周期;`available`(见
[`GET /api/balance`](#get-apibalance--调用者能花多少))要够付这两项。见[最低余额](#最低余额)。

---

#### `GET /api/sandbox` — 列出沙箱

**Headers:** 认证头(action = `"GET:/api/sandbox"`,resource_id = `""`)

**响应 `200`:** 过滤到调用者自己的沙箱对象数组。

也可用 `GET /api/sandbox/paginated`,语义相同。

---

#### `GET /api/sandbox/:id` — 获取沙箱

**Headers:** 认证头(action = `"GET:/api/sandbox/:id"`,resource_id = `":id"`)

**响应 `200`:** Sandbox 对象
**响应 `403`:** 非 owner,或没有这个沙箱

---

#### `POST /api/sandbox/:id/stop` — 停止沙箱

**Headers:** 认证头(action = `"POST:/api/sandbox/:id/stop"`,resource_id = `":id"`)

持有生效 grant 且包含 `stop` 的 grantee 可以像 owner 一样操作,费用计入 owner。

**响应 `200`:** 来自 Daytona 的响应
**计费:** 关闭 compute session,不再收费:每个计费周期都在开始时就已收取。

---

#### `DELETE /api/sandbox/:id` — 删除沙箱

**Headers:** 认证头(action = `"DELETE:/api/sandbox/:id"`,resource_id = `":id"`)

**响应 `200`:** 来自 Daytona 的响应
**计费:** 关闭 compute session,不再收费。

---

#### `POST /api/sandbox/:id/start` — 启动已停止的沙箱

**Headers:** 认证头(action = `"POST:/api/sandbox/:id/start"`,resource_id = `":id"`)

持有生效 grant 且包含 `start` 的 grantee 可以像 owner 一样操作,费用计入 owner。

**响应 `200`:** 来自 Daytona 的响应
**响应 `402`:** 未 acknowledge TEE signer,或余额不够付该沙箱的一个计费周期(响应体同创建)
**计费:** 开启 compute session 并收取第一个周期。没有经过 stop 就停下的沙箱(程序自己退出,或机器重启)会保留原来的 session:在已付的周期内重新启动不收费,过了之后,这次启动开始一个新周期。

---

#### `POST /api/sandbox/:id/archive` — 归档沙箱

**Headers:** 认证头(action = `"POST:/api/sandbox/:id/archive"`,resource_id = `":id"`)

**响应 `200`:** 来自 Daytona 的响应
**计费:** 关闭 compute session,不再收费。

---

#### `PUT /api/sandbox/:id/labels` — 更新标签

**Headers:** 认证头(action = `"PUT:/api/sandbox/:id/labels"`,resource_id = `":id"`)

**Body:**
```json
{ "my-label": "value" }
```
> 注意:`daytona-owner` 受保护,不可被覆盖。

---

#### `POST /api/sandbox/:id/ssh-access` — 获取 SSH 访问令牌

**Headers:** 认证头(action = `"POST:/api/sandbox/:id/ssh-access"`,resource_id = `":id"`)

**响应 `200`:**
```json
{
  "id":         "...",
  "sandboxId":  "...",
  "token":      "<token>",
  "expiresAt":  "2026-12-27T16:00:00.000Z",
  "sshCommand": "ssh -p 2222 <token>@<host>"
}
```
token 就是 SSH 用户名;不需要密码,也不需要密钥文件。
**响应 `403`:** 沙箱是 sealed 的(创建时 `"sealed": true`)—— SSH 访问被永久阻断。

---

#### `POST /api/sandbox/:id/ensure-billing` — 确保计费 session 存在

**Headers:** 认证头(action = `"POST:/api/sandbox/:id/ensure-billing"`,resource_id = `":id"`)

幂等。为那些 `OnCreate` 钩子可能没触发的沙箱(例如客户端在 2xx 响应到达前断开)确保存在计费 session。

**响应 `200`:**
```json
{ "ok": true }
```

> **被禁用的端点:** `POST /api/sandbox/:id/autostop` 和
> `POST /api/sandbox/:id/autoarchive` 返回 `403 Forbidden` —— 这些生命周期策略
> 由 billing 代理管理,用户不能覆盖。

> **其他沙箱操作:** 除上面列出的路由外,只有
> `GET /api/sandbox/:id/ports/:port/preview-url` 和
> `DELETE /api/sandbox/:id/ssh-access` 会转发给 Daytona(仅限 owner;
> 封闭沙箱返回 `403`)。其他任何 `/api/sandbox/:id/<action>` 都会被拒绝,通常是 `403 Forbidden`。

---

### Owner Grant(需认证)

#### `POST /api/grants` — 授权另一个地址 start/stop

**Headers:** 绑定本次请求的认证头(action = `"POST:/api/grants"`,带请求体的 `body_sha256`,resource_id = grantee 地址,`provider` 必填)。无论 `AUTH_REQUIRE_REQUEST_BINDING` 是否开启,grant 接口都只接受绑定了请求的签名。

**请求体**(通过 `body_sha256` 纳入签名):
```json
{ "actions": ["start", "stop"], "valid_until": 0 }
```

`valid_until` 为 unix 秒;`0` 表示永不结束。每个 owner 和 grantee 只有一条 grant,重复创建会替换。

**响应 `200`:** 存储的 grant
**响应 `401`:** 签名没有绑定本次请求(没有 `body_sha256`、方法或路径不同、请求体不同);`provider` 为空
**响应 `400`:** grantee(即签名的 `resource_id`)不是地址、是零地址或 signer 自己;`actions` 为空、有重复或超出 `start`/`stop`;`valid_until` 非 `0` 且不在未来;请求体含未知字段,或 JSON 对象之后还有其他内容

#### `GET /api/grants` — 列出调用者的 grant

**Headers:** 绑定本次请求的认证头(action = `"GET:/api/grants"`,空请求体的 `body_sha256`,resource_id = `""`,`provider` 必填)

**响应 `200`:** `{"grants":[…]}` — 仅 signer 自己的 grant,已过期的不返回

#### `DELETE /api/grants/:grantee` — 撤销 grant

**Headers:** 绑定本次请求的认证头(action = `"DELETE:/api/grants/<grantee>"`,空请求体的 `body_sha256`,resource_id = grantee 地址(= `:grantee`),`provider` 必填)

**响应 `200`:** `{"revoked":true|false}` — 无可撤销时为 `false`
**响应 `401`:** 签名没有绑定本次请求;`provider` 为空;签名的 `resource_id` 与 `:grantee` 不同

#### `GET /api/grants/:owner/:grantee` — 查询单条 grant(公开,无需签名)

**响应 `200`:** 该 grant
**响应 `404`:** `{"error":"no grant"}` — grant 已过期时同样 404

Grant 只让 grantee 通过 `POST /api/sandbox/:id/start` 和 `POST /api/sandbox/:id/stop` 的 owner 检查;其他所有路由(create、delete、archive、ssh-access、toolbox、labels、snapshots)不受影响,grant 也绝不会作用于其他 owner 的沙箱。

---

### 管理员端点(需认证)

调用者必须是管理员:该 provider 的 app 在 TappRegistry 上的 owner,或 `ADMIN_ADDRESSES`
里的钱包。其他人一律得到 **403**。

#### `GET /api/sessions` — 所有沙箱及其计费 session(仅管理员)

**Headers:** 认证头(action = `"GET:/api/sessions"`,resource_id = `""`)

**响应 `200`:** 该 provider 的每个沙箱一行,不论属于谁(见 [数据类型](#数据类型与对象))

---

#### `DELETE /api/sessions/:id` — 关闭一个计费 session(仅管理员)

删除某沙箱的 Redis session 并从 broker 注销它。沙箱本身不会被停止或删除 —— 用于清理在
billing 代理控制路径之外被归档的沙箱遗留的孤儿 session。幂等:即使无 session 也成功。

**响应 `200`:** `{"ok": true}`

---

#### `POST /api/archive-all` — 归档所有运行中的沙箱(仅管理员)

重新部署前使用。先停止再归档所有 `started`/`starting` 沙箱;`stopped` 的直接归档。

**响应 `200`:**
```json
{ "archived": ["id1", "id2"], "skipped": [], "failed": [] }
```

---

#### `DELETE /api/sandbox/:id/force` — 强制删除任意沙箱(仅管理员)

`DELETE /api/sandbox/:id` 的运营方意图覆盖版,无视 owner 删除。与标准 delete(它也通过
`withOwnerOrAdmin` 接受管理员)区分开,便于在审计日志里 grep 出运营方覆盖操作。

**响应 `200`:** 来自 Daytona 的响应
**计费:** 关闭 compute session,不再收费。

---

#### `POST /api/sandbox/:id/force-stop` — 强制停止任意沙箱(仅管理员)

`POST /api/sandbox/:id/stop` 的运营方意图覆盖版。同步:阻塞直到 Daytona 报告沙箱处于
stopped/archived/error 状态,这样后续 start 不会和进行中的 stop 竞态。

**响应 `200`:** `{"id": "...", "state": "stopped"}`
**计费:** 触发 `OnStop` 和 broker 注销。

---

#### `GET /api/audit-log` — 本地 Redis 计费事件日志(仅管理员)

本服务器最近的 50 条计费事件:`created`、`stopped`、`auto_stopped`、`settled`、
`aggregated`、`order_retired`、`error`。与 `GET /api/events`(读链上 `VoucherSettled`
日志)不同,这里也有永远不会上链的事件(例如首张 voucher 之前就被停止)。

**响应 `200`:** `{time, type, message, sandbox_id, order_id, user, amount}` 数组;空字段不出现。

---

#### 队列 + 可观测性(仅管理员)

这些为运营 dashboard 提供数据;仅管理员钱包能从 `cmd/user` 访问。

| 路径 | 用途 |
|---|---|
| `GET /api/queue/summary` | 每个 `(user, provider)` 的待结算 voucher 数 |
| `GET /api/queue/dlq` | 死信队列中的 voucher(签名不符 / provider 不符) |
| `POST /api/queue/dlq/discard` | 丢弃一条 DLQ 条目;请求体 `{"user", "provider", "nonce"}` |
| `POST /api/queue/aggregate` | 把某个 `(user, provider)` 的待结算 voucher 合并成一张;请求体 `{"user", "provider"}` |
| `GET /api/observability` | 队列深度 + 最近告警历史 |

---

#### 镜像、snapshot 与维护(仅管理员)

| 路径 | 用途 |
|---|---|
| `POST /api/registry/pull` | 把镜像导入内部 registry([CLI.md](CLI.md#import-image-dashboard--http-api)) |
| `POST /api/registry/gc` | 清掉已经没有 snapshot 使用的 snapshot 标签;`?dry_run=true` 只列出不删 |
| `POST /api/snapshots` | 把内部 registry 里的镜像注册成 snapshot;请求体 `{"name", "imageName", "cpu", "memory", "disk"}` |
| `DELETE /api/snapshots/:id` | 按 id 删除 snapshot |
| `GET /api/volumes` | Daytona 的 volume |
| `PUT /api/maintenance` | 预告一次计划内维护;请求体 `{"at": "<RFC 3339>", "message": "…"}`,最多提前 30 天 |
| `DELETE /api/maintenance` | 撤回预告 |
| `GET /api/account/orders`、`POST /api/account/orders/:order_id/retire` | 由 account broker 下单的沙箱([ACCOUNT_ROUTE.md](ACCOUNT_ROUTE.md)) |

`GET /api/maintenance` 对任何签名的调用者返回已预告的维护,没有则为 `{"maintenance": null}`。

---

## Toolbox API(远程执行)

toolbox 代理把请求转发给沙箱内的 Daytona toolbox,并做 owner 校验。路径格式:
`/api/toolbox/{sandboxId}/toolbox/{action}`。

**注意:** 对 sealed 沙箱(`0g-sealed: "true"`)返回 `403 Forbidden`。

**认证头:** action = `"<METHOD>:/api/toolbox/{sandboxId}/toolbox/<path>"`,resource_id = `"{sandboxId}"`

支持所有 HTTP 方法(GET、POST、PUT、DELETE)。

### 常用 Action

| Action | 方法 | 说明 |
|--------|------|------|
| `process/execute` | POST | 执行 shell 命令 |
| `files` | GET | 列文件 |
| `files/download` | GET | 下载文件(`?path=<path>`) |
| `files/upload` | POST | 上传文件 |
| `files/find` | GET | 搜索文件 |
| `git/status` | GET | Git status |
| `git/clone` | POST | 克隆仓库 |
| `git/commit` | POST | Git commit |
| `git/push` | POST | Git push |
| `git/pull` | POST | Git pull |
| `project-dir` | GET | 获取项目目录路径 |
| `user-home-dir` | GET | 获取用户 home 目录 |

### `POST /api/toolbox/:id/toolbox/process/execute`

**Body:**
```json
{ "command": "echo hello", "timeout": 30 }
```

**响应 `200`:**
```json
{ "exitCode": 0, "result": "hello\n" }
```

### 示例:用 curl 列文件

```bash
curl -X GET "http://<proxy>/api/toolbox/<sandbox-id>/toolbox/files" \
  -H "X-Wallet-Address: 0x..." \
  -H "X-Signed-Message: <base64>" \
  -H "X-Wallet-Signature: 0x..."
```

---

## CLI 参考

`cmd/user` 二进制提供了一个同时覆盖链上和代理操作的参考客户端。设置环境变量
`USER_KEY=0x<private-key>` 可免去每次传 `--key`。

### 链上子命令

#### `balance` — 查询账户余额

```bash
USER_KEY=0x<key> go run ./cmd/user/ balance \
  [--address 0x<address>]           # 默认 key 对应地址
  [--provider 0x<provider>]         # 设置后显示该 provider 的 nonce 和 earnings
  [--rpc <url>]                     # 默认: https://evmrpc-testnet.0g.ai
  [--chain-id <id>]                 # 默认: RPC 节点所在的链
  [--contract 0x<addr>]             # 默认: SETTLEMENT_CONTRACT
```

#### `deposit` — 充值 0G 代币

```bash
USER_KEY=0x<key> go run ./cmd/user/ deposit \
  --provider 0x<provider-address> \
  --amount 0.01 \                   # 单位 0G(如 0.01 = 10^16 neuron)
  [--rpc <url>] [--chain-id <id>] [--contract 0x<addr>]
```

#### `acknowledge` — Acknowledge TEE signer

用户必须先 acknowledge 某 provider 的 TEE signer,该 provider 才能扣其账户。

```bash
USER_KEY=0x<key> go run ./cmd/user/ acknowledge \
  --provider 0x<provider-address> \
  [--tapp 0x<tapp-registry>]        # 默认: 结算合约里登记的那个
  [--yes]                           # 发送前不再询问
  [--revoke]                        # 传此参数则改为撤销
  [--rpc <url>] [--chain-id <id>] [--contract 0x<addr>]
```

---

### API 子命令

多数 API 子命令需要 `--api <0g-sandbox-url>` 和 `USER_KEY` 环境变量。例外:`providers` 直接读链。

#### `providers` — 列出可用 provider

直接读链上 service 注册 —— **无需 `--api`**,无需认证。已经撤下服务、或节点不再有效的 provider 不会列出。

```bash
go run ./cmd/user/ providers \
  [--rpc      <rpc-url>] \
  [--chain-id <chain-id>] \
  [--contract <proxy-address>]
```

输出:
```
Found 2 provider(s) on-chain:

[1] 0xB831371eb2703305f1d9F8542163633D0675CEd7
    URL:         http://<provider-host>:8080
    Create fee:  0.0600 0G
    CPU price:   0.000017 0G/CPU/sec  (0.0010 0G/CPU/min)
    Mem price:   0.000008 0G/GB/sec   (0.0005 0G/GB/min)
    AppId:       0g-sandbox-provider
```

用这里显示的 provider 地址来做 `balance`、`acknowledge`、`deposit`。

#### `create` — 创建沙箱

```bash
USER_KEY=0x<key> go run ./cmd/user/ create \
  --api http://<proxy>:8080 \
  --snapshot <snapshot-name> \      # 或 --image-hash sha256:<hex>
  [--name    <display-name>] \
  [--sealed] \
  [--ports   8080,3000] \           # 要对公网开放的端口
  [--env     KEY=VALUE]             # 可重复
```
规格(CPU、内存、磁盘)由 snapshot 决定。全部参数(包括用于 account broker 的)见 [CLI.md](CLI.md#create)。

#### `list` — 列出沙箱

```bash
USER_KEY=0x<key> go run ./cmd/user/ list --api http://<proxy>:8080
```

#### `start` — 启动已停止的沙箱

```bash
USER_KEY=0x<key> go run ./cmd/user/ start \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `stop` — 停止沙箱

```bash
USER_KEY=0x<key> go run ./cmd/user/ stop \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `delete` — 删除沙箱

```bash
USER_KEY=0x<key> go run ./cmd/user/ delete \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
```

#### `exec` — 执行 shell 命令

```bash
USER_KEY=0x<key> go run ./cmd/user/ exec \
  --api http://<proxy>:8080 \
  --id <sandbox-id> \
  --cmd "python3 -c \"print('hello')\"" \
  [--timeout 30]                    # 秒,默认 30
```

输出:命令的 stdout/stderr。以命令的退出码退出。

#### `toolbox` — 任意 toolbox API 调用

```bash
USER_KEY=0x<key> go run ./cmd/user/ toolbox \
  --api http://<proxy>:8080 \
  --id <sandbox-id> \
  --action <action-path> \          # 如 files, git/status, process/execute
  [--method GET|POST|PUT|DELETE] \  # 默认 GET
  [--body '{"key":"value"}']        # POST/PUT 的 JSON 体
```

**示例:**
```bash
# 列文件
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> --action files

# Git status
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> --action git/status

# 执行进程
USER_KEY=0x<key> go run ./cmd/user/ toolbox --api http://<proxy>:8080 --id <id> \
  --action process/execute --method POST --body '{"command":"ls -la","timeout":10}'
```

#### `ssh-access` — 获取临时 SSH 访问令牌

令牌有效期 60 分钟。该令牌用作 **SSH 用户名**(无需密码)。

```bash
USER_KEY=0x<key> go run ./cmd/user/ ssh-access \
  --api http://<proxy>:8080 \
  --id <sandbox-id>
# → 打印: ssh -p 2222 TOKEN@<host>
```

用于直接 SSH 或 rsync 同步:
```bash
SSH_CMD=$(USER_KEY=0x<key> go run ./cmd/user/ ssh-access --api http://<proxy>:8080 --id <id> 2>/dev/null)
PORT=$(echo $SSH_CMD | awk '{print $3}')
USER_HOST=$(echo $SSH_CMD | awk '{print $4}')

# 直接 SSH
ssh -p $PORT -o StrictHostKeyChecking=no $USER_HOST

# rsync 本地目录到沙箱
rsync -avz --delete -e "ssh -p $PORT -o StrictHostKeyChecking=no" \
  ./my-project/ "${USER_HOST}:/home/daytona/project/"
```

---

## 链上合约 API

结算合约是部署在 0G Galileo 测试网(chain ID 16602)上的
`BeaconProxy → UpgradeableBeacon → SandboxServing` 三层栈。

> 合约完整接口、地址、部署/升级见 [`../contracts/README.zh.md`](../contracts/README.zh.md)。

### 关键函数(SandboxServing ABI)

#### `deposit(address recipient, address provider)`

向某用户、指定 provider 的账户充值 0G 代币。
```
payable; msg.value = 充值额(neuron / wei)
```

#### `requestRefund(address provider, uint256 amount)` 和 `withdrawRefund(address provider)`

取回充值:`requestRefund` 把调用者在该 provider 的余额里的 `amount`(neuron)单独划出,两小时后用
`withdrawRefund` 取走。再次 request 会替换前一次,并重新计两小时。期间到来的费用如果余额不够付,
仍会从划出的这部分里扣。

#### Acknowledge 一个 provider(TappRegistry)

provider 的 TEE trust root 存在 TappRegistry,而非 SandboxServing。用户调用
`tappRegistry.acknowledgeApp(string appId)` 接受,调用
`tappRegistry.revokeAcknowledgement(string appId)` 撤销。某 provider 的当前
`appId` 读自 `sandbox.services(provider).appId`。

当活跃 TEE 节点集合变化,或 SandboxServing 的价格/createFee 被更新时,TappRegistry 会
bump `ackVersion(appId)`,之前的 acknowledgement 自动失效 —— 用户必须重新 acknowledge,
后续 voucher 才能结算。

#### `getBalance(address user, address provider) → (balance, pendingRefund, refundUnlockAt)`

只读。返回某 `(user, provider)` 的余额和退款状态(单位 neuron)。

#### `getLastNonce(address user, address provider) → uint256`

只读。返回某 `(user, provider)` 对的最后结算 nonce。

#### `getProviderEarnings(address provider) → uint256`

只读。返回某 provider 累计赚取的 neuron 总额。

#### `services(address provider) → Service`

只读。返回 provider 注册信息(public mapping 自动 getter):
```solidity
struct Service {
    string  url;
    string  appId;
    uint256 pricePerCPUPerMin;
    uint256 pricePerMemGBPerMin;
    uint256 createFee;
}
```

#### `settleFeesWithTEE(SandboxVoucher[] vouchers)`

由 provider 的 settler 调用。用户不直接调用。

---

## 数据类型与对象

### Sandbox 对象

```json
{
  "id":    "6f3a1b2c-...",
  "state": "started",
  "labels": {
    "daytona-owner": "0x1234...abcd",
    "0g-sealed":     "true",
    "0g-seal-id":    "a3f8c2d1e4b706951234567890abcdefa3f8c2d1e4b706951234567890abcdef"
  }
}
```

| 字段 | 类型 | 取值 |
|------|------|------|
| `id` | string | UUID |
| `state` | string | `started`、`stopped`、`archived`、`error`;过程中为 `creating`、`starting`、`restoring`、`stopping`、`archiving` |
| `labels["daytona-owner"]` | string | owner 钱包地址(hex) |
| `labels["0g-sealed"]` | string | 若以 `sealed: true` 创建则为 `"true"`;否则不存在 |
| `labels["0g-seal-id"]` | string | 64 字符小写 hex,关联沙箱到其容器证书;非 sealed 沙箱无此项 |

创建时注入的 `SANDBOX_SEAL_KEY` 环境变量**会从所有 API 响应中剥除** —— 它只在容器内部可见。调用者传入的 `SEAL_BOOT_TICKET`（attestor 给该容器的启动票据）同样剥除。

### 代理 URL

当服务器配置了 `PROXY_DOMAIN` 时,创建时写进 `publicPorts` 的服务端口(如 8080、9090)任何人都可通过
Daytona 代理 URL 访问:

```
http://<port>-<sandboxId>.<PROXY_DOMAIN>/<path>
```

示例:
- `PROXY_DOMAIN=<your-ip>.nip.io:4000` → `http://8080-<id>.<your-ip>.nip.io:4000/`
- `PROXY_DOMAIN=sandbox.yourdomain.com` → `http://8080-<id>.sandbox.yourdomain.com/`

其他端口需要 owner 的预览 token。系统端口(22222/TERMINAL、2280/TOOLBOX、33333/RECORDING)无论 `public` 标志如何都无法通过此 URL 访问。

---

### Provider Info 对象

```json
{
  "address":                 "0x...",
  "url":                     "https://...",
  "app_id":                  "0g-sandbox-provider",
  "price_per_cpu_per_min":   "1000000000000000",
  "price_per_cpu_per_sec":   "16666666666666",
  "price_per_mem_gb_per_min":"500000000000000",
  "price_per_mem_gb_per_sec":"8333333333333",
  "create_fee":              "60000000000000000"
}
```

所有金额单位为 **neuron**(string)。

---

### VoucherSettled 事件

```json
{
  "user":      "0x...",
  "provider":  "0x...",
  "total_fee": "60001200",
  "nonce":     "42",
  "status":    "SUCCESS",
  "tx_hash":   "0x...",
  "block":     7654321,
  "timestamp": 1709500000
}
```

---

### 计费 Session 对象

```json
{
  "sandbox_id":     "6f3a1b2c-...",
  "owner":          "0x...",
  "state":          "started",
  "next_voucher_at":1709496000,
  "price_per_sec":  "66666666666664"
}
```

`next_voucher_at`(unix 秒,下一个周期收费的时间)和 `price_per_sec`(neuron)只有在计费
session 开着时才出现。

---

## 错误参考

所有错误都返回 JSON:`{ "error": "<message>" }`

### HTTP 状态码

| 码 | 原因 |
|----|------|
| `400 Bad Request` | 缺必填字段或请求体格式错误 |
| `401 Unauthorized` | 缺失/无效认证头、签名过期(`expires_at ≤ now`)、签名时间过于超前(`expires_at > now + 5min`)、nonce 已用过 |
| `402 Payment Required` | 余额不足以创建或启动沙箱,或未 acknowledge TEE signer |
| `403 Forbidden` | 沙箱归属于其他钱包,或不存在;或沙箱是 sealed 的(SSH、toolbox);或仅管理员端点;或受管端点(`autostop`/`autoarchive`) |
| `413 Request Entity Too Large` | 请求体超过 1 MiB(toolbox 路径为 32 MiB) |
| `500 Internal Server Error` | Redis 错误或意外失败 |
| `429 Too Many Requests` | `GET /api/attestor-tls`:没有可提供的声明,且等待刷新的限额已满(`Retry-After: 1`) |
| `502 Bad Gateway` | 上游 Daytona 或链 RPC 错误 |
| `503 Service Unavailable` | sealed 签发者认证不可用;或 `GET /api/attestor-tls` 没有有效声明 |

### 认证错误信息

| `error` 字段 | 原因 |
|--------------|------|
| `missing auth headers` | 三个头中有一个或多个缺失 |
| `invalid X-Signed-Message encoding` | Base64 解码失败 |
| `invalid signed message JSON` | 解码后字节 JSON 解析失败 |
| `request expired` | `expires_at ≤ now` |
| `expires_at too far in future` | `expires_at > now + 5min` |
| `invalid signature hex` | `X-Wallet-Signature` 不是 hex |
| `invalid signature` | ECDSA 恢复失败,或恢复出的地址 ≠ `X-Wallet-Address` |
| `signed message bound to a different provider` | `provider` 不是该 provider 的地址 |
| `signed message bound to a different resource` | `resource_id` 不是路径中的 `:id` |
| `signed message bound to a different request` | `action` 不是本次请求的方法和路径 |
| `signed message bound to a different body` | `body_sha256` 不是收到的请求体的哈希 |
| `signed message must include the provider address` / `… the resource id` | 开启了 `AUTH_STRICT`,而该字段缺失 |
| `signed message must bind the request (action METHOD:path and body_sha256)` | 开启了 `AUTH_REQUIRE_REQUEST_BINDING`,而 `body_sha256` 缺失 |
| `nonce already used` | 该 nonce 之前见过(防重放) |

---

## 计费概念

### 代币单位

| 单位 | 值 |
|------|-----|
| 1 neuron | 10⁻¹⁸ 0G(最小单位,类似 wei) |
| 1 0G | 10¹⁸ neuron |

所有 API 金额以 **neuron** 的 `string` 表示(避免 JSON 整数溢出)。

### 计费生命周期

```
用户调用 POST /api/sandbox
  → 代理检查可用余额(创建费 + 该 snapshot 的一个计费周期)
  → 注入 daytona-owner 标签后转发给 Daytona
  → billing.OnCreate() 出创建费 voucher 和第一个周期的 voucher,
    并在 Redis 开 compute session

每隔 VOUCHER_INTERVAL_SEC:
  → RunGenerator() 遍历开着的 session
  → 对每个正在运行的沙箱,收取刚开始的这个周期:
    每秒价格 × VOUCHER_INTERVAL_SEC neuron

停止、归档、删除时:
  → 关闭 session,不再收费

settler.Run() 排空 voucher 队列(voucher 一到就提交,或每隔 SETTLE_INTERVAL_SEC):
  → 在链上预览结算状态
  → 分批提交 SettleFeesWithTEE()
  → 遇 INSUFFICIENT_BALANCE:向 Redis 写 stop:sandbox:<id> 键

runStopHandler():
  → 从 Redis 读 stop 键
  → 对沙箱调用 Daytona stop
  → 清理 session 和 stop 键
```

### 最低余额

创建会被拒绝,除非:

```
available ≥ 创建费 + 每秒价格 × VOUCHER_INTERVAL_SEC
每秒价格 = cpu × price_per_cpu_per_sec + 内存 GB × price_per_mem_gb_per_sec
```

`available` 即 `GET /api/balance` 返回的值;价格见 `GET /api/providers`,cpu 和内存取
snapshot 的规格。启动的要求相同,只是没有创建费。

例:创建费 0.06 0G,每核每分钟 0.001 0G,每 GB 每分钟 0.0005 0G,`VOUCHER_INTERVAL_SEC=60`,
snapshot 为 2 核 4 GB:0.06 + 0.004 = 0.064 0G。

如果两种按资源的价格都没设,每个沙箱的每秒价格就是固定的 `COMPUTE_PRICE_PER_SEC`。

### 结算状态码

| 码 | 名称 | 含义 |
|----|------|------|
| `0` | `SUCCESS` | 已结算;余额已扣 |
| `1` | `INSUFFICIENT_BALANCE` | 余额过低;沙箱将被自动停止 |
| `2` | `PROVIDER_MISMATCH` | voucher 的 provider 没有注册服务 |
| `3` | `NOT_ACKNOWLEDGED` | 用户未 acknowledge 该 provider 的 TEE signer |
| `4` | `INVALID_NONCE` | nonce ≤ 最后结算 nonce(必须严格递增) |
| `5` | `INVALID_SIGNATURE` | 不是 voucher 的 provider 自己签的,或该 provider 不是活跃节点(KMS provider:app 已不是当初绑定的那个) |

### Voucher 结构(EIP-712)

Voucher 由 enclave 内的 TEE key 签名:

```solidity
SandboxVoucher {
    address user,
    address provider,
    bytes32 usageHash,   // keccak256(sandboxID, periodStart, periodEnd, seconds)
    uint256 nonce,       // per-(user,provider) 计数器,严格递增
    uint256 totalFee     // 收费,单位 neuron
}
```

链上的 struct 还带有 `bytes signature`,它不在被签名的内容里。

| 字段 | 说明 |
|------|------|
| `user` | 被扣费的钱包地址 |
| `provider` | provider 的地址,同时也是 voucher 的签名者(不校验 `msg.sender`) |
| `usageHash` | 不透明用量指纹:`keccak256(sandboxID ‖ periodStart ‖ periodEnd ‖ seconds)`,`seconds` 是一个周期的长度,创建费为 `0` |
| `nonce` | 每 `(user, provider)` 对严格递增;启动时从链上 seed |
| `totalFee` | compute voucher 为每秒价格 × 所含周期的秒数;create voucher 为创建费 |

domain separator 使用:
```
name    = "0G Sandbox Serving"
version = "1"
chainId = <chain ID>
verifyingContract = <结算合约地址>
```

用户从不直接构造或验证 voucher —— 代理自动处理。
