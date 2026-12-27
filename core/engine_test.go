package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const speedTestPayloadSize = DefaultProbeBytes

type mirrorBehavior struct {
	ttfb        time.Duration
	chunkDelay  time.Duration
	chunks      int
	chunkSize   int
	status      int
	htmlBody    bool
	badReadme   bool
	noRoute     bool
	rawNative   bool
	empty       bool
	archiveFail bool
}

func fakeMirror(t *testing.T, id string, b mirrorBehavior) (*httptest.Server, Mirror) {
	t.Helper()
	payload := make([]byte, speedTestPayloadSize)
	copy(payload, []byte{'P', 'K', 3, 4})
	if b.chunks <= 0 {
		b.chunks = 8
	}
	if b.chunkSize <= 0 {
		b.chunkSize = int(speedTestPayloadSize) / b.chunks
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The canonical probe URLs are samples/probe-latency.txt and
		// samples/probe-speed.bin (see types.go Default*ProbeURL); a template
		// mirror rewrites them to /<full-url>, so detect speed by the sample
		// name (plus the historical /archive/ form) rather than "archive" alone.
		isArchive := strings.Contains(r.URL.Path, "archive") || strings.Contains(r.URL.Path, "probe-speed.bin")
		isSpeed := isArchive
		if b.noRoute || (isSpeed && b.archiveFail) {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		if b.ttfb > 0 {
			time.Sleep(b.ttfb)
		}
		if b.status != 0 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(b.status)
			_, _ = io.WriteString(w, "mirror error")
			return
		}
		if b.htmlBody {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><title>landing</title></html>")
			return
		}
		if b.badReadme {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "upstream error, please retry")
			return
		}
		if isSpeed {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			off := 0
			for i := 0; i < b.chunks && off < len(payload); i++ {
				end := off + b.chunkSize
				if end > len(payload) {
					end = len(payload)
				}
				if b.chunkDelay > 0 && i > 0 {
					select {
					case <-time.After(b.chunkDelay):
					case <-r.Context().Done():
						return
					}
				}
				if _, err := w.Write(payload[off:end]); err != nil {
					return
				}
				off = end
			}
			return
		}
		if b.empty {
			w.Header().Set("Content-Type", "text/plain")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "Hello World!\n")
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	m := Mirror{ID: id, Name: id, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: srv.URL + "/{url}"}}}
	if b.rawNative {
		m.Routes = []MirrorRoute{{Kinds: []string{KindRaw}, Template: srv.URL + "/native/{owner}/{repo}/{ref}/{path}"}}
	}
	return srv, m
}

func baseTestConfig(mirrors ...Mirror) Config {
	disabled := false
	return Config{
		DisableBuiltin: true,
		AllowInsecure:  true,
		EnableDirect:   &disabled,
		Mirrors:        mirrors,
		Probe: ProbeConfig{
			TimeoutMS:          1500,
			TTLSeconds:         300,
			Concurrency:        8,
			CooldownSeconds:    30,
			MaxCooldownSeconds: 300,
		},
	}
}

func mustEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestProbeSpeedAndFailoverSelection(t *testing.T) {
	_, fastThroughput := fakeMirror(t, "fast-throughput", mirrorBehavior{ttfb: 25 * time.Millisecond, chunkDelay: 2 * time.Millisecond})
	_, lowLatency := fakeMirror(t, "low-latency", mirrorBehavior{ttfb: 4 * time.Millisecond, chunkDelay: 30 * time.Millisecond})
	_, broken := fakeMirror(t, "broken", mirrorBehavior{status: http.StatusBadGateway})
	_, landing := fakeMirror(t, "landing-page", mirrorBehavior{htmlBody: true})
	_, badBody := fakeMirror(t, "bad-body", mirrorBehavior{badReadme: true})

	e := mustEngine(t, baseTestConfig(fastThroughput, lowLatency, broken, landing, badBody))
	ctx := context.Background()

	report, err := e.Probe(ctx, ProbeOptions{Mode: ProbeModeSpeed})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if report.Total != 5 || report.OKCount != 2 {
		t.Fatalf("report total/ok = %d/%d, results=%+v", report.Total, report.OKCount, report.Results)
	}
	if report.Best != "fast-throughput" || report.Results[0].MirrorID != "fast-throughput" || report.Results[1].MirrorID != "low-latency" {
		t.Errorf("unexpected ranking: best=%q order=%s,%s", report.Best, report.Results[0].MirrorID, report.Results[1].MirrorID)
	}
	if report.Results[0].SpeedBps <= report.Results[1].SpeedBps {
		t.Errorf("expected fast-throughput to be faster: %v vs %v", report.Results[0].SpeedBps, report.Results[1].SpeedBps)
	}
	if report.Results[0].Bytes != DefaultProbeBytes || report.Results[0].LatencyMS <= 0 {
		t.Errorf("unexpected probe metrics: %+v", report.Results[0])
	}
	for _, r := range report.Results {
		if r.OK {
			continue
		}
		if r.Error == "" {
			t.Errorf("failed result %s has no error", r.MirrorID)
		}
		if h := e.healthSnapshot(r.MirrorID); h.Available {
			t.Errorf("failed mirror %s marked available", r.MirrorID)
		}
	}
	if h := e.healthSnapshot("landing-page"); h.Available || !strings.Contains(h.LastError, "HTML") {
		t.Errorf("landing page should be rejected as HTML: %+v", h)
	}
	if h := e.healthSnapshot("bad-body"); h.Available || h.LastError == "" {
		t.Errorf("bad latency body should be tracked as failure: %+v", h)
	}

	// auto + latency-kind (raw) must use latency scoring; auto + release uses speed scoring.
	rawURL := "https://github.com/octocat/Hello-World/raw/master/README"
	d, err := e.Route(ctx, rawURL, RouteOptions{Strategy: StrategyAuto})
	if err != nil {
		t.Fatalf("Route raw: %v", err)
	}
	if d.EffectiveStrategy != StrategyLatency || d.Selected == nil || d.Selected.MirrorID != "low-latency" {
		t.Errorf("raw auto route = effective %q selected %+v", d.EffectiveStrategy, d.Selected)
	}
	// Raw route needs the latency probe; it should have auto-probed.
	if !d.Probed || d.ProbeMode != ProbeModeLatency {
		t.Errorf("expected latency auto-probe, got probed=%v mode=%q", d.Probed, d.ProbeMode)
	}

	relURL := "https://github.com/o/r/releases/download/v1/app.zip"
	d, err = e.Route(ctx, relURL, RouteOptions{Strategy: StrategyAuto})
	if err != nil {
		t.Fatalf("Route release: %v", err)
	}
	if d.EffectiveStrategy != StrategySpeed || d.Selected == nil || d.Selected.MirrorID != "fast-throughput" {
		t.Errorf("release auto route = effective %q selected %+v", d.EffectiveStrategy, d.Selected)
	}

	// No candidate should ever be a failed mirror while healthy ones exist.
	for _, c := range d.Candidates {
		if c.MirrorID == "broken" || c.MirrorID == "landing-page" {
			if c.Rank == 1 {
				t.Errorf("unhealthy mirror ranked first: %+v", c)
			}
		}
	}
}

func TestProbeRawSpeedSkipAndLatencyScoring(t *testing.T) {
	// native-raw is a raw-proxying mirror: it matches the canonical speed URL
	// (samples/probe-speed.bin is a raw kind), so a speed probe succeeds on it
	// (low TTFB). only-api cannot serve either canonical probe and is skipped.
	_, fast := fakeMirror(t, "native-raw", mirrorBehavior{rawNative: true, ttfb: 1 * time.Millisecond})
	_, regular := fakeMirror(t, "regular", mirrorBehavior{ttfb: 80 * time.Millisecond, chunkDelay: 1 * time.Millisecond})
	skipSrv, skip := fakeMirror(t, "cannot-probe", mirrorBehavior{})
	noProbe := skip
	noProbe.ID = "only-api"
	noProbe.Routes = []MirrorRoute{{Kinds: []string{KindAPI}, Template: skipSrv.URL + "/api?u={url}"}}

	e := mustEngine(t, baseTestConfig(fast, regular, noProbe))
	report, err := e.Probe(context.Background(), ProbeOptions{Mode: ProbeModeSpeed})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ProbeResult{}
	for _, r := range report.Results {
		byID[r.MirrorID] = r
	}
	nr := byID["native-raw"]
	if !nr.OK || nr.Fallback || nr.Mode != ProbeModeSpeed || nr.SpeedBps <= 0 {
		t.Errorf("native raw speed result unexpected: %+v", nr)
	}
	h := e.healthSnapshot("native-raw")
	if h == nil || !h.Available || !h.LatencyValid || !h.SpeedValid {
		t.Errorf("native raw health unexpected: %+v", h)
	}
	sk := byID["only-api"]
	if !sk.Skipped || sk.OK {
		t.Errorf("only-api should be skipped: %+v", sk)
	}
	if h := e.healthSnapshot("only-api"); h != nil && h.Probes > 0 {
		t.Errorf("skipped mirror must not be penalized: %+v", h)
	}

	// Auto-probing a raw URL should not repeatedly re-probe the unsupported mirror.
	d, err := e.Route(context.Background(), "https://github.com/o/r/raw/main/README.md", RouteOptions{})
	if err != nil {
		t.Fatalf("raw route: %v", err)
	}
	if d.Selected == nil || d.Selected.MirrorID != "native-raw" {
		t.Errorf("raw route should pick fastest latency (native-raw): %+v", d.Selected)
	}
	for _, c := range d.Candidates {
		if c.MirrorID == "only-api" && c.Eligible {
			t.Errorf("only-api mirror must be ineligible for raw target: %+v", c)
		}
	}
}

