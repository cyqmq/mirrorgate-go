# 集成指南

本文按平台说明如何嵌入 MirrorGate，并给出 API 与参数速查。所有语言绑定的请求/响应结构都与 Go 结构体同名（JSON 字段大小写见各结构体 tag）。

## 1. Go 直接嵌入

```go
import (
	"context"
	"mirrorgate/core"
	"mirrorgate/gateway"
)

eng, err := core.New(core.Config{
	StateFile: "mirrorgate-state.json", // 空字符串 = 不持久化
	Probe: core.ProbeConfig{
		AutoProbe:        core.Bool(true), // 可省略，默认 true
		TTLSeconds:       600,
		FailureThreshold: 2,
		CooldownSeconds:  60,
	},
})
defer eng.Close()

// 1) 路由并查看候选
decision, err := eng.Route(ctx, "https://github.com/o/r/releases/download/v1/a.zip",
	core.RouteOptions{Strategy: core.StrategyAuto})
// err == ErrNoRoute 时 decision 仍可能非空（Selected == nil，Candidates 含不合格原因）

// 2) 只取 URL
resolved, err := eng.ResolvedURL(ctx, url, core.RouteOptions{})

// 3) 显式探测
report, err := eng.Probe(ctx, core.ProbeOptions{Mode: core.ProbeModeSpeed, Samples: 2})

// 4) 下载（带进度回调；ctx 可取消）
res, err := eng.Download(ctx, url, "a.zip", core.DownloadOptions{
	Strategy:       core.StrategyAuto,
	ExpectedSHA256: "…64位hex…",
	Headers:        map[string]string{"Accept": "application/octet-stream"},
}, func(p core.Progress) { /* p.Downloaded, p.Total, p.SpeedBps, p.MirrorID, p.Done */ })

// 5) 运行时导入 / 健康反馈 / 快照
imp, err := eng.ImportMirrors([]byte("my | https://mirror.example/{url}"), "text")
eng.ReportSuccess("my")
eng.ReportFailure("my", 502, 30*time.Second, "bad gateway")
snap := eng.Snapshot()

// 6) 作为库启动网关
srv, err := gateway.New(gateway.Config{Engine: eng, Listen: "127.0.0.1:8787"})
err = srv.ListenAndServe(ctx) // ctx 取消时优雅关闭
```

要点：

- `ctx` 对 `Probe`、`Route`（包括自动探测）、`Download` 生效；`Download` 取消时保留 `.part` 以便下次续传。
- `core.New` 默认加载内置目录并启用直连、`auto` 策略、全部探测默认值。`Config.Transport` 可注入自定义 `http.RoundTripper`（测试或特殊网络）。
- `RouteDecision.Candidates` 同时包含合格（`Rank>0`）与不合格（`Rank==0`、`Eligible==false`、带 `Reason`）项，便于 UI 展示。
- `ProbeReport.Results` 按质量排序；`Skipped` 项不更新健康度；`Fallback` 表示速度探测回退为延迟探测。

### 常用 JSON 选项

`RouteOptions`：

```json
{"strategy":"auto","fresh":false,"probeMode":"","sensitive":false,"exclude":["ghproxy-net"],"key":""}
```

`ProbeOptions`：

```json
{"mode":"speed","bytes":524288,"timeoutMs":8000,"concurrency":6,"samples":1,"mirrorIds":["gh-proxy"],"url":""}
```

`DownloadOptions`：

```json
{"strategy":"auto","fresh":false,"sensitive":false,"headers":{"Accept":"*/*"},"noResume":false,"expectedSha256":"","maxCandidates":4}
```

未知字段会被拒绝（`invalid config` / `invalid_argument`）。

## 2. C ABI

### 2.1 构建与链接

```powershell
# Windows（需要 gcc；本环境：w64devkit）
$env:Path = 'C:\Users\Administrator\.toolchains\w64devkit\w64devkit\bin;' + $env:Path
.\scripts\build-native.ps1
# 产物 dist\windows-amd64\mirrorgate.dll / mirrorgate.h / mirrorgate.exe
```

