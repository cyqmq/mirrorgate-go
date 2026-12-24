# MirrorGate 架构与设计

本文说明代码组织、关键数据流和设计权衡。所有实现仅依赖 Go 标准库。

## 1. 模块结构

```
mirrorgate/
├─ core/                 核心引擎（纯 Go，无平台依赖）
│  ├─ types.go           公共类型：Config、Mirror、ProbeResult、MirrorHealth、
│  │                     RouteDecision、Candidate、DownloadOptions/Result 等
│  ├─ config.go          默认值、归一化、校验；ResolveConfig
│  ├─ registry.go        内置目录（go:embed）、镜像归一化、文本/JSON 导入
│  ├─ url.go             GitHub URL 解析与分类、镜像路由匹配/模板渲染
│  ├─ probe.go           延迟/速度探测、内容校验、样品聚合、健康度折叠
│  ├─ engine.go          Engine、HTTP 客户端、健康状态读写、持久化
│  ├─ routing.go         候选构建、评分、排序桶、确定性策略、自动探测
│  ├─ download.go        失败切换下载、Range 续传、gzip 解码、SHA-256
│  └─ catalog/mirrors.json
├─ service/              JSON 进 / JSON 出 的门面，供 FFI 与 gomobile 复用
├─ gateway/              本地 HTTP 网关（反向代理 + 管理 API）
├─ ffi/c/                cgo C ABI（main.go）与手写头文件 mirrorgate.h
├─ ffi/mobile/           gomobile 绑定（接口 Session + Open/Version；独立嵌套模块，仅此处依赖 x/mobile）
├─ cmd/mirrorgate/       CLI
├─ examples/             C、C#、Android(Kotlin)、Python 示例
├─ scripts/              构建脚本（CLI 交叉编译、原生库、移动端）
└─ docs/                 架构、集成、镜像文档
```

依赖方向始终单向：`cmd`/`gateway`/`ffi/*` → `service` → `core`。`core` 不感知 CLI、HTTP 网关或任何 FFI 细节。

## 2. 核心对象模型

- **Mirror**：镜像定义。包含 `ID`、`Priority`、`Weight`、`AllowSensitive`、`Disabled`、`Tags` 和一组 `Routes`。每个 `Route` = 可处理的 `Kinds` + `Template`。
- **Registry**：并发安全的镜像集合。构建顺序：内置目录（可禁用）→ 配置覆盖（同 ID 替换 / 新 ID 追加）→ 运行时导入（仅追加，不覆盖已有 ID）。上限 200 条，防止运行时导入无限增长。
- **Engine**：持有 `Registry`、解析后的配置、健康表 `map[mirrorID]*MirrorHealth`、轮转计数器、HTTP 客户端与持久化锁。提供 `Probe`、`Route`、`Download`、`Snapshot`、`ImportMirrors`、`ReportSuccess/ReportFailure`。
- **direct 虚拟镜像**：ID `direct`，优先级 `-10`，仅存在启用直连时；非 GitHub URL 与 CDN URL 的“直连透传”不依赖 `EnableDirect`，也不进入健康表。

## 3. 请求生命周期

### 3.1 路由 `Engine.Route`

1. `ParseGitHubURL` 归一化并分类。非 GitHub 域名 → `passthrough` 决策；GitHub CDN/objects 域名 → `DirectOnly`，只生成直连候选。
2. 解析策略（空则用 `DefaultStrategy`），校验 `ProbeMode`。`auto` 根据 `Kind` 映射到 `latency`/`speed`。
3. 触发探测：
   - `Fresh=true`：按覆盖模式（或策略所需模式、或默认 `probe.mode`）同步探测全部启用目标；
   - 评分型策略且 `AutoProbe=true`：`autoProbe` 只对“可能用于本次路由且缺少所需指标/数据过期/未探测或当前不可用”的镜像发起探测；熔断中跳过；主动探测目标为固定延迟/速度 URL，因此完全不支持这些 URL 的镜像被跳过。
   - 确定性策略不自动探测。