func TestScoringStrategiesWithInjectedHealth(t *testing.T) {
	disabled := false
	m1 := Mirror{ID: "a-low-latency", Priority: 0, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://a.example/{url}"}}}
	m2 := Mirror{ID: "b-high-speed", Priority: 0, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://b.example/{url}"}}}
	m3 := Mirror{ID: "c-failed", Priority: 0, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://c.example/{url}"}}}
	cfg := Config{
		DisableBuiltin: true, EnableDirect: &disabled, Mirrors: []Mirror{m1, m2, m3},
		Probe: ProbeConfig{AutoProbe: boolPtr(false), FailureThreshold: 3},
	}
	e := mustEngine(t, cfg)
	now := time.Now()
	// Simulate a completed speed probe: m1 low latency, m2 high throughput, m3 failed.
	e.applyProbeResultLocked(&ProbeResult{MirrorID: "a-low-latency", Mode: ProbeModeSpeed, OK: true, LatencyMS: 10, SpeedBps: 2 * 1024 * 1024, StatusCode: 200}, now)
	e.applyProbeResultLocked(&ProbeResult{MirrorID: "b-high-speed", Mode: ProbeModeSpeed, OK: true, LatencyMS: 50, SpeedBps: 50 * 1024 * 1024, StatusCode: 200}, now)
	e.applyProbeResultLocked(&ProbeResult{MirrorID: "c-failed", Mode: ProbeModeSpeed, OK: false, Error: "boom"}, now)

	url := "https://github.com/o/r/releases/download/v1/app.zip"
	ctx := context.Background()

	d, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyLatency})
	if err != nil {
		t.Fatal(err)
	}
	if d.Selected == nil || d.Selected.MirrorID != "a-low-latency" {
		t.Fatalf("latency strategy picked %+v", d.Selected)
	}
	// m3 failed once (threshold 3): still eligible but ranked behind available mirrors.
	rankM3, rankM1 := 0, 0
	for _, c := range d.Candidates {
		if !c.Eligible {
			t.Errorf("failed-below-threshold mirror should still be eligible: %+v", c)
		}
		if c.MirrorID == "c-failed" {
			rankM3 = c.Rank
		}
		if c.MirrorID == "a-low-latency" {
			rankM1 = c.Rank
		}
	}
	if rankM3 <= rankM1 || rankM3 == 0 {
		t.Errorf("failed mirror rank %d should be after healthy rank %d (candidates=%+v)", rankM3, rankM1, d.Candidates)
	}

	d, _ = e.Route(ctx, url, RouteOptions{Strategy: StrategySpeed})
	if d.Selected == nil || d.Selected.MirrorID != "b-high-speed" {
		t.Fatalf("speed strategy picked %+v", d.Selected)
	}
	if d.Selected.Breakdown.Speed <= 0 || d.Selected.Score <= 0 {
		t.Errorf("speed breakdown missing: %+v", d.Selected)
	}
	d, _ = e.Route(ctx, url, RouteOptions{Strategy: StrategyBalanced})
	if d.Selected == nil || d.Selected.MirrorID != "b-high-speed" {
		t.Fatalf("balanced strategy picked %+v", d.Selected)
	}
	// Latency data is valid even on speed strategy.
	if d.Probed || d.Selected.LatencyMS != 50 {
		t.Errorf("unexpected probed/latency: probed=%v selected=%+v", d.Probed, d.Selected)
	}

	// Excluding the winner changes selection.
	d, _ = e.Route(ctx, url, RouteOptions{Strategy: StrategySpeed, Exclude: []string{"b-high-speed"}})
	if d.Selected == nil || d.Selected.MirrorID != "a-low-latency" {
		t.Errorf("exclude failed: %+v", d.Selected)
	}

	// Sensitive requests may not use plain mirrors; with direct disabled there is no route.
	d, err = e.Route(ctx, url, RouteOptions{Strategy: StrategySpeed, Sensitive: true})
	if !errors.Is(err, ErrNoRoute) || d.Selected != nil {
		t.Errorf("sensitive route should have no eligible candidate: err=%v selected=%+v", err, d.Selected)
	}
	if len(d.Candidates) != 3 {
		t.Errorf("expected 3 candidates, got %d", len(d.Candidates))
	}
	for _, c := range d.Candidates {
		if c.Eligible {
			t.Errorf("mirror %s must be ineligible for sensitive traffic", c.MirrorID)
		}
	}

	// priority strategy uses static priorities.
	e2 := mustEngine(t, Config{
		DisableBuiltin: true, EnableDirect: &disabled,
		Mirrors: []Mirror{
			{ID: "low", Priority: 1, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://low.example/{url}"}}},
			{ID: "high", Priority: 50, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://high.example/{url}"}}},
		},
		Probe: ProbeConfig{AutoProbe: boolPtr(false)},
	})
	d, err = e2.Route(ctx, url, RouteOptions{Strategy: StrategyPriority})
	if err != nil || d.Selected == nil || d.Selected.MirrorID != "high" {
		t.Errorf("priority strategy: err=%v selected=%+v", err, d.Selected)
	}
}

func TestAutoProbeDisabledUsesStaticOrder(t *testing.T) {
	disabled := false
	m1 := Mirror{ID: "z-mirror", Priority: 5, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://z.example/{url}"}}}
	m2 := Mirror{ID: "a-mirror", Priority: 1, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://a.example/{url}"}}}
	e := mustEngine(t, Config{DisableBuiltin: true, EnableDirect: &disabled, Mirrors: []Mirror{m1, m2}, Probe: ProbeConfig{AutoProbe: boolPtr(false)}})
	d, err := e.Route(context.Background(), "https://github.com/o/r/releases/download/v1/x.zip", RouteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Probed {
		t.Errorf("autoProbe=false but Probed=true")
	}
	if d.Selected == nil || d.Selected.MirrorID != "z-mirror" || !d.Selected.Unprobed {
		t.Errorf("expected static selection z-mirror: %+v", d.Selected)
	}
	if d.Why == "" || !strings.Contains(d.Why, "static priority") {
		t.Errorf("unexpected why: %q", d.Why)
	}
}

func TestDeterministicStrategies(t *testing.T) {
	disabled := false
	ms := []Mirror{
		{ID: "m1", Priority: 3, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m1.example/{url}"}}},
		{ID: "m2", Priority: 2, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m2.example/{url}"}}},
		{ID: "m3", Priority: 1, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m3.example/{url}"}}},
	}
	e := mustEngine(t, Config{DisableBuiltin: true, EnableDirect: &disabled, Mirrors: ms, Probe: ProbeConfig{AutoProbe: boolPtr(false)}})
	ctx := context.Background()
	url := "https://github.com/o/r/archive/refs/heads/main.zip"

	// Round robin cycles over all eligible candidates.
	var seq []string
	for i := 0; i < 4; i++ {
		d, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyRoundRobin})
		if err != nil {
			t.Fatal(err)
		}
		seq = append(seq, d.Selected.MirrorID)
	}
	if strings.Join(seq, ",") != "m1,m2,m3,m1" {
		t.Errorf("round robin sequence = %v", seq)
	}

	// Sticky keeps the same mirror for the same key.
	first, _ := e.Route(ctx, url, RouteOptions{Strategy: StrategySticky})
	for i := 0; i < 10; i++ {
		d, _ := e.Route(ctx, url, RouteOptions{Strategy: StrategySticky})
		if d.Selected.MirrorID != first.Selected.MirrorID {
			t.Fatalf("sticky changed from %s to %s", first.Selected.MirrorID, d.Selected.MirrorID)
		}
	}
	// Sticky respects a custom key and exclusion.
	d, err := e.Route(ctx, url, RouteOptions{Strategy: StrategySticky, Key: "session-42", Exclude: []string{first.Selected.MirrorID}})
	if d.Selected == nil || d.Selected.MirrorID == first.Selected.MirrorID {
		t.Errorf("sticky exclude failed: %+v", d.Selected)
	}

	// direct_only forces direct even when EnableDirect is false.
	d, err = e.Route(ctx, url, RouteOptions{Strategy: StrategyDirectOnly})
	if err != nil || d.Selected == nil || !d.Selected.Direct || d.Selected.URL != url {
		t.Errorf("direct_only: err=%v selected=%+v", err, d.Selected)
	}
	for _, c := range d.Candidates {
		if !c.Direct && c.Eligible {
			t.Errorf("mirror %s eligible under direct_only", c.MirrorID)
		}
	}

	// Non-GitHub URLs pass through untouched, even with direct disabled.
	d, err = e.Route(ctx, "https://example.com/some/file.bin?x=1#frag", RouteOptions{Strategy: StrategySpeed})
	if err != nil || d.Selected == nil || d.Selected.URL != "https://example.com/some/file.bin?x=1#frag" || d.EffectiveStrategy != "passthrough" {
		t.Errorf("passthrough: err=%v decision=%+v", err, d)
	}
	// CDN object URLs are never rewritten either.
	obj := "https://objects.githubusercontent.com/github-production-release-asset/123?x=1"
	d, err = e.Route(ctx, obj, RouteOptions{})
	if err != nil || d.Selected == nil || d.Selected.URL != obj {
		t.Errorf("object passthrough: err=%v selected=%+v", err, d.Selected)
	}
}

func TestCircuitBreakerHalfOpenRecoveryAndRetryAfter(t *testing.T) {
	disabled := false
	m := Mirror{ID: "m1", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m1.example/{url}"}}}
	e := mustEngine(t, Config{
		DisableBuiltin: true, EnableDirect: &disabled, Mirrors: []Mirror{m},
		Probe: ProbeConfig{AutoProbe: boolPtr(false), FailureThreshold: 2, CooldownSeconds: 60, MaxCooldownSeconds: 300, TTLSeconds: 600},
	})
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	ctx := context.Background()
	url := "https://github.com/o/r/releases/download/v1/a.zip"

	e.ReportFailure("m1", 502, 0, "bad gateway")
	d, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority})
	if err != nil || d.Selected == nil || d.Selected.MirrorID != "m1" {
		t.Fatalf("one failure should not open circuit (threshold 2): err=%v sel=%+v", err, d.Selected)
	}
	e.ReportFailure("m1", 502, 0, "bad gateway")
	if _, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority}); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("circuit should be open after 2 failures, err=%v", err)
	}
	h := e.healthSnapshot("m1")
	if h.CircuitOpenUntil != now.Add(60*time.Second) {
		t.Errorf("cooldown until = %v, want +60s", h.CircuitOpenUntil)
	}
	now = now.Add(61 * time.Second)
	d, err = e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority})
	if err != nil || d.Selected == nil {
		t.Fatalf("half-open route should be eligible after cooldown: %v", err)
	}
	// A failure in half-open doubles the cooldown.
	e.ReportFailure("m1", 0, 0, "timeout")
	if _, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority}); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("circuit should reopen, err=%v", err)
	}
	if h := e.healthSnapshot("m1"); h.CircuitOpenUntil != now.Add(120*time.Second) {
		t.Errorf("second cooldown until = %v, want +120s", h.CircuitOpenUntil)
	}
	now = now.Add(121 * time.Second)
	e.ReportSuccess("m1")
	h = e.healthSnapshot("m1")
	if h.CircuitLevel != 0 || !h.CircuitOpenUntil.IsZero() || h.ConsecutiveFailures != 0 || h.Reliability <= 0.39 {
		t.Errorf("success did not reset circuit / raise reliability: %+v", h)
	}
	// 429 with Retry-After opens immediately, capped by MaxCooldownSeconds.
	e.ReportFailure("m1", 429, 2*time.Hour, "rate limited")
	h = e.healthSnapshot("m1")
	if h.CircuitOpenUntil != now.Add(300*time.Second) {
		t.Errorf("retry-after cooldown = %v, want +300s cap", h.CircuitOpenUntil)
	}
	now = now.Add(299 * time.Second)
	if _, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority}); !errors.Is(err, ErrNoRoute) {
		t.Errorf("circuit opened too early")
	}
	now = now.Add(2 * time.Second)
	if d, err := e.Route(ctx, url, RouteOptions{Strategy: StrategyPriority}); err != nil || d.Selected == nil {
		t.Errorf("circuit should be half-open after Retry-After: %v", err)
	}
}

