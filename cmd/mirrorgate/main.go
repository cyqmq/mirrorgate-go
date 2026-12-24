// Command mirrorgate is the command-line interface for MirrorGate.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"mirrorgate/core"
	"mirrorgate/gateway"
)

const usageText = `MirrorGate - GitHub 镜像聚合与智能路由

用法:
  mirrorgate [全局选项] <命令> [命令选项]

全局选项:
  --config FILE       JSON 配置文件 (core.Config 结构)
  --state FILE        健康状态持久化文件 (默认: 用户缓存目录/mirrorgate/state.json)
  --no-state          不读写健康状态文件
  --strategy NAME     覆盖默认路由策略 (auto, latency, speed, balanced,
                      reliability, priority, round_robin, sticky, direct_only)
  --auto-probe=BOOL   是否在评分路由前自动探测 (默认 true)

命令:
  probe       探测镜像延迟/下载速度并更新健康状态
  route       为 GitHub URL 选择最佳镜像并输出完整决策
  resolve     为 GitHub URL 输出最佳镜像 URL (适合脚本)
  download    通过最佳镜像下载文件，支持失败切换、断点续传与 SHA-256 校验
  status      查看镜像列表、健康状态与熔断器状态
  mirrors     管理镜像定义 (list | import)
  serve       启动本地 HTTP 网关
  version     显示版本

示例:
  mirrorgate probe --mode speed
  mirrorgate resolve https://github.com/git/git/archive/refs/tags/v2.43.0.zip
  mirrorgate download https://github.com/owner/repo/releases/download/v1/app.zip -o app.zip
  mirrorgate serve --listen 127.0.0.1:8787
运行 "mirrorgate <命令> -h" 查看命令选项。
`

type globals struct {
	configFile string
	stateFile  string
	noState    bool
	strategy   string
	autoProbe  bool
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mirrorgate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	g := globals{}
	fs.StringVar(&g.configFile, "config", "", "JSON config file")
	fs.StringVar(&g.stateFile, "state", "", "state file")
	fs.BoolVar(&g.noState, "no-state", false, "disable state persistence")
	fs.StringVar(&g.strategy, "strategy", "", "override default strategy")
	fs.BoolVar(&g.autoProbe, "auto-probe", true, "auto probe before scoring")
	fs.Usage = func() { fmt.Fprint(stderr, usageText) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}
	cmd, cmdArgs := rest[0], rest[1:]

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "mirrorgate %s\n", core.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "probe":
		return cmdProbe(ctx, g, cmdArgs, stdout, stderr)
	case "route":
		return cmdRoute(ctx, g, cmdArgs, stdout, stderr, false)
	case "resolve":
		return cmdRoute(ctx, g, cmdArgs, stdout, stderr, true)
	case "download":
		return cmdDownload(ctx, g, cmdArgs, stdout, stderr)
	case "status":
		return cmdStatus(g, cmdArgs, stdout, stderr)
	case "mirrors":
		return cmdMirrors(g, cmdArgs, stdout, stderr)
	case "serve":
		return cmdServe(ctx, g, cmdArgs, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知命令 %q\n\n%s", cmd, usageText)
		return 2
	}
}

// openEngine loads the config file, applies global overrides and builds an Engine.
func openEngine(g globals) (*core.Engine, *core.Config, error) {
	cfg := core.Config{}
	if g.configFile != "" {
		raw, err := os.ReadFile(g.configFile)
		if err != nil {
			return nil, nil, fmt.Errorf("读取配置文件: %w", err)
		}
		// Editors and Windows PowerShell 5.1 commonly save JSON with a UTF-8 BOM.
		text := strings.TrimPrefix(string(raw), "\ufeff")
		dec := json.NewDecoder(strings.NewReader(text))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return nil, nil, fmt.Errorf("解析配置文件 %s: %w", g.configFile, err)
		}
	}
	if g.noState {
		cfg.StateFile = ""
	} else if g.stateFile != "" {
		cfg.StateFile = g.stateFile
	} else if cfg.StateFile == "" && g.configFile == "" {
		if dir, err := os.UserCacheDir(); err == nil && dir != "" {
			cfg.StateFile = filepath.Join(dir, "mirrorgate", "state.json")
		}
	}
	if g.strategy != "" {
		cfg.DefaultStrategy = g.strategy
	}
	auto := g.autoProbe
	cfg.Probe.AutoProbe = &auto
	eng, err := core.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	return eng, &cfg, nil
}