```bash
# Linux（gcc）
./scripts/build-native.ps1   # 或 pwsh 不存在时手动：
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o dist/linux-amd64/libmirrorgate.so ./ffi/c
cp ffi/c/mirrorgate.h dist/linux-amd64/
```

C 调用方包含 `mirrorgate.h`，链接时直接给出动态库（Windows 下 MinGW 可直接链接 `.dll`，MSVC 需生成导入库或 `LoadLibrary` + `GetProcAddress`）：

```bash
gcc demo.c -I../../ffi/c ../../dist/windows-amd64/mirrorgate.dll -o demo.exe
gcc demo.c -I../../ffi/c -L../../dist/linux-x64 -lmirrorgate -Wl,-rpath,'$ORIGIN' -o demo
```

### 2.2 调用约定

- 调用约定 `cdecl`，参数为 UTF-8 NUL 结尾字符串（`options_json` 可为 `NULL` 或 `""`）。
- 句柄是 `uint64_t` 数值，不是指针。`mg_close` 之后句柄立即失效；对未知/已关闭句柄的调用返回 `invalid_handle` 信封而不是崩溃。
- 每个返回值都是 `malloc` 分配的字符串，**必须** `mg_free()`（`mg_version()` 返回静态字符串除外）。
- 所有入参在进入 Go 前被复制，调用返回后即可释放。
- 线程安全：同一句柄可被多个线程并发调用；内部互斥锁保证关闭不会与进行中的调用竞争。
- **阻塞/取消**：所有调用使用 `context.Background()`，探测、路由（触发自动探测时）和下载都会阻塞直到完成，且不能从外部取消。请勿在 UI 线程调用；如需取消，可在宿主侧丢弃结果或按需修改 `ffi/c/main.go` 注入上下文。
- 错误信封示例：

```json
{"ok":false,"error":{"code":"no_route","message":"no eligible route"}}
```

| `code` | 含义 |
| --- | --- |
| `invalid_argument` | URL/配置/选项/镜像定义非法 |
| `invalid_handle` | 句柄未知、已关闭或为 0 |
| `no_route` | 无合格候选（例如敏感请求且直连被禁用） |
| `not_found` / `unauthorized` | 下载时上游返回 404/410 或 401 |
| `checksum_mismatch` | SHA-256 校验失败（`.part` 已删除） |
| `canceled` / `timeout` | 上下文取消或超时 |
| `internal` / `panic` | 其他错误或原生调用内 panic |

### 2.3 信封中的 `data`

- `mg_open` → `{"handle":1,"version":"1.0.0"}`
- `mg_close` → `{"closed":true}`
- `mg_status` → `Snapshot`
- `mg_probe` → `ProbeReport`
- `mg_route` → `RouteDecision`
- `mg_resolve` → JSON 字符串（选中 URL）
- `mg_download` → `DownloadResult`（失败时 `error` 优先，`data` 不含部分结果；`Attempts` 可通过 Go API 或 CLI 查看）
- `mg_import_mirrors` → `ImportResult`

### 2.4 C#（.NET）

可运行示例位于 `examples/csharp/`：

```powershell
cd examples\csharp
dotnet run -c Release                         # 离线演示：路由 + 敏感请求 + 状态
dotnet run -c Release -- probe latency       # 真实探测
dotnet run -c Release -- resolve https://github.com/octocat/Hello-World/raw/master/README
dotnet run -c Release -- download https://github.com/... out.zip
```

关键约定（`MirrorGateNative.cs` 已封装）：

```csharp
[DllImport("mirrorgate", CallingConvention = CallingConvention.Cdecl, EntryPoint = "mg_route")]
private static extern IntPtr NativeRoute(
    ulong handle,
    [MarshalAs(UnmanagedType.LPUTF8Str)] string targetUrl,
    [MarshalAs(UnmanagedType.LPUTF8Str)] string? optionsJson);

var ptr = NativeRoute(handle, url, "{\"strategy\":\"auto\"}");
try {
    var json = Marshal.PtrToStringUTF8(ptr); // UTF-8 读取返回值
    // 解析 {"ok":true,"data":...} 或 {"ok":false,"error":{...}}
} finally {
    NativeFree(ptr); // mg_free
}
```