func TestStatePersistence(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "nested", "state.json")
	disabled := false
	m := Mirror{ID: "m1", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m1.example/{url}"}}}
	cfg := Config{
		DisableBuiltin: true, EnableDirect: &disabled, StateFile: stateFile, Mirrors: []Mirror{m},
		Probe: ProbeConfig{AutoProbe: boolPtr(false), FailureThreshold: 2, CooldownSeconds: 60},
	}
	e := mustEngine(t, cfg)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	e.ReportFailure("m1", 502, 0, "bad gateway")
	e.ReportFailure("m1", 502, 0, "bad gateway")
	if err := e.LastStateError(); err != nil {
		t.Fatalf("state save error: %v", err)
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	e2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	// The reloaded engine must share the same clock, otherwise the persisted
	// CircuitOpenUntil is compared against the real wall clock and the test
	// becomes time-dependent (fails once now > 12:01 UTC).
	e2.now = func() time.Time { return now }
	h := e2.healthSnapshot("m1")
	if h == nil || h.ConsecutiveFailures != 2 || h.CircuitLevel != 1 || !h.CircuitOpenUntil.Equal(now.Add(60*time.Second)) {
		t.Fatalf("reloaded health mismatch: %+v", h)
	}
	if _, err := e2.Route(context.Background(), "https://github.com/o/r/releases/download/v1/a.zip", RouteOptions{Strategy: StrategyPriority}); !errors.Is(err, ErrNoRoute) {
		t.Errorf("persisted open circuit should block routing, err=%v", err)
	}
	// Corrupt state files are ignored rather than breaking startup.
	if err := os.WriteFile(stateFile, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err != nil {
		t.Fatalf("corrupt state should be tolerated: %v", err)
	}
}

func TestRouteOptionsValidation(t *testing.T) {
	disabled := false
	e := mustEngine(t, Config{DisableBuiltin: true, EnableDirect: &disabled})
	if _, err := e.Route(context.Background(), "https://github.com/o/r", RouteOptions{Strategy: "bogus"}); !errors.Is(err, ErrUnknownStrategy) {
		t.Errorf("expected ErrUnknownStrategy, got %v", err)
	}
	if _, err := e.Route(context.Background(), "https://github.com/o/r", RouteOptions{ProbeMode: "bogus"}); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for bad probeMode, got %v", err)
	}
	if _, err := e.Route(context.Background(), "ftp://x", RouteOptions{}); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("expected ErrInvalidURL, got %v", err)
	}
}

