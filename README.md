# MirrorGate 引擎（mirrorgate-go）

**附属仓库**：本仓库是 MirrorGate 的 **Go 引擎**（`module mirrorgate`，Go 1.23+，零第三方依赖），
从主仓库 [`cyqmq/mirrorgate`](https://github.com/cyqmq/mirrorgate) 拆出。它承载路由/评分/探测的
核心实现，供 CLI、本地网关、C ABI、移动绑定以及**路由控制台的 sitegen** 使用。

## 仓库布局（引擎 / 控制台 / 监测站 / 自动路由）

| 仓库 | 角色 | 子域 |
| --- | --- | --- |
| **本仓库** `cyqmq/mirrorgate-go`（引擎） | Go 引擎 + CLI + sitegen + C ABI + 移动绑定 + 权威 `core.js` | —（库/CLI，无子域） |
| [`cyqmq/mirrorgate`](https://github.com/cyqmq/mirrorgate)（主，控制台） | 静态路由控制台 `site/` + `go.` 短链 Worker `edge/` + 数据管线 | `mirror.<域名>`、`go.<域名>` |
| [`cyqmq/mirrorgate-monitor`](https://github.com/cyqmq/mirrorgate-monitor)（监测站） | Cron 探测 + D1 实时 + MySQL 归档 + 仪表盘 | `ms.<域名>` |
| [`cyqmq/mirrorgate-router`](https://github.com/cyqmq/mirrorgate-router)（自动路由） | 动态路由 Worker（读实时基线选镜像） | `router.<域名>` |

> **引擎即核心**：`core/`（路由/评分/探测/注册表/URL 构造）零第三方依赖、自包含；`cmd/sitegen`
> 消费 `core` 生成控制台数据；`site/assets/core.js` 与 `edge/src/routing.js` 是 `core/` 的**跨语言镜像**，
> 权威副本即本仓库根部的 **`core.js`**（UMD 纯函数），主仓库与 router 仓库各自同步一份。
> 探测样本 `samples/probe-{latency,speed}.*` **留在主仓库**（`types.go` 的 `Default*ProbeURL` 指向
> `raw.githubusercontent.com/cyqmq/mirrorgate/main/samples/...`，拆分后路径不变，基线不受影响）。
> **域名原则**：镜像相关子域全部挂在同一主域名（如 `clc.ccwu.cc`）。

## 内容

| 路径 | 作用 |
| --- | --- |
| `core/` | 引擎：`engine.go`（EWMA 健康/三态熔断/评分选路）、`routing.go`、`url.go`（GitHub URL 解析 + 镜像 URL 构造）、`probe.go`（延迟/吞吐探测）、`registry.go`、`download.go`（断点续传 + SHA-256）、`config.go`、`types.go` |
| `cmd/mirrorgate` | CLI（选路/下载/校验/导入镜像/健康持久化） |
| `cmd/sitegen` | 路由控制台数据生成器：读 hiwiki/监测基线 → `site/data/mirrors.json` + `edge/src/mirrors.generated.js` |
| `gateway/` | 本地 HTTP 网关（浏览器、git、curl、包管理器用） |
| `service/` | service 层（持久化/健康状态） |
| `ffi/c` | C ABI（`mirrorgate.dll`/`.so`/`.dylib` → C/C++/C#/Rust/Python） |
| `ffi/mobile` | gomobile AAR/XCFramework（嵌套模块，Go 1.26+） |
| `scripts/build-*.ps1/.sh` | CLI / native / mobile 构建脚本 |
| `core.js` | **权威共享决策库**（UMD：`parseGitHubInput`/`mirrorURL`/`rankCandidates`），同步给控制台与 router |
| `docs/architecture.md` `docs/integration.md` | 引擎架构与 Go 库集成 |

## 快速开始

```powershell
go build ./cmd/mirrorgate        # CLI
go test ./...                    # 引擎单测（core/gateway/service/cmd）
go vet ./cmd/sitegen
# 生成控制台数据（需主仓库 site/data/* 输入）
go run ./cmd/sitegen -probe=false -no-lifecycle `
  -hiwiki-file ../mirrorgate/site/data/hiwiki-fallback.json `
  -monitor-baseline ../mirrorgate/site/data/baseline.monitor.json `
  -out ../mirrorgate/site/data/mirrors.json `
  -worker-out ../mirrorgate/edge/src/mirrors.generated.js
```

## 嵌入你的程序

```go
import "mirrorgate/core"
```

引擎只依赖标准库；`ffi/mobile` 是独立嵌套模块（用 gomobile 时才构建，由 `scripts/build-mobile.*` 处理）。
集成细节见 `docs/integration.md`，架构见 `docs/architecture.md`。

> 部署（控制台/`go.` Worker/监测站/自动路由，以及各自的 secrets/域名绑定）见各部署仓库的
> `SELF-HOSTING.md`；主仓库 [`cyqmq/mirrorgate`](https://github.com/cyqmq/mirrorgate) 的
> `SELF-HOSTING.md` 覆盖控制台与 `go.` Worker。