func fatal(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "错误: %v\n", err)
	return 1
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func parseBoolFlag(name, val string) (bool, error) {
	b, err := strconv.ParseBool(val)
	if err != nil {
		return false, fmt.Errorf("--%s 需要布尔值 (true/false)，得到 %q", name, val)
	}
	return b, nil
}

func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// probe
// ---------------------------------------------------------------------------

func cmdProbe(ctx context.Context, g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mode := fs.String("mode", "", "探测模式: latency | speed (默认取配置)")
	ids := fs.String("ids", "", "仅探测指定镜像 ID，逗号分隔 (含 direct)")
	probeURL := fs.String("url", "", "自定义探测 URL (覆盖默认探测目标)")
	bytesN := fs.Int64("bytes", 0, "speed 模式采样字节数")
	timeoutMS := fs.Int("timeout", 0, "单次采样超时 (毫秒)")
	samples := fs.Int("samples", 0, "每个镜像采样次数")
	conc := fs.Int("concurrency", 0, "并发探测数")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()

	opts := core.ProbeOptions{
		Mode: *mode, Bytes: *bytesN, TimeoutMS: *timeoutMS, Samples: *samples,
		Concurrency: *conc, MirrorIDs: splitCSV(*ids), URL: *probeURL,
	}
	report, err := eng.Probe(ctx, opts)
	if err != nil {
		return fatal(stderr, err)
	}
	if *asJSON {
		if err := printJSON(stdout, report); err != nil {
			return fatal(stderr, err)
		}
		return 0
	}
	fmt.Fprintf(stdout, "探测模式: %s\n探测目标: %s\n", report.Mode, report.ProbeURL)
	fmt.Fprintf(stdout, "可用镜像: %d/%d    总耗时: %.0f ms    最佳: %s\n\n", report.OKCount, report.Total, report.DurationMS, orDash(report.Best))
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "#\t镜像\t模式\t状态\t延迟(ms)\t速度\t样本\t说明")
	for i, r := range report.Results {
		status := "OK"
		note := ""
		switch {
		case r.Skipped:
			status = "SKIP"
			note = r.Error
		case !r.OK:
			status = "FAIL"
			note = r.Error
		case r.Fallback:
			note = "该镜像不支持下载加速，已回退为延迟探测"
		}
		speed := "-"
		if r.SpeedBps > 0 {
			speed = core.FormatBps(r.SpeedBps)
		}
		lat := "-"
		if r.LatencyMS > 0 {
			lat = fmt.Sprintf("%.1f", r.LatencyMS)
		}
		modeShown := r.Mode
		if r.Fallback {
			modeShown = r.Mode + "(回退)"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", i+1, r.MirrorID, modeShown, status, lat, speed, r.Samples, note)
	}
	_ = tw.Flush()
	if err := eng.LastStateError(); err != nil {
		fmt.Fprintf(stderr, "警告: 保存状态失败: %v\n", err)
	}
	return 0
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ---------------------------------------------------------------------------
// route / resolve
// ---------------------------------------------------------------------------

type multiString []string

func (m *multiString) String() string     { return strings.Join(*m, ",") }
func (m *multiString) Set(v string) error { *m = append(*m, v); return nil }

func cmdRoute(ctx context.Context, g globals, args []string, stdout, stderr io.Writer, resolveOnly bool) int {
	name := "route"
	if resolveOnly {
		name = "resolve"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	strategy := fs.String("strategy", "", "路由策略 (默认取配置，通常为 auto)")
	fresh := fs.Bool("fresh", false, "路由前强制重新探测")
	probeMode := fs.String("probe-mode", "", "fresh 探测使用的模式: latency | speed")
	asJSON := fs.Bool("json", false, "输出 JSON")
	sensitive := fs.Bool("sensitive", false, "标记为敏感请求 (仅直连或显式允许的镜像)")
	key := fs.String("key", "", "sticky 策略的哈希键")
	var excludes multiString
	fs.Var(&excludes, "exclude", "排除镜像 ID，可重复或逗号分隔")
	quiet := fs.Bool("q", false, "resolve 时仅输出 URL (默认行为)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	targets := fs.Args()
	if len(targets) == 0 {
		fmt.Fprintf(stderr, "用法: mirrorgate %s [选项] <URL>...\n", name)
		return 2
	}
	_ = quiet
	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()

	var exclude []string
	for _, e := range excludes {
		exclude = append(exclude, splitCSV(e)...)
	}
	opts := core.RouteOptions{
		Strategy: *strategy, Fresh: *fresh, ProbeMode: *probeMode,
		Sensitive: *sensitive, Exclude: exclude, Key: *key,
	}
	exit := 0
	for i, target := range targets {
		decision, rerr := eng.Route(ctx, target, opts)
		if rerr != nil {
			if *asJSON && !resolveOnly {
				if decision != nil {
					_ = printJSON(stdout, map[string]any{"error": rerr.Error(), "decision": decision})
				} else {
					_ = printJSON(stdout, map[string]any{"error": rerr.Error()})
				}
			}
			fmt.Fprintf(stderr, "错误: %s\n", rerr)
			exit = 1
			continue
		}
		if resolveOnly {
			if *asJSON {
				if err := printJSON(stdout, map[string]any{
					"input": decision.Input, "url": decision.Selected.URL,
					"mirrorId": decision.Selected.MirrorID, "mirrorName": decision.Selected.MirrorName,
					"direct": decision.Selected.Direct, "strategy": decision.Strategy,
					"effectiveStrategy": decision.EffectiveStrategy, "kind": decision.Kind,
					"why": decision.Why,
				}); err != nil {
					return fatal(stderr, err)
				}
			} else {
				fmt.Fprintln(stdout, decision.Selected.URL)
			}
			continue
		}
		if *asJSON {
			if err := printJSON(stdout, decision); err != nil {
				return fatal(stderr, err)
			}
			continue
		}
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		printDecision(stdout, decision)
	}
	if err := eng.LastStateError(); err != nil {
		fmt.Fprintf(stderr, "警告: 保存状态失败: %v\n", err)
	}
	return exit
}

func printDecision(w io.Writer, d *core.RouteDecision) {
	sel := d.Selected
	fmt.Fprintf(w, "输入:       %s\n", d.Input)
	fmt.Fprintf(w, "类型:       %s\n", d.Kind)
	fmt.Fprintf(w, "策略:       %s -> %s\n", d.Strategy, d.EffectiveStrategy)
	if d.Probed {
		fmt.Fprintf(w, "本次探测:   是 (%s)\n", d.ProbeMode)
	} else {
		fmt.Fprintf(w, "本次探测:   否\n")
	}
	fmt.Fprintf(w, "选中镜像:   %s (%s)\n", sel.MirrorName, orDash(sel.MirrorID))
	fmt.Fprintf(w, "目标地址:   %s\n", sel.URL)
	if d.Why != "" {
		fmt.Fprintf(w, "选择原因:   %s\n", d.Why)
	}
	fmt.Fprintln(w, "\n候选列表:")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "排名\t镜像\t可用\t分数\t延迟(ms)\t速度\t可靠性\t说明")
	for _, c := range d.Candidates {
		rank := "-"
		if c.Rank > 0 {
			rank = strconv.Itoa(c.Rank)
		}
		elig := "是"
		if !c.Eligible {
			elig = "否"
		}
		lat := "-"
		if c.LatencyMS > 0 {
			lat = fmt.Sprintf("%.1f", c.LatencyMS)
		}
		speed := "-"
		if c.SpeedBps > 0 {
			speed = core.FormatBps(c.SpeedBps)
		}
		rel := "-"
		if !c.Unprobed {
			rel = fmt.Sprintf("%.0f%%", c.Reliability*100)
		}
		reason := c.Reason
		if c.Unprobed && reason == "" {
			reason = "尚未探测"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%.4f\t%s\t%s\t%s\t%s\n", rank, c.MirrorID, elig, c.Score, lat, speed, rel, reason)
	}
	_ = tw.Flush()
}

// ---------------------------------------------------------------------------
// download
// ---------------------------------------------------------------------------

func cmdDownload(ctx context.Context, g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("download", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("o", "", "输出文件路径 (默认取 URL 中的文件名)")
	outLong := fs.String("out", "", "输出文件路径 (同 -o)")
	asJSON := fs.Bool("json", false, "输出 JSON")
	sha := fs.String("sha256", "", "期望的 SHA-256 十六进制校验值")
	noResume := fs.Bool("no-resume", false, "禁用 .part 断点续传")
	strategy := fs.String("strategy", "", "路由策略")
	fresh := fs.Bool("fresh", false, "下载前强制探测")
	sensitive := fs.Bool("sensitive", false, "标记为敏感请求")
	retries := fs.Int("max-candidates", 0, "最多尝试的候选镜像数 (0 = 全部)")
	quiet := fs.Bool("quiet", false, "不显示进度")
	var headers multiString
	fs.Var(&headers, "header", "附加请求头 'Name: Value'，可重复 (Authorization/Cookie 自动视为敏感)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "用法: mirrorgate download [选项] <URL>")
		return 2
	}
	target := fs.Arg(0)
	dest := *out
	if dest == "" {
		dest = *outLong
	}
	if dest == "" {
		dest = suggestFilename(target)
	}
	hdrMap := map[string]string{}
	for _, h := range headers {
		for _, one := range strings.Split(h, "\n") {
			k, v, ok := strings.Cut(one, ":")
			if !ok || strings.TrimSpace(k) == "" {
				return fatal(stderr, fmt.Errorf("无效请求头 %q，应为 'Name: Value'", one))
			}
			hdrMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()

	opts := core.DownloadOptions{
		Strategy: *strategy, Fresh: *fresh, Sensitive: *sensitive, Headers: hdrMap,
		NoResume: *noResume, ExpectedSHA256: *sha, MaxCandidates: *retries,
	}
	showProgress := !*asJSON && !*quiet
	var lastLine int
	progress := func(p core.Progress) {
		if !showProgress {
			return
		}
		line := formatProgress(p)
		fmt.Fprintf(stdout, "\r%s", line)
		if len(line) < lastLine {
			fmt.Fprintf(stdout, "%s", strings.Repeat(" ", lastLine-len(line)))
		}
		lastLine = len(line)
	}
	result, derr := eng.Download(ctx, target, dest, opts, progress)
	if showProgress && lastLine > 0 {
		fmt.Fprintln(stdout)
	}
	if *asJSON {
		if result != nil {
			_ = printJSON(stdout, map[string]any{"ok": derr == nil, "result": result, "error": errString(derr)})
		} else {
			_ = printJSON(stdout, map[string]any{"ok": false, "error": errString(derr)})
		}
	}
	if derr != nil {
		if result != nil && len(result.Attempts) > 0 && !*asJSON {
			fmt.Fprintln(stdout, "尝试记录:")
			for _, a := range result.Attempts {
				status := "失败"
				if a.OK {
					status = "成功"
				}
				fmt.Fprintf(stdout, "  #%d %-18s %-4s HTTP %d  写入 %d 字节  %.0f ms  %s\n",
					a.Attempt, a.MirrorID, status, a.StatusCode, a.BytesWritten, a.ElapsedMS, a.Error)
			}
		}
		return fatal(stderr, derr)
	}
	if !*asJSON {
		fmt.Fprintf(stdout, "下载完成: %s\n", result.Dest)
		fmt.Fprintf(stdout, "来源镜像: %s (%s)\n", result.MirrorName, orDash(result.MirrorID))
		fmt.Fprintf(stdout, "文件大小: %d 字节  耗时: %.0f ms  平均速度: %s\n",
			result.Bytes, result.ElapsedMS, core.FormatBps(float64(result.Bytes)/(result.ElapsedMS/1000+1e-9)))
		fmt.Fprintf(stdout, "SHA-256:  %s\n", result.SHA256)
		if result.ResumedFrom > 0 {
			fmt.Fprintf(stdout, "断点续传: 从 %d 字节处继续\n", result.ResumedFrom)
		}
		if n := len(result.Attempts); n > 1 {
			fmt.Fprintf(stdout, "尝试次数: %d\n", n)
		}
	}
	return 0
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func formatProgress(p core.Progress) string {
	if p.Total > 0 {
		done := fmt.Sprintf("%s/%s (%.0f%%)", formatSize(p.Downloaded), formatSize(p.Total), p.Percent)
		if p.Done {
			return fmt.Sprintf("完成 %s", done)
		}
		return fmt.Sprintf("%s  %s  via %s", done, core.FormatBps(p.SpeedBps), p.MirrorID)
	}
	if p.Done {
		return fmt.Sprintf("完成 %s", formatSize(p.Downloaded))
	}
	return fmt.Sprintf("%s  %s  via %s", formatSize(p.Downloaded), core.FormatBps(p.SpeedBps), p.MirrorID)
}

func formatSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func suggestFilename(raw string) string {
	u := raw
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	u = strings.TrimRight(u, "/")
	name := u
	if i := strings.LastIndexAny(u, "/\\"); i >= 0 {
		name = u[i+1:]
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `:*?"<>|`) {
		return "download.bin"
	}
	return name
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

func cmdStatus(g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()
	snap := eng.Snapshot()
	if *asJSON {
		if err := printJSON(stdout, snap); err != nil {
			return fatal(stderr, err)
		}
		return 0
	}
	p := snap.Probe
	fmt.Fprintf(stdout, "MirrorGate %s\n", snap.Version)
	fmt.Fprintf(stdout, "默认策略: %s    直连参与: %v    镜像: %d (启用 %d)\n", snap.DefaultStrategy, snap.DirectEnabled, snap.MirrorCount, snap.EnabledCount)
	fmt.Fprintf(stdout, "探测: 模式=%s 采样=%d 超时=%dms TTL=%ds 熔断阈值=%d 冷却=%ds(上限 %ds) 自动探测=%v\n",
		p.Mode, p.Samples, p.TimeoutMS, p.TTLSeconds, p.FailureThreshold, p.CooldownSeconds, p.MaxCooldownSeconds, p.AutoProbe)
	fmt.Fprintln(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "镜像\t启用\t状态\t延迟(ms)\t速度\t可靠性\t连续失败\t熔断至\t最后错误")
	for _, m := range snap.Mirrors {
		enabled := "否"
		if m.Enabled {
			enabled = "是"
		}
		lat, speed, rel, cf, openUntil, lastErr := "-", "-", "-", "0", "-", ""
		if m.Health != nil {
			h := m.Health
			if h.LatencyMS > 0 && h.LatencyValid {
				lat = fmt.Sprintf("%.1f", h.LatencyMS)
			}
			if h.SpeedBps > 0 && h.SpeedValid {
				speed = core.FormatBps(h.SpeedBps)
			}
			if h.Probes > 0 {
				rel = fmt.Sprintf("%.0f%%", h.Reliability*100)
				cf = strconv.Itoa(h.ConsecutiveFailures)
			}
			if !h.CircuitOpenUntil.IsZero() && h.CircuitOpenUntil.After(time.Now()) {
				openUntil = h.CircuitOpenUntil.Local().Format("15:04:05")
			}
			lastErr = h.LastError
		}
		if len(lastErr) > 48 {
			lastErr = lastErr[:48] + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, enabled, m.State, lat, speed, rel, cf, openUntil, lastErr)
	}
	_ = tw.Flush()
	return 0
}

// ---------------------------------------------------------------------------
// mirrors
// ---------------------------------------------------------------------------

func cmdMirrors(g globals, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		return cmdMirrorsList(g, args[1:], stdout, stderr)
	case "import":
		return cmdMirrorsImport(g, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知 mirrors 子命令 %q，可用: list, import\n", args[0])
		return 2
	}
}

func cmdMirrorsList(g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mirrors list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()
	if *asJSON {
		if err := printJSON(stdout, eng.Mirrors()); err != nil {
			return fatal(stderr, err)
		}
		return 0
	}
	ver, updated := core.CatalogInfo()
	fmt.Fprintf(stdout, "内置目录版本: v%d (%s)\n\n", ver, updated)
	for _, m := range eng.Mirrors() {
		flags := []string{}
		if m.Disabled {
			flags = append(flags, "disabled")
		}
		if m.AllowSensitive {
			flags = append(flags, "allowSensitive")
		}
		fmt.Fprintf(stdout, "%s  %s  priority=%d weight=%.2f%s\n", m.ID, m.Name, m.Priority, m.Weight, formatFlags(flags))
		if m.Homepage != "" {
			fmt.Fprintf(stdout, "    主页: %s\n", m.Homepage)
		}
		for _, r := range m.Routes {
			fmt.Fprintf(stdout, "    路由 [%s] -> %s\n", strings.Join(r.Kinds, ","), r.Template)
		}
	}
	return 0
}

func formatFlags(flags []string) string {
	if len(flags) == 0 {
		return ""
	}
	return "  [" + strings.Join(flags, ", ") + "]"
}

func cmdMirrorsImport(g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mirrors import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "auto", "输入格式: auto | text | json")
	save := fs.String("save", "", "将导入结果合并写回该 JSON 配置文件 (默认: 全局 --config)")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "用法: mirrorgate mirrors import [--format auto|text|json] [--save config.json] <FILE|->")
		return 2
	}
	var raw []byte
	var err error
	if fs.Arg(0) == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(fs.Arg(0))
	}
	if err != nil {
		return fatal(stderr, fmt.Errorf("读取导入文件: %w", err))
	}
	// Build the engine (validates the loaded config) and merge in memory.
	eng, cfg, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()
	res, ierr := eng.ImportMirrors(raw, *format)
	if ierr != nil {
		return fatal(stderr, ierr)
	}
	out := map[string]any{"result": res}
	// Also normalize imported mirrors separately so they can be persisted without
	// copying the built-in catalog into the user config.
	saveTo := *save
	if saveTo == "" && g.configFile != "" {
		saveTo = g.configFile
	}
	if saveTo != "" {
		tmp := cfg
		tmp.StateFile = ""
		tmp.Transport = nil
		reg, rerr := core.NewRegistry(cfg.AllowInsecure, true, nil)
		if rerr == nil {
			if _, rerr = reg.Import(raw, *format); rerr == nil {
				// Persist only entries the engine actually accepted. IDs already
				// present in the config or the built-in catalog were skipped above
				// and must not overwrite the existing config entry.
				added := make(map[string]bool, len(res.Added))
				for _, id := range res.Added {
					added[id] = true
				}
				var imported []core.Mirror
				for _, m := range reg.List() {
					if added[m.ID] {
						imported = append(imported, m)
					}
				}
				merged := mergeMirrors(tmp.Mirrors, imported)
				tmp.Mirrors = merged
				if b, merr := json.MarshalIndent(tmp, "", "  "); merr == nil {
					if werr := os.MkdirAll(filepath.Dir(saveTo), 0o755); werr == nil || filepath.Dir(saveTo) == "." {
						if werr := os.WriteFile(saveTo, append(b, '\n'), 0o644); werr == nil {
							out["savedTo"] = saveTo
							out["savedMirrors"] = len(merged)
						} else {
							ierr = fmt.Errorf("写入配置文件 %s: %w", saveTo, werr)
						}
					} else {
						ierr = fmt.Errorf("创建配置目录: %w", werr)
					}
				}
			} else {
				ierr = rerr
			}
		}
		if ierr != nil {
			fmt.Fprintf(stderr, "警告: 写回配置失败: %v\n", ierr)
			ierr = nil
		}
	}
	if *asJSON {
		_ = printJSON(stdout, out)
		return 0
	}
	fmt.Fprintf(stdout, "新增 %d 个，已存在 %d 个，无效 %d 个\n", len(res.Added), len(res.Skipped), len(res.Invalid))
	if len(res.Added) > 0 {
		fmt.Fprintf(stdout, "新增: %s\n", strings.Join(res.Added, ", "))
	}
	if len(res.Skipped) > 0 {
		fmt.Fprintf(stdout, "已存在: %s\n", strings.Join(res.Skipped, ", "))
	}
	for _, is := range res.Invalid {
		fmt.Fprintf(stdout, "无效条目 #%d: %s (%s)\n", is.Index, is.Entry, is.Reason)
	}
	if saved, ok := out["savedTo"].(string); ok {
		fmt.Fprintf(stdout, "已写入配置: %s (共 %d 个自定义镜像)\n", saved, out["savedMirrors"])
	}
	return 0
}

// mergeMirrors replaces same-ID entries in place and appends new ones.
func mergeMirrors(base, incoming []core.Mirror) []core.Mirror {
	out := append([]core.Mirror(nil), base...)
	for _, m := range incoming {
		replaced := false
		for i := range out {
			if out[i].ID == m.ID {
				out[i] = m
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, m)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// serve
// ---------------------------------------------------------------------------

func cmdServe(ctx context.Context, g globals, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:8787", "监听地址 (建议仅监听回环地址)")
	maxBodyMB := fs.Int64("max-body-mb", 64, "POST 请求体上限 (MiB)")
	var origins multiString
	fs.Var(&origins, "allow-origin", "允许的浏览器 Origin，可重复 (默认拒绝所有跨源浏览器请求)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *maxBodyMB <= 0 || *maxBodyMB > 1024 {
		return fatal(stderr, fmt.Errorf("--max-body-mb 必须在 1..1024 之间"))
	}
	eng, _, err := openEngine(g)
	if err != nil {
		return fatal(stderr, err)
	}
	defer eng.Close()
	var allowed []string
	for _, o := range origins {
		allowed = append(allowed, splitCSV(o)...)
	}
	srv, err := gateway.New(gateway.Config{
		Engine: eng, Listen: *listen, MaxBodyBytes: *maxBodyMB << 20, AllowedOrigins: allowed,
	})
	if err != nil {
		return fatal(stderr, err)
	}
	fmt.Fprintf(stdout, "MirrorGate 网关已启动: http://%s\n", srv.ListenAddr())
	fmt.Fprintf(stdout, "  GitHub 代理:  http://%s/gh/github.com/<owner>/<repo>/...\n", srv.ListenAddr())
	fmt.Fprintf(stdout, "  状态接口:     http://%s/api/status\n", srv.ListenAddr())
	fmt.Fprintf(stdout, "  路由接口:     http://%s/api/resolve?url=<编码后的 GitHub URL>\n", srv.ListenAddr())
	fmt.Fprintln(stdout, "按 Ctrl+C 停止。")
	if err := srv.ListenAndServe(ctx); err != nil {
		if ne, ok := err.(interface{ Error() string }); ok && strings.Contains(ne.Error(), "Only one usage of each socket address") {
			return fatal(stderr, fmt.Errorf("无法监听 %s (端口可能已被占用): %w", *listen, err))
		}
		return fatal(stderr, err)
	}
	return 0
}

var _ = http.MethodGet