func TestReportSuccessWithSpeedFoldsThroughputAnd429HalfOpensEarly(t *testing.T) {
	disabled := false
	m := Mirror{ID: "m1", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m1.example/{url}"}}}
	e := mustEngine(t, Config{
		DisableBuiltin: true, EnableDirect: &disabled, Mirrors: []Mirror{m},
		Probe: ProbeConfig{AutoProbe: boolPtr(false), FailureThreshold: 2, CooldownSeconds: 60, MaxCooldownSeconds: 300, EWMA: 0.4},
	})
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }

	// A passive throughput sample records speed and marks the mirror available.
	e.ReportSuccessWithSpeed("m1", 2*1024*1024)
	h := e.healthSnapshot("m1")
	if h == nil || !h.SpeedValid || h.SpeedBps != 2*1024*1024 || !h.Available {
		t.Fatalf("passive speed not recorded: %+v", h)
	}
	// A second sample EWMA-folds: new = old*(1-alpha) + sample*alpha.
	e.ReportSuccessWithSpeed("m1", 5*1024*1024)
	h = e.healthSnapshot("m1")
	want := 2*1024*1024*0.6 + 5*1024*1024*0.4
	if diff := h.SpeedBps - want; diff < -1 || diff > 1 {
		t.Fatalf("speed ewma = %v, want ~%v", h.SpeedBps, want)
	}
	// A zero-speed success keeps the existing speed measurement.
	e.ReportSuccess("m1")
	if h = e.healthSnapshot("m1"); !h.SpeedValid || h.SpeedBps-want > 1 || want-h.SpeedBps > 1 {
		t.Fatalf("ReportSuccess(0) must keep speed: %+v", h)
	}

	// 429 without Retry-After opens a short cooldown immediately (one failure),
	// so the circuit half-opens after CooldownSeconds instead of waiting for
	// FailureThreshold failures.
	e.ReportFailure("m1", 429, 0, "rate limited")
	h = e.healthSnapshot("m1")
	if h.CircuitOpenUntil != now.Add(60*time.Second) {
		t.Fatalf("429 cooldown = %v, want +60s", h.CircuitOpenUntil)
	}
}

func boolPtr(b bool) *bool { return &b }