- 字符串参数必须标注 `[MarshalAs(UnmanagedType.LPUTF8Str)]`（不要依赖 `CharSet.Ansi`，在中文 Windows 上会按 ANSI 代码页编码导致非 ASCII 路径/URL 损坏）。
- 返回值用 `Marshal.PtrToStringUTF8` 读取，再 `mg_free`。
- 原生 DLL 需位于输出目录或 `PATH`；示例支持环境变量 `MIRRORGATE_DLL` 指定完整路径。
- 目标框架 `net8.0`，不依赖任何 NuGet 包。

## 3. Android（gomobile AAR）

构建：

```powershell
# 一次性准备
go install golang.org/x/mobile/cmd/gomobile@latest
go install golang.org/x/mobile/cmd/gobind@latest

# 需要 Android SDK 与 NDK（接口 24+；已在 NDK 27.2.12479018 上构建通过）
.\scripts\build-mobile.ps1 -AndroidSdk 'C:\Android\sdk'
# 或 bash：scripts/build-mobile.sh
# 产物：dist/android/mirrorgate.aar（含 sources jar）
```

`ffi/mobile` 是一个独立的 Go 模块（`ffi/mobile/go.mod`，通过 `replace mirrorgate => ../..` 引用根模块），这样根模块保持零第三方依赖；构建移动端绑定需要 Go 1.26+（`golang.org/x/mobile` 的要求），脚本会自动切到该目录。等价命令是：

```bash
cd ffi/mobile
gomobile bind -target=android -androidapi 24 -javapkg=com -ldflags="-s -w" \
  -o ../../dist/android/mirrorgate.aar .
```

> gomobile 会在 `-javapkg` 后再附加 Go 包名（`mirrorgate`），所以必须写 `-javapkg=com`，才会得到 `com.mirrorgate.Mirrorgate` / `com.mirrorgate.Session`；写 `-javapkg=com.mirrorgate` 会得到 `com.mirrorgate.mirrorgate`。

当前仓库中 `dist/android/mirrorgate.aar` 已实际构建（约 13.4 MB，`arm64-v8a`、`armeabi-v7a`、`x86`、`x86_64`，minSdk 24）。生成类的签名用 `javap` 核对如下：

```java
public abstract class com.mirrorgate.Mirrorgate {
  public static native com.mirrorgate.Session open(java.lang.String) throws java.lang.Exception;
  public static native java.lang.String version();
}
public interface com.mirrorgate.Session {
  public abstract void close() throws java.lang.Exception;
  public abstract java.lang.String download(java.lang.String, java.lang.String, java.lang.String) throws java.lang.Exception;
  public abstract java.lang.String importMirrors(java.lang.String, java.lang.String) throws java.lang.Exception;
  public abstract java.lang.String probe(java.lang.String) throws java.lang.Exception;
  public abstract java.lang.String resolve(java.lang.String, java.lang.String) throws java.lang.Exception;
  public abstract java.lang.String route(java.lang.String, java.lang.String) throws java.lang.Exception;
  public abstract java.lang.String status() throws java.lang.Exception;
}
```

未在 Android 真机/模拟器上运行业务流程（本环境无模拟器）；JNI 库与 JSON 边界和已实测的 C ABI/service 层共用同一 `service.Service` 实现。

集成到 Android 工程：

```kotlin
// app/build.gradle.kts
dependencies {
    implementation(files("libs/mirrorgate.aar"))
}
```

生成的 Java API（包名 `com.mirrorgate`）：