4. `buildCandidates` 生成候选：遍历启用镜像 + 直连，记录路由是否支持、URL、健康指标，并给出不合格原因（被排除、敏感限制、不支持该类型、熔断中）。`direct_only` 强制只保留直连（即使 `EnableDirect=false`）。
5. 若没有合格候选，返回带完整候选列表的决策与 `ErrNoRoute`。
6. 排序：评分型用 `scoreAndSort`；确定性策略按 `priority`、`round_robin`（进程内计数器）或 `sticky`（加权 rendezvous 哈希）。合格候选获得 `Rank=1..n`，不合格候选追加在后且 `Rank=0`。
7. 返回 `RouteDecision`（包含选中项、完整候选、`Why` 可读原因、是否触发探测等）。

`ResolvedURL` 是 `Route` 的薄封装，只返回选中 URL。

### 3.2 评分细节

权重：

| 预设 | latency | speed | reliability | priority |
| --- | --- | --- | --- | --- |
| `latency` | 0.65 | 0.10 | 0.20 | 0.05 |
| `speed` | 0.15 | 0.60 | 0.20 | 0.05 |
| `balanced` | 0.35 | 0.40 | 0.20 | 0.05 |
| `reliability` | 0.15 | 0.15 | 0.65 | 0.05 |

- 延迟与速度在**合格候选集合内**做相对归一化（最小延迟、最大速度）。
- `priority` 在候选集合内 min-max 归一化。
- 对每个候选只在“它实际拥有且有效”的维度上加权并计入分母：
  - `latOK = Available && LatencyValid && LatencyMS > 0`
  - `speedOK = Available && SpeedValid && SpeedBps > 0`
  - 因而仅测过延迟的原生镜像在 `speed` 策略下仍能凭借延迟/可靠性/优先级公平竞争。
- 未探测候选分数为 0；已测但不可用候选仅保留优先级项。
- 分桶顺序：`0` 已测且可用（分数降序）→ `1` 未探测（静态顺序）→ `2` 已测且失败（可靠性降序）。同分按 `priority desc → weight desc → 非直连优先 → ID 升序`。
- `sticky` 使用 FNV-1a 64 位对 `mirrorID + "\x00" + key` 求值，`u ∈ (0,1)`，得分 `-weight/ln(u)`，降序排列。默认 key 为归一化后的完整 URL；网关/CLI/RPC 可显式传 `key`。

### 3.3 探测 `Engine.Probe`

1. 解析选项：模式（默认 `probe.mode`）、采样字节、超时、并发、采样次数、目标 ID 列表、自定义 URL；越界值被钳制或拒绝。
2. 选择目标：所有启用镜像 + 直连（若启用）；可只探测指定 ID（未知 ID 报 `ErrMirrorNotFound`）。
3. 为每个镜像构建探测目标：
   - 延迟模式：`latencySource`（默认 `Hello-World/raw/master/README`）；
   - 速度模式：`speedSource`（默认 `git` 归档 ZIP）。若镜像无法改写速度 URL，但能改写延迟 URL，则回退到延迟探测并标记 `Fallback=true`、`Mode="latency"`；两者都不支持则标记 `Skipped=true`，**不更新健康度**。
   - 探测请求强制 `Accept-Encoding: identity` 与 `Range: bytes=0-(limit-1)`；被强制 gzip/deflate 时透明解压（只读 gzip 头，不显著影响延迟公平性）。
4. 采样（并发受 `concurrency` 限制），每次采样计算：
   - `latency`：从发起请求到收到首字节（`httptrace.GotFirstResponseByte`）；
   - `speed`：读取到的字节数 /（读完时刻 − 首字节时刻）；
   - 延迟模式限制读取 `latencyProbeReadLimit=4096` 字节；速度模式限制读取 `Bytes`（上限 32 MiB）。
