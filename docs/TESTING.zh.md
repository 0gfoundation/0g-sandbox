# 测试指南

> English version: [TESTING.md](TESTING.md)

---

## 概览

| 层级 | 命令 | 需要 | 耗时 |
|---|---|---|---|
| 全部 Go 测试 | `go test ./...` | 无 | 4–6 分钟，一半在 `internal/acctbroker` |
| 其中：真合约 | `go test ./internal/chain/...` | 无 | 几秒 |
| 其中：预存方式的完整流程（同一进程） | `go test ./cmd/billing/ -run TestComponent` | 无 | 约 10 秒 |
| 其中：0G 账户方式的完整流程（同一进程） | `go test ./internal/acctbroker/e2e` | 无 | 约 1 分钟 |
| Solidity 测试 | `make test-contracts` | Docker、forge-std | 几秒 |
| 用真实镜像跑 0G 账户方式 | `go run ./test/prodmode/drive -build` | Docker | 较长，会先构建两个镜像 |

`go test ./...` 已经包含它下面的三行。它用 httptest、miniredis 和模拟链，不访问其他机器。
`internal/daytona` 有三个测试会连真实的 Daytona，连不上就自动跳过（[见下](#真实的-daytona)）。

---

## 各个包的 Go 测试

| 包 | 测试内容 |
|---|---|
| `internal/auth` | EIP-191 钱包签名：过期、nonce 防重放、与 provider、请求、请求体的绑定 |
| `internal/appauth`、`internal/appcode` | 由 tapp 应用签名的请求；从 scan 读出一个应用跑的是什么代码 |
| `internal/billing` | 计费会话、按周期出 voucher、余额预留、nonce、周期生成器 |
| `internal/chain` | 用真合约测链客户端（[见下](#真合约)）；从限制区块范围的节点读事件 |
| `internal/settler` | 结算状态、在途交易、挂起的欠款、停机指令、死信队列 |
| `internal/voucher` | EIP-712 签名、usage hash、队列 |
| `internal/proxy` | provider 的各个路由：归属、按余额准入、端口、密封、账户方式；与 attestor 和 sealed runtime 共享的 known-answer 向量（`testdata/*-v3.json`） |
| `internal/acctusage` | 账户方式沙盒的用量：采样、按分钟汇总、上报 broker、停机 |
| `internal/acctbroker` | 账户 broker：订单、路由、价格、扣费、授权、准入；`accounthttp` 和 `accountfake` 是它的两种账户服务 |
| `internal/broker` | 旧的预存 broker |
| `internal/daytona`、`internal/registry` | Daytona 与内部镜像仓库的客户端 |
| `internal/config`、`internal/tee`、`internal/alert`、`internal/notice`、`internal/usage` | 启动校验、密钥、告警、给沙盒主人的通知、磁盘用量 |
| `cmd/…` | 各服务的组装、命令行工具 |
| `docker/…`、`docs` | 示例配置、镜像仓库的清理；文档里只出现真实存在的命令和参数 |

---

## 真合约

`internal/chain/simchain` 启动 go-ethereum 的模拟链，提供一个 HTTP 节点，并部署
SandboxServing 和 TappRegistry（都在各自的 beacon proxy 之后）：一个有一个节点的应用，
服务和价格都已登记。测试直接拿到 provider 自己的 `chain.Client` 和有钱的钱包：

```go
c := simchain.New(t)
user := c.Wallet()
c.Deposit(user, 1_000_000)
c.Acknowledge(user)
onchain := c.Client() // provider 的链客户端，走 HTTP
```

编译好的合约代码就放在旁边。改了 `contracts/src` 之后要运行 `make build-contracts` 重新生成，
在那之前会有一个测试失败。

| 测试 | 必须成立 |
|---|---|
| `TestTheContractJudgesEveryVoucherByItself` | 一笔交易里有能付的、重复的、钱不够的、没确认过的、伪造的、改过的 voucher：各得各的状态，余额、nonce、收入和历史都对得上 |
| `TestANewPriceWaitsForTheUsersWord` | 改价之后，用户重新确认之前一笔都不结算 |
| `TestAKMSProviderIsBoundByAWordOfANode` | KMS provider 凭在线节点的背书登记，并能结算 |

---

## 组件测试

`cmd/billing/integration_test.go` 按 `main` 的方式组装 provider：钱包签名、代理、计费、
结算、停机处理和周期生成器，跑在上面的模拟链上。Daytona 是假的，Redis 用 miniredis。

| 测试 | 场景 |
|---|---|
| `TestComponent_HappyPath` | 创建、停止、启动、删除：创建费，以及创建和启动时开始的那个周期，在链上一个 neuron 不差地扣掉 |
| `TestComponent_InsufficientBalance` | 预存够三个周期：第四个付不起时沙盒被归档，之后也启动不了 |
| `TestComponent_CreateRefused` | 没有确认过，或者钱不够：返回 402，Daytona 不会收到请求 |
| `TestComponent_OwnershipFiltering` | 归属标签、列表过滤、别人的沙盒返回 403 |
| `TestComponent_BrokerHearsOfCreateAndDelete`、`…BrokerTopUpOnStart` | provider 告诉预存 broker 什么 |

---

## 0G 账户方式

`internal/acctbroker/e2e` 在同一进程里以 mock 模式运行 broker 和 provider，两者之间走真实的 HTTP。
[`test/prodmode`](../test/prodmode/README.md) 以生产模式（没有 `MOCK_TEE`）运行两个镜像，
tapp、scan 和链用替身。

---

## Solidity 测试

`contracts/src/SandboxServing.t.sol`。forge-std 不在本仓库里，先取一次：

```bash
git clone --depth 1 https://github.com/foundry-rs/forge-std contracts/lib/forge-std
make test-contracts
```

---

## 真实的 Daytona

`GET /api/health` 没有回答时自动跳过：

```bash
DAYTONA_API_URL=http://localhost:3000 \
DAYTONA_ADMIN_KEY=daytona_admin_key \
go test ./internal/daytona/... -v -run TestIntegration
```

## 跑着的 provider

要验证整个部署，就像用户那样用一遍：[CLI.md](CLI.md) 从预存一直讲到停掉沙盒，
`balance` 能看到扣了多少。

---

## sealdebug 构建

这个编译标签会改变密封沙盒放行的内容，它的测试要单独跑：

```bash
go test -tags sealdebug ./internal/proxy/
```