| 类/方法 | 说明 |
| --- | --- |
| `Mirrorgate.version(): String` | 版本号 |
| `Mirrorgate.open(configJson: String?): Session` | 创建会话；空串/NULL 用默认配置，失败抛异常 |
| `Session.status(): String` | 状态快照 JSON |
| `Session.probe(optionsJson: String?): String` | 探测报告 JSON |
| `Session.route(url: String, optionsJson: String?): String` | 路由决策 JSON |
| `Session.resolve(url: String, optionsJson: String?): String` | 选中 URL |
| `Session.download(url: String, dest: String, optionsJson: String?): String` | 下载结果 JSON（阻塞） |
| `Session.importMirrors(spec: String, format: String?): String` | 导入结果 JSON |
| `Session.close()` | 释放会话 |

使用建议：

- 在 `Dispatchers.IO` 或独立线程调用 `resolve`（首次可能自动探测，耗时数秒）、`probe`、`download`；
- `configJson` 中把 `stateFile` 指到应用私有目录（如 `filesDir/mirrorgate-state.json`）以跨启动复用健康数据；
- 应用需有 `INTERNET` 权限；Android 9+ 默认允许 HTTPS 出站，无需额外配置；
- gomobile 绑定没有进度回调/取消；如需进度可在 Kotlin 侧结合网关（本地 `serve` 不适合移动端）或直接基于 `core` 自行封装（需 gomobile 支持的自定义回调接口）；
- 完整 Kotlin 示例：`examples/android/MirrorGateSample.kt`。

## 4. iOS（XCFramework）

在 macOS + Xcode 环境执行 `scripts/build-mobile.sh --ios`（或 `.\scripts\build-mobile.ps1 -Ios`），得到 `dist/ios/Mirrorgate.xcframework`。gomobile 的 iOS 导出遵循 `Mirrorgate` 前缀约定（包级函数如 `MirrorgateVersion()`、`MirrorgateOpen(...)`，`Session` 接口导出为 Objective-C 协议/包装类型），方法与上表的 `Session` 一一对应；Swift 中同样应在后台队列调用网络相关方法。以实际生成的头文件为准。

iOS 产物未在本仓库构建（当前开发环境为 Windows，无 Xcode/macOS）；`ffi/mobile` 只依赖纯 Go 包，无 cgo，源码与脚本可直接交给 macOS 构建机使用。

## 5. 本地网关集成

启动：

```powershell
mirrorgate serve --listen 127.0.0.1:8787
mirrorgate --config config.json serve --listen 127.0.0.1:8787 --allow-origin https://app.example
```

### 5.1 管理 API 速查

| 请求 | 成功响应 | 说明 |
| --- | --- | --- |
| `GET /healthz` | `{"status":"ok","service":"mirrorgate","version":"1.0.0"}` | 存活检查 |
| `GET /` | 服务信息与端点列表 | |
| `GET /api/status` | `Snapshot` | 探测配置 + 全部镜像健康 |
| `GET /api/mirrors` | `{directEnabled, mirrors, generatedAt}` | `mirrors` 即 `Snapshot.Mirrors` |
| `GET /api/route?url=…` | `RouteDecision` | 无合格候选时仍返回 200 + 决策（`selected` 缺省） |
| `GET /api/resolve?url=…` | `{url, mirrorId, mirrorName, direct, strategy, effectiveStrategy, kind, score, why}` | 无合格候选返回 502 |
| `POST /api/probe` | `ProbeReport` | 请求体为 `ProbeOptions` JSON 或空；也可用 `?mode=latency` |
| `GET/HEAD/POST /gh/<host>/<path>[?query]` | 上游响应（附 `X-MirrorGate-Mirror`） | 仅 GitHub host |

路由类查询参数：`url`（必填，完整 GitHub URL）、`strategy`、`probeMode`、`fresh=true|false`、`sensitive=true|false`、`exclude=id1,id2`、`key`。参数非法返回 400；`url` 可以是任意 `http(s)` 地址（非 GitHub 会原样返回）。