5. 内容校验：空响应失败；非 HTML 目标返回 `text/html` 或以 HTML 标签开头失败；默认延迟 URL 去空白后必须等于 `Hello World!`；默认速度 URL 必须以 ZIP 魔数开头；自定义 URL 只做通用校验（非空、非 HTML）。
6. 聚合采样：延迟/总耗时/速度取均值，任一采样失败则整体失败（`samples` 默认 1，最大 5）；记录最后一次状态码与错误。
7. 失败分类（超时、网络、HTTP 状态、响应体读取、内容校验、取消）决定如何更新健康与是否采纳 `Retry-After`。
8. 按 `OK 优先 → 指标值（速度/延迟）→ 静态顺序` 输出报告，`Best` 为第一名。

### 3.4 健康度与熔断

健康记录 `MirrorHealth` 字段：累计探测数/成功数、最后一次探测模式、`Available`、`LatencyValid`/`SpeedValid`、EWMA 延迟/速度、EWMA 可靠性、连续失败、熔断等级与截止时间、最后状态码/错误/探测时间/成功时间/最近结果时间。

- **探测成功**：`alpha = ewma`（默认 0.4）。首次测量直接赋值；之后 `new = alpha*x + (1-alpha)*old`。延迟模式成功会使旧的速度指标失效（`SpeedValid=false`，避免拿旧的吞吐为新延迟背书）；速度模式成功同时更新延迟、速度与两者有效位。成功率/可用性向成功更新，`ConsecutiveFailures=0`，`CircuitLevel=0`，清空熔断截止时间。
- **探测失败**：可用性向失败更新；连续失败 +1；按阈值打开熔断。
- **真实请求结果**（下载、网关转发）：`ReportSuccess` / `ReportFailure` 走同一套可靠性 EWMA 与熔断逻辑，但不改动延迟/速度测量值。401/404/410 等非镜像故障状态不计为镜像失败。`429/503` 或带 `Retry-After` 的失败立即打开熔断，冷却时长取 `Retry-After` 与上限的较小值。
- **熔断器状态**：`circuitOpenUntil > now` 时镜像不合格。冷却结束后不重置计数，下一次失败按 `CircuitLevel` 指数退避（60s → 120s → 240s … 上限 900s），成功则完全复位。`CircuitLevel` 同时作为连续熔断次数记录。
- **持久化**：状态写入临时文件后 `os.Rename` 原子替换；加载时忽略损坏或未知版本文件；写盘错误通过 `LastStateError()` 暴露，不阻断主流程。

### 3.5 下载 `Engine.Download`

1. 校验目标路径（不能为空/目录）与请求头：拒绝 CRLF/冒号注入与由引擎管理的头（`Host`、`Connection`、`Range`、`Accept-Encoding`、`Content-Length` 等）；`Authorization`/`Cookie`/`Proxy-Authorization` 自动把请求标记为敏感。
2. 通过 `Route` 得到候选（下载场景传入策略、`Fresh`、`Sensitive`），只保留 `Eligible` 并按 `MaxCandidates` 截断。
3. 每个候选最多两轮尝试（连接/读取中断时重试）：
   - 存在 `.part` 且允许续传时发送 `Range: bytes=offset-`；
   - `206` 必须带正确的 `Content-Range` 起点，否则判镜像失败；`200` 表示服务器忽略 Range → 截断重写；`416` 且 `Content-Range: bytes */offset` 说明 `.part` 已完整 → 直接进入收尾；否则删除 `.part` 重来；
   - `401` → `ErrUnauthorized`，`404/410` → `ErrNotFound`，立即终止；其他非 2xx 记录尝试、对镜像故障状态（或带 `Retry-After`）上报失败并切换下一个候选；
   - 强制 `Content-Encoding: gzip/deflate` 时解压写入，并强制从零重来且禁用本轮续传偏移（压缩流字节偏移与解压后文件偏移不可互换）；未知编码视为镜像失败；
   - 流式写入 `.part`，回调进度节流为约 150ms 一次，`Progress.Done` 在收尾阶段发出一次。
4. 收尾 `finalizeDownload`：计算 `.part` 的 SHA-256 与大小；若提供 `ExpectedSHA256` 且不匹配 → 删除 `.part` 并返回 `ErrChecksumMismatch`；否则 `os.Rename` 为最终路径，上报成功到健康系统并填充 `DownloadResult`。
5. 所有候选失败时返回最近错误与完整 `Attempts` 记录。

### 3.6 网关转发

- 自定义分发（不使用 `http.ServeMux`，避免路径清理改变 `/gh/` 语义）。
- 目标解析从 `EscapedPath()` 取原始转义路径，校验 host 属于 GitHub 域名、拒绝 `.`/`..` 段；查询串原样拼接。
- 候选迭代与 `Engine.Route` 结果一致；请求头复制时剔除 `Host`、`Content-Length`、`X-MirrorGate-*` 与 `Connection` 列出的逐跳头；客户端未提供 `Accept-Encoding` 时设为 `identity`。
- 2xx/304：上报成功，复制响应头（剥离逐跳头），写 `X-MirrorGate-Mirror`，`Flush` 后按 64 KiB 缓冲流式复制正文。
- 非 2xx：读取最多 64 KiB+1 字节作为缓冲（超限截断并改写为纯文本）；`IsMirrorFailureStatus` 时上报失败（含 `Retry-After`）。直连的 401/404/410 立即回传；其余情况继续尝试下一个候选。循环结束后回传最后一个错误响应，若没有任何响应则返回 502 JSON 错误。
- 客户端断开（`r.Context()` 取消）时停止尝试/转发。

## 4. 安全设计

- 敏感流量只允许直连或 `AllowSensitive` 镜像；默认目录没有镜像开启该标志。
- 凭据不进入日志；URL 内嵌凭据在 `ParseGitHubURL` 阶段被拒绝。
- 网关默认回环监听、固定 host 白名单、跨源 `Origin` 默认拒绝、方法白名单、请求体上限、错误正文截断。
- 内置目录更新不依赖远端拉取，避免供应链风险；运行时导入的镜像由本地配置控制。
- `insecureTLS`、`allowInsecure` 均为显式 opt-in，并在文档中标注仅用于测试。

## 5. FFI 与 service 层

- `service.Service` 把 `core.Engine` 包装为 JSON 输入/输出：严格解码（`DisallowUnknownFields` + 拒绝尾随数据），错误映射为稳定错误码（`ErrorCode`）。
- C ABI 以 `uint64` 句柄（非指针）标识会话，`sync.Map` 保存；每个调用包裹 panic 恢复；会话互斥锁串行化关闭与调用；所有返回值为 malloc 字符串，需 `mg_free`；`mg_version` 返回静态字符串。
- gomobile 绑定只暴露 `Session` 接口（7 个方法）与 `Version`/`Open`，内部委托 `service.Service`，规避 gomobile 对复杂结构体的限制。

## 6. 测试策略

- `core`：`httptest` 模拟镜像（可控 TTFB、分块延迟、分块大小、HTML 着陆页、错误状态码与 `Retry-After`、强制 gzip、Range/续传/断线/忽略 Range/404/429 限流、URL 中的特殊字符）。
- 通过可注入的 `Engine.now` 与自定义 `httptest` 服务器精确测试 TTL、自动探测去重、熔断退避与半开恢复、状态持久化与损坏容忍。
- `gateway`：真实 `httptest` 上游 + 自定义 `RoundTripper` 拦截直连；覆盖头部处理、失败切换、错误回传、Range/HEAD/POST 重放、请求体上限、Origin/host/path 安全校验、直连 404 权威性与敏感请求隔离。
- `service`：严格 JSON、错误码、导入与配置校验。
- `cmd/mirrorgate`：`run()` 级别的离线 CLI 测试（版本/未知命令、`resolve`/`route --json`/`status --json`、策略优先级、敏感请求无路由、BOM 配置与导入、`mirrors import --save` 不覆盖已有配置镜像、无效目标路径）。
- C 与 C# 示例分别在 w64devkit gcc 和 .NET 8 上对真实构建的 `mirrorgate.dll` 实测运行。