错误统一为 `{"error":"..."}` JSON，并带合适状态码（400/403/404/405/409…）：跨源被拒 403、超限 413、无路由 502。

### 5.2 反向代理

- 目标路径写法：`/gh/github.com/<owner>/<repo>/...`（也支持 `raw.githubusercontent.com`、`gist.github.com`、`codeload.github.com`、`api.github.com` 等 GitHub 域名，但镜像通常不支持后两者，会落到直连）。
- 查询串原样保留，路径转义原样保留。
- `Range`、`If-None-Match` 等条件头原样转发；响应中的 `Content-Range`、`ETag`、`Accept-Ranges` 等原样返回（逐跳头除外）。
- 请求头 `X-MirrorGate-Strategy: speed|latency|priority|…` 可覆盖本次策略；所有 `X-MirrorGate-*` 头不会发往上游。
- 携带 `Authorization` 或 `Cookie` 的请求自动只走直连或 `allowSensitive` 镜像；若直连被禁用且无允许的镜像，返回 502 且不向任何镜像发送请求。
- `git` 使用示例：

```bash
git config --global url."http://127.0.0.1:8787/gh/github.com/".insteadOf "https://github.com/"
git clone https://github.com/git/git.git   # 实际走网关
```

（`git-upload-pack` 为 POST，网关会缓冲并重放到候选镜像；`git-receive-pack` 的推送同样支持 POST 转发，但请自行确认镜像是否支持推送。）

### 5.3 其他语言

- Python（标准库）：`examples/python/mirrorgate_gateway.py`。
- Node/Java/curl：直接调用 `/gh/...` 或 `/api/resolve` 即可；下载时读取响应头 `X-MirrorGate-Mirror` 可记录实际镜像。
- 若应用与网关同机，优先通过 HTTP 网关共享同一份健康状态；若不想多一个进程，使用进程内 Go 库或原生库。

## 6. 从旧脚本迁移

仓库根目录的 `github_mirror_download.py` 是最初的镜像测速下载脚本。迁移到 MirrorGate 后：

- 镜像清单集中在 `core/catalog/mirrors.json` 或用 `mirrorgate mirrors import` 导入；
- 测速、健康记忆、失败切换、断点续传由引擎完成，无需自行维护表格；
- 下载命令：`mirrorgate download -o out.bin <github-url>`；脚本调用可用 `resolve` 只取 URL。

## 7. 故障排查

| 现象 | 排查 |
| --- | --- |
| 首次 `route` 很慢 | 正在自动探测所有镜像；调小 `probe.timeoutMs`、设置 `autoProbe:false`，或先运行一次 `probe` 复用状态文件 |
| 所有镜像 `FAIL`，只剩直连 | 查看 `status` 的 `lastError`；确认本机 DNS/代理；用 `mirrors import` 添加可用镜像 |
| `probe` 报 `unexpected content` | 镜像未返回真实文件（着陆页/拦截页/错误页）；属于预期的保护行为 |
| 镜像一直 `circuit open` | 等待冷却结束（`status` 中的熔断截止时间）或运行 `probe`/成功后自动恢复；`--no-state` 可忽略历史状态 |
| 网关返回 403 | 浏览器跨源请求被拒；用 `--allow-origin` 显式放行，或改用原生客户端/curl |
| 网关返回 400 `not an allowed GitHub host` | 仅允许 GitHub 域名，避免开放代理；非 GitHub 资源请直连 |
| C# 报 `DllNotFoundException` | 确认 `mirrorgate.dll` 在输出目录或 `PATH`，或设置 `MIRRORGATE_DLL`；x64 进程需 x64 DLL |
| 中文路径/参数乱码 | 确认字符串按 UTF-8 传递：C 侧直接 UTF-8，C# 用 `LPUTF8Str`，Java/Kotlin 用 `StandardCharsets.UTF_8` 写临时文件/参数 |
| 下载 `.part` 残留 | 下载被取消或全部候选失败时预期保留；下次同目标自动续传，`--no-resume` 可忽略并重下 |
