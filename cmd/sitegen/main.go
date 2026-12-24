// Command sitegen builds the static data snapshot consumed by the MirrorGate
// routing site. It merges the curated MirrorGate catalog with the public
// hiwiki mirror list, then (optionally) runs the real MirrorGate probe engine
// so the site's baseline reflects our own measurements rather than someone
// else's numbers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"mirrorgate/core"
)

const (
	defaultHiwikiURL    = "https://git.hiwiki.org/data/mirror-speeds.json"
	defaultLifecycleURL = "https://git.hiwiki.org/data/mirror-lifecycle.json"
	defaultFallbackPath = "site/data/hiwiki-fallback.json"
	defaultOutputPath   = "site/data/mirrors.json"
	hiwikiSourceURL     = "https://git.hiwiki.org/zh-CN/mirrors"
	repoSourceURL       = "https://github.com/cyqmq/mirrorgate"
	siteDataSchema      = 1
)

type hiwikiFeed struct {
	UpdatedAt string         `json:"updatedAt"`
	Mirrors   []hiwikiMirror `json:"mirrors"`
}

type hiwikiMirror struct {
	Key         string  `json:"key"`
	Label       string  `json:"label"`
	Base        string  `json:"base"`
	PathPrefix  string  `json:"pathPrefix"`
	CountryCode string  `json:"countryCode"`
	Network     string  `json:"network"`
	RegionLabel string  `json:"regionLabel"`
	Latency     float64 `json:"latency"`
	Speed       float64 `json:"speed"`
	Status      string  `json:"status"`
	Href        string  `json:"href"`
}

type lifecycleFeed struct {
	UpdatedAt    string            `json:"updatedAt"`
	OfflineSince map[string]string `json:"offlineSince"`
	Retired      []string          `json:"retired"`
}

type siteData struct {
	Schema           int           `json:"schema"`
	GeneratedAt      time.Time     `json:"generatedAt"`
	Generator        string        `json:"generator"`
	CatalogVersion   int           `json:"catalogVersion"`
	CatalogUpdatedAt string        `json:"catalogUpdatedAt"`
	Sources          []siteSource  `json:"sources"`
	ProbeURLs        probeURLs     `json:"probeUrls"`
	Direct           *siteDirect   `json:"direct,omitempty"`
	Mirrors          []*siteMirror `json:"mirrors"`
}

type siteSource struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	Note      string `json:"note,omitempty"`
}

type probeURLs struct {
	Latency string `json:"latency"`
	Speed   string `json:"speed"`
}

type siteDirect struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Baseline *baseline `json:"baseline,omitempty"`
}

type siteMirror struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Host         string      `json:"host"`
	Homepage     string      `json:"homepage,omitempty"`
	Style        string      `json:"style"` // url | host | template
	Base         string      `json:"base,omitempty"`
	Template     string      `json:"template,omitempty"`
	Kinds        []string    `json:"kinds"`
	Priority     int         `json:"priority"`
	Weight       float64     `json:"weight,omitempty"`
	Sources      []string    `json:"sources"`
	Tags         []string    `json:"tags,omitempty"`
	Network      string      `json:"network,omitempty"`
	Region       string      `json:"region,omitempty"`
	OfflineSince string      `json:"offlineSince,omitempty"`
	Baseline     *baseline   `json:"baseline,omitempty"`
	HiWiki       *hiwikiMeta `json:"hiwiki,omitempty"`

	probeMirror core.Mirror `json:"-"`
}

type hiwikiMeta struct {
	Key        string  `json:"key"`
	Status     string  `json:"status"`
	LatencyMS  float64 `json:"latencyMs,omitempty"`
	Speed      float64 `json:"speed,omitempty"`
	Network    string  `json:"network,omitempty"`
	Region     string  `json:"region,omitempty"`
	PathPrefix string  `json:"pathPrefix,omitempty"`
	UpdatedAt  string  `json:"updatedAt,omitempty"`
}

type baseline struct {
	Source        string    `json:"source"`
	CheckedAt     time.Time `json:"checkedAt"`
	OK            bool      `json:"ok"`
	Status        string    `json:"status"` // ok | degraded | throttled | failed | unknown
	LatencyOK     bool      `json:"latencyOk,omitempty"`
	LatencyMS     float64   `json:"latencyMs,omitempty"`
	LatencyStatus int       `json:"latencyStatus,omitempty"`
	LatencyError  string    `json:"latencyError,omitempty"`
	SpeedOK       bool      `json:"speedOk,omitempty"`
	SpeedBps      float64   `json:"speedBps,omitempty"`
	SpeedStatus   int       `json:"speedStatus,omitempty"`
	SpeedError    string    `json:"speedError,omitempty"`
	SpeedFallback bool      `json:"speedFallback,omitempty"`
	Reliability   float64   `json:"reliability,omitempty"`
	Note          string    `json:"note,omitempty"`
}

type probeSettings struct {
	TimeoutMS   int
	Concurrency int
	Bytes       int64
}

func main() {
	var (
		hiwikiURL     = flag.String("hiwiki-url", defaultHiwikiURL, "hiwiki mirror speeds endpoint")
		lifecycleURL  = flag.String("lifecycle-url", defaultLifecycleURL, "hiwiki mirror lifecycle endpoint")
		hiwikiFile    = flag.String("hiwiki-file", "", "optional local JSON file with hiwiki speed data (overrides -hiwiki-url; hiwiki serves Brotli, which Go's stdlib cannot decode)")
		lifecycleFile = flag.String("lifecycle-file", "", "optional local JSON file with hiwiki lifecycle data")
		noLifecycle   = flag.Bool("no-lifecycle", false, "skip hiwiki lifecycle entirely (offline/reproducible builds)")
		fallbackPath  = flag.String("fallback", defaultFallbackPath, "snapshot used when the hiwiki endpoint is unavailable")
		outPath       = flag.String("out", defaultOutputPath, "output JSON path")
		workerOut     = flag.String("worker-out", "edge/src/mirrors.generated.js", "output ES module for the go. Worker (empty to skip)")
		doProbe       = flag.Bool("probe", true, "run MirrorGate latency/speed probes against candidates")
		timeoutMS     = flag.Int("probe-timeout-ms", 5000, "per-probe timeout in milliseconds")
		concurrency   = flag.Int("probe-concurrency", 8, "maximum concurrent probes")
		probeBytes    = flag.Int64("probe-bytes", 256*1024, "bytes sampled by speed probes")
		monitorBaseline = flag.String("monitor-baseline", "site/data/baseline.monitor.json", "monitor-station baseline JSON (map of mirror id -> baseline); empty to disable")
		monitorURL     = flag.String("monitor-baseline-url", "", "fetch the monitor baseline from this /api/baseline URL instead of the local file")
	)
	flag.Parse()

	if *timeoutMS < 1000 {
		fatalf("probe-timeout-ms must be at least 1000")
	}
	if *concurrency < 1 {
		fatalf("probe-concurrency must be at least 1")
	}
	if *probeBytes < 1024 {
		fatalf("probe-bytes must be at least 1024")
	}

	ctx := context.Background()
	client := &http.Client{Timeout: 20 * time.Second}
	feed, live, err := loadHiwiki(ctx, client, *hiwikiURL, *hiwikiFile, *fallbackPath)
	if err != nil {
		fatalf("load hiwiki data: %v", err)
	}
	life := lifecycleFeed{}
	if !*noLifecycle {
		life, _ = loadLifecycle(ctx, client, *lifecycleURL, *lifecycleFile)
	}

	builtin, err := core.BuiltinMirrors()
	if err != nil {
		fatalf("load built-in catalog: %v", err)
	}
	// In offline/reproducible mode (-no-lifecycle) derive the generatedAt
	// timestamp from the deterministic input snapshot so repeated runs produce
	// byte-identical output. Normal (online) runs still stamp the wall clock.
	now := time.Now().UTC()
	if *noLifecycle {
		if t, err := time.Parse(time.RFC3339, feed.UpdatedAt); err == nil {
			now = t.UTC()
		} else {
			now = time.Unix(0, 0).UTC()
		}
	}
	data, err := buildSiteData(feed, life, builtin, live, now)
	if err != nil {
		fatalf("build site data: %v", err)
	}
	if *doProbe {
		applyProbes(ctx, data, probeSettings{TimeoutMS: *timeoutMS, Concurrency: *concurrency, Bytes: *probeBytes}, now)
	}
	if *monitorBaseline != "" || *monitorURL != "" {
		applyMonitorBaseline(data, *monitorBaseline, *monitorURL)
	}

	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		fatalf("encode site data: %v", err)
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fatalf("create output directory: %v", err)
	}
	if err := os.WriteFile(*outPath, encoded, 0o644); err != nil {
		fatalf("write %s: %v", *outPath, err)
	}
	if *workerOut != "" {
		if err := writeWorkerModule(*workerOut, data); err != nil {
			fatalf("write worker module: %v", err)
		}
		fmt.Fprintf(os.Stderr, "sitegen: wrote %s (%d mirrors ranked for the edge Worker)\n", *workerOut, len(data.Mirrors))
	}

	okCount, degraded, bad := 0, 0, 0
	for _, m := range data.Mirrors {
		if m.Baseline == nil {
			continue
		}
		switch m.Baseline.Status {
		case "ok":
			okCount++
		case "failed", "throttled":
			bad++
		default:
			degraded++
		}
	}
	fmt.Fprintf(os.Stderr, "sitegen: wrote %s (%d mirrors; baseline ok=%d degraded=%d failed/throttled=%d; probe=%v; hiwiki live=%v)\n",
		*outPath, len(data.Mirrors), okCount, degraded, bad, *doProbe, live)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sitegen: "+format+"\n", args...)
	os.Exit(1)
}

func loadHiwiki(ctx context.Context, client *http.Client, endpoint, localFile, fallbackPath string) (hiwikiFeed, bool, error) {
	var feed hiwikiFeed
	if localFile != "" {
		raw, err := os.ReadFile(localFile)
		if err == nil && json.Unmarshal(raw, &feed) == nil && len(feed.Mirrors) > 0 {
			fmt.Fprintf(os.Stderr, "sitegen: loaded live hiwiki snapshot from %s (updatedAt=%s)\n", localFile, feed.UpdatedAt)
			return feed, true, nil
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "sitegen: WARNING: reading -hiwiki-file %s: %v; trying endpoint/fallback\n", localFile, err)
		} else {
			fmt.Fprintf(os.Stderr, "sitegen: WARNING: -hiwiki-file %s was empty or invalid; trying endpoint/fallback\n", localFile)
		}
	} else if err := fetchJSON(ctx, client, endpoint, &feed); err == nil && len(feed.Mirrors) > 0 {
		return feed, true, nil
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: live hiwiki fetch failed (%v); using fallback snapshot\n", err)
	}
	raw, err := os.ReadFile(fallbackPath)
	if err != nil {
		return hiwikiFeed{}, false, fmt.Errorf("read fallback %s: %w", fallbackPath, err)
	}
	feed = hiwikiFeed{}
	if err := json.Unmarshal(raw, &feed); err != nil {
		return hiwikiFeed{}, false, fmt.Errorf("parse fallback %s: %w", fallbackPath, err)
	}
	if len(feed.Mirrors) == 0 {
		return hiwikiFeed{}, false, errors.New("fallback snapshot has no mirrors")
	}
	fmt.Fprintf(os.Stderr, "sitegen: using fallback hiwiki snapshot from %s (updatedAt=%s)\n", fallbackPath, feed.UpdatedAt)
	return feed, false, nil
}

func loadLifecycle(ctx context.Context, client *http.Client, endpoint, localFile string) (lifecycleFeed, error) {
	var life lifecycleFeed
	if localFile != "" {
		if raw, err := os.ReadFile(localFile); err == nil && json.Unmarshal(raw, &life) == nil {
			return life, nil
		}
	}
	if err := fetchJSON(ctx, client, endpoint, &life); err != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: lifecycle fetch failed (%v); continuing without it\n", err)
		return lifecycleFeed{}, err
	}
	return life, nil
}

func fetchJSON(ctx context.Context, client *http.Client, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MirrorGate-SiteGen/1.0 (+"+repoSourceURL+")")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("GET %s: http %d", endpoint, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s: %w", endpoint, err)
	}
	return nil
}

func buildSiteData(feed hiwikiFeed, life lifecycleFeed, builtin []core.Mirror, live bool, now time.Time) (*siteData, error) {
	version, catalogUpdated := core.CatalogInfo()
	data := &siteData{
		Schema:           siteDataSchema,
		GeneratedAt:      now,
		Generator:        "mirrorgate-sitegen",
		CatalogVersion:   version,
		CatalogUpdatedAt: catalogUpdated,
		ProbeURLs: probeURLs{
			Latency: core.DefaultLatencyProbeURL,
			Speed:   core.DefaultSpeedProbeURL,
		},
		Direct: &siteDirect{ID: core.DirectID, Name: "GitHub 直连", URL: "https://github.com"},
		Sources: []siteSource{
			{ID: "mirrorgate", Name: "MirrorGate 精选目录", URL: repoSourceURL, UpdatedAt: catalogUpdated, Note: "经 MirrorGate 校验并按优先级排序的镜像目录"},
			{ID: "hiwiki", Name: "hiwiki GitHub Store 镜像列表", URL: hiwikiSourceURL, UpdatedAt: feed.UpdatedAt, Note: "第三方公开数据，仅作种子来源；站点不保证其准确性，也不控制这些镜像"},
		},
	}
	if live {
		data.Sources[1].UpdatedAt = feed.UpdatedAt
	}
	if life.UpdatedAt != "" {
		data.Sources[1].Note += "；生命周期快照 " + life.UpdatedAt
	}

	byHost := map[string]*siteMirror{}
	var ordered []*siteMirror

	for _, m := range builtin {
		if m.Disabled {
			continue
		}
		entry, err := siteMirrorFromBuiltin(m)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sitegen: WARNING: skipping builtin %s: %v\n", m.ID, err)
			continue
		}
		if _, exists := byHost[entry.Host]; exists {
			continue
		}
		byHost[entry.Host] = entry
		ordered = append(ordered, entry)
	}

	okMirrors := make([]hiwikiMirror, 0, len(feed.Mirrors))
	for _, hm := range feed.Mirrors {
		if strings.EqualFold(strings.TrimSpace(hm.Status), "ok") {
			okMirrors = append(okMirrors, hm)
		}
	}
	sort.SliceStable(okMirrors, func(i, j int) bool { return okMirrors[i].Speed > okMirrors[j].Speed })

	idx := 0
	for _, hm := range okMirrors {
		host, base, err := normalizeHiwikiBase(hm)
		if err != nil {
			continue
		}
		// A mirror that hiwiki's lifecycle tracker already marks offline is not
		// useful on the site even if an older speeds snapshot still says ok.
		if since := strings.TrimSpace(life.OfflineSince[hm.Key]); since != "" {
			if existing := byHost[host]; existing != nil {
				existing.OfflineSince = since
			}
			continue
		}
		if existing := byHost[host]; existing != nil {
			existing.Sources = appendUnique(existing.Sources, "hiwiki")
			existing.HiWiki = &hiwikiMeta{
				Key: hm.Key, Status: hm.Status, LatencyMS: hm.Latency, Speed: hm.Speed,
				Network: hm.Network, Region: hm.RegionLabel, PathPrefix: hm.PathPrefix, UpdatedAt: feed.UpdatedAt,
			}
			if existing.Network == "" {
				existing.Network = hm.Network
			}
			if existing.Region == "" {
				existing.Region = hm.RegionLabel
			}
			continue
		}

		style := inferHiwikiStyle(hm, base)
		id := uniqueID("hi-"+slugify(host), byHostID(ordered))
		priority := 40 - idx
		if priority < 5 {
			priority = 5
		}
		// URL-prefix mirrors accept a whole GitHub URL, so they can also serve
		// github.com web pages. Path-prefix ("host") mirrors are only attested
		// by hiwiki for downloading releases/archives/raw files.
		kinds := []string{core.KindRelease, core.KindArchive, core.KindRaw, core.KindWeb}
		if style != "url" {
			kinds = []string{core.KindRelease, core.KindArchive, core.KindRaw}
		}
		entry := &siteMirror{
			ID:       id,
			Name:     host,
			Host:     host,
			Homepage: base,
			Style:    style,
			Base:     base,
			Kinds:    kinds,
			Priority: priority,
			Sources:  []string{"hiwiki"},
			Tags:     []string{"hiwiki"},
			Network:  hm.Network,
			Region:   hm.RegionLabel,
			Baseline: hiwikiBaseline(hm, feed.UpdatedAt),
			HiWiki: &hiwikiMeta{
				Key: hm.Key, Status: hm.Status, LatencyMS: hm.Latency, Speed: hm.Speed,
				Network: hm.Network, Region: hm.RegionLabel, PathPrefix: hm.PathPrefix, UpdatedAt: feed.UpdatedAt,
			},
		}
		entry.probeMirror = hiwikiProbeMirror(entry, base, style)
		byHost[host] = entry
		ordered = append(ordered, entry)
		idx++
	}

	// Built-in entries merged with hiwiki keep their curated style and routes,
	// but still carry hiwiki metadata for provenance and lifecycle.
	for _, entry := range ordered {
		if entry.probeMirror.ID == "" {
			entry.probeMirror = builtinProbeMirror(entry)
		}
	}
	data.Mirrors = ordered
	return data, nil
}

func siteMirrorFromBuiltin(m core.Mirror) (*siteMirror, error) {
	if len(m.Routes) == 0 {
		return nil, errors.New("mirror has no routes")
	}
	route := m.Routes[0]
	homepage := strings.TrimSpace(m.Homepage)
	entry := &siteMirror{
		ID:       m.ID,
		Homepage: homepage,
		Priority: m.Priority,
		Weight:   m.Weight,
		Sources:  []string{"mirrorgate"},
		Tags:     append([]string(nil), m.Tags...),
	}
	kinds := append([]string(nil), route.Kinds...)
	if len(kinds) == 0 {
		kinds = core.DefaultMirrorKinds()
	}
	entry.Kinds = kinds

	var hostURL string
	if idx := strings.Index(route.Template, "{url}"); idx >= 0 {
		entry.Style = "url"
		entry.Base = ensureTrailingSlash(route.Template[:idx])
		hostURL = entry.Base
	} else {
		entry.Style = "template"
		entry.Template = route.Template
		sample := route.Template
		for _, ph := range []string{"{owner}", "{repo}", "{ref}", "{tag}", "{file}", "{path}", "{query}", "{host}", "{scheme}"} {
			sample = strings.ReplaceAll(sample, ph, "x")
		}
		hostURL = sample
	}
	if homepage != "" {
		if u, err := url.Parse(homepage); err == nil {
			entry.Host = strings.ToLower(u.Hostname())
		}
	}
	if entry.Host == "" {
		u, err := url.Parse(hostURL)
		if err != nil {
			return nil, fmt.Errorf("parse mirror host: %w", err)
		}
		entry.Host = strings.ToLower(u.Hostname())
	}
	if entry.Host == "" {
		return nil, errors.New("cannot determine mirror host")
	}
	entry.Name = firstNonEmpty(m.Name, entry.Host, m.ID)
	if entry.Homepage == "" && entry.Base != "" {
		entry.Homepage = entry.Base
	}
	return entry, nil
}

func builtinProbeMirror(entry *siteMirror) core.Mirror {
	kinds := make([]string, 0, len(entry.Kinds))
	for _, k := range entry.Kinds {
		kinds = append(kinds, k)
	}
	tpl := entry.Template
	if tpl == "" {
		tpl = entry.Base + "{url}"
	}
	return core.Mirror{
		ID: entry.ID, Name: entry.Name, Homepage: entry.Homepage, Priority: entry.Priority,
		Weight: entry.Weight, Routes: []core.MirrorRoute{{Kinds: kinds, Template: tpl}},
	}
}

func normalizeHiwikiBase(hm hiwikiMirror) (host, base string, err error) {
	raw := strings.TrimSpace(hm.Base)
	if raw == "" {
		raw = "https://" + strings.TrimSpace(hm.Key) + "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", errors.New("invalid base URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", "", errors.New("mirror base must use https")
	}
	if u.User != nil {
		return "", "", errors.New("credentials in mirror base are not allowed")
	}
	host = strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.ContainsAny(host, " /\\") {
		return "", "", errors.New("invalid host")
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return host, u.String(), nil
}

// inferHiwikiStyle decides whether a mirror expects the full URL appended
// (https://host/https://github.com/...) or only the host/path
// (https://host/github.com/...).
func inferHiwikiStyle(hm hiwikiMirror, base string) string {
	hrefPath := ""
	if href, err := url.Parse(strings.TrimSpace(hm.Href)); err == nil {
		hrefPath = href.Path
	}
	if strings.HasPrefix(hrefPath, "/https://github.com/") || strings.HasPrefix(hrefPath, "/http://github.com/") {
		return "url"
	}
	if strings.HasPrefix(hrefPath, "/github.com/") {
		return "host"
	}
	pp := strings.ToLower(strings.TrimSpace(hm.PathPrefix))
	switch {
	case pp == "github.com":
		return "host"
	case strings.HasSuffix(pp, "://github.com") || strings.HasSuffix(pp, "://www.github.com"):
		return "url"
	}
	// One hiwiki entry has an empty pathPrefix; fall back to inspecting base/href.
	if strings.Contains(strings.ToLower(hm.Href), "/https://github.com/") {
		return "url"
	}
	_ = base
	return "host"
}

func hiwikiBaseline(hm hiwikiMirror, updatedAt string) *baseline {
	b := &baseline{Source: "hiwiki", Status: "unknown"}
	if t, err := time.Parse(time.RFC3339, updatedAt); err == nil {
		b.CheckedAt = t
	}
	if strings.EqualFold(hm.Status, "ok") {
		b.OK = true
		b.Status = "ok"
		b.LatencyOK = hm.Latency > 0
		b.LatencyMS = hm.Latency
		if hm.Speed > 0 {
			// hiwiki reports transfer rate in MB/s; store it in bytes/s so the
			// site can compare it with our own probe results.
			b.SpeedOK = true
			b.SpeedBps = hm.Speed * 1024 * 1024
		}
		b.Reliability = 0.5
		b.Note = "hiwiki 观测值（约 " + formatHiwikiSpeed(hm.Speed) + "）；本站尚未完成独立探测"
	}
	return b
}

func formatHiwikiSpeed(mbps float64) string {
	if mbps <= 0 {
		return "未知"
	}
	return fmt.Sprintf("%.2f MB/s", mbps)
}

func hiwikiProbeMirror(entry *siteMirror, base, style string) core.Mirror {
	m := core.Mirror{
		ID: entry.ID, Name: entry.Name, Homepage: entry.Homepage, Priority: entry.Priority,
		Tags: []string{"hiwiki"},
	}
	switch style {
	case "url":
		m.Routes = []core.MirrorRoute{{
			Kinds:    []string{core.KindRelease, core.KindArchive, core.KindRaw, core.KindWeb},
			Template: base + "{url}",
		}}
	default:
		m.Routes = []core.MirrorRoute{
			{Kinds: []string{core.KindRelease}, Template: base + "github.com/{owner}/{repo}/releases/download/{tag}/{file}"},
			{Kinds: []string{core.KindArchive}, Template: base + "github.com/{owner}/{repo}/archive/{path}"},
			{Kinds: []string{core.KindRaw}, Template: base + "github.com/{owner}/{repo}/raw/{ref}/{path}"},
		}
	}
	return m
}

func ensureTrailingSlash(s string) string {
	if s == "" {
		return s
	}
	if !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func appendUnique(list []string, value string) []string {
	for _, x := range list {
		if x == value {
			return list
		}
	}
	return append(list, value)
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			// Keep ASCII only; hiwiki hosts are punycode/ASCII, but be defensive.
			if r <= unicode.MaxASCII {
				b.WriteRune(r)
				lastDash = false
			}
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "mirror"
	}
	if len(out) > 60 {
		out = strings.TrimRight(out[:60], "-")
	}
	return out
}

func byHostID(list []*siteMirror) map[string]bool {
	out := make(map[string]bool, len(list))
	for _, m := range list {
		out[m.ID] = true
	}
	return out
}

func uniqueID(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

// monitorBaselineEntry is one mirror's live baseline as exported by the
// monitor-station /api/baseline (via scripts/pull-baseline.mjs).
type monitorBaselineEntry struct {
	ID          string  `json:"id"`
	Source      string  `json:"source"`
	CheckedAt   int64   `json:"checkedAt"` // epoch ms
	Status      string  `json:"status"`    // ok | failed | throttled | unknown
	LatencyMS   float64 `json:"latencyMs"`
	SpeedBps    float64 `json:"speedBps"`
	Reliability float64 `json:"reliability"`
}

// monitorBaselinePayload matches the /api/baseline envelope ({baseline:[...]}).
type monitorBaselinePayload struct {
	OK       bool                   `json:"ok"`
	Source   string                 `json:"source"`
	Baseline []monitorBaselineEntry `json:"baseline"`
}

// applyMonitorBaseline overlays the monitor-station measured baseline onto the
// catalog. It is authoritative over Globalping/hiwiki/probe baselines: the
// monitor probes the exact same fixed samples on a 5-minute cadence and is the
// operator's chosen source. Missing mirrors keep their existing baseline.
//
// The baseline can come from a live /api/baseline URL (preferred, decouples the
// two repos) or a local JSON file. The payload may be either the map written by
// pull-baseline.mjs ({id: entry}) or the API envelope ({baseline:[entry]}).
func applyMonitorBaseline(data *siteData, path, url string) {
	var entries map[string]monitorBaselineEntry
	if url != "" {
		entries = fetchMonitorBaseline(url)
		if entries == nil {
			fmt.Fprintf(os.Stderr, "sitegen: monitor baseline URL %s unavailable", url)
			if path == "" {
				return
			}
		}
	}
	if entries == nil {
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sitegen: no monitor baseline at %s, skipping (%v)\n", path, err)
			return
		}
		entries = decodeMonitorBaseline(raw)
		if entries == nil {
			fmt.Fprintf(os.Stderr, "sitegen: invalid monitor baseline %s\n", path)
			return
		}
	}
	applied := 0
	for _, m := range data.Mirrors {
		e, ok := entries[m.ID]
		if !ok || e.Status == "" {
			continue
		}
		b := &baseline{
			Source:      "monitor",
			Status:      e.Status,
			LatencyMS:   e.LatencyMS,
			SpeedBps:    e.SpeedBps,
			Reliability: e.Reliability,
		}
		if e.CheckedAt > 0 {
			b.CheckedAt = time.UnixMilli(e.CheckedAt).UTC()
		}
		b.OK = e.Status == "ok"
		b.LatencyOK = e.Status == "ok" && e.LatencyMS > 0
		b.SpeedOK = e.Status == "ok" && e.SpeedBps > 0
		m.Baseline = b
		applied++
	}
	fmt.Fprintf(os.Stderr, "sitegen: monitor baseline applied to %d/%d mirrors\n", applied, len(data.Mirrors))
}

func decodeMonitorBaseline(raw []byte) map[string]monitorBaselineEntry {
	var asMap map[string]monitorBaselineEntry
	if err := json.Unmarshal(raw, &asMap); err == nil && len(asMap) > 0 {
		ok := false
		for _, e := range asMap {
			if e.Status != "" {
				ok = true
				break
			}
		}
		if ok {
			return asMap
		}
	}
	var payload monitorBaselinePayload
	if err := json.Unmarshal(raw, &payload); err == nil && len(payload.Baseline) > 0 {
		entries := make(map[string]monitorBaselineEntry, len(payload.Baseline))
		for _, e := range payload.Baseline {
			entries[e.ID] = e
		}
		return entries
	}
	return nil
}

func fetchMonitorBaseline(url string) map[string]monitorBaselineEntry {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	return decodeMonitorBaseline(raw)
}

func applyProbes(ctx context.Context, data *siteData, settings probeSettings, now time.Time) {
	cores := make([]core.Mirror, 0, len(data.Mirrors))
	for _, entry := range data.Mirrors {
		if entry.probeMirror.ID != "" {
			cores = append(cores, entry.probeMirror)
		}	}
	eng, err := core.New(core.Config{
		DisableBuiltin: true,
		EnableDirect:   core.Bool(true),
		Mirrors:        cores,
		UserAgent:      "MirrorGate-SiteGen/1.0 (+" + repoSourceURL + ")",
		Probe: core.ProbeConfig{
			TimeoutMS:   settings.TimeoutMS,
			Concurrency: settings.Concurrency,
			Bytes:       settings.Bytes,
			Samples:     1,
			AutoProbe:   core.Bool(false),
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: cannot initialise probe engine: %v\n", err)
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	fmt.Fprintf(os.Stderr, "sitegen: probing %d mirrors + direct (latency, timeout=%dms, concurrency=%d)...\n", len(cores), settings.TimeoutMS, settings.Concurrency)
	latReport, latErr := eng.Probe(probeCtx, core.ProbeOptions{Mode: core.ProbeModeLatency})
	if latErr != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: latency probe: %v\n", latErr)
	}
	fmt.Fprintf(os.Stderr, "sitegen: probing %d mirrors + direct (speed, %d bytes)...\n", len(cores), settings.Bytes)
	speedReport, speedErr := eng.Probe(probeCtx, core.ProbeOptions{Mode: core.ProbeModeSpeed})
	if speedErr != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: speed probe: %v\n", speedErr)
	}

	latByID := map[string]core.ProbeResult{}
	if latReport != nil {
		for _, r := range latReport.Results {
			latByID[r.MirrorID] = r
		}
	}
	speedByID := map[string]core.ProbeResult{}
	if speedReport != nil {
		for _, r := range speedReport.Results {
			speedByID[r.MirrorID] = r
		}
	}
	for _, entry := range data.Mirrors {
		lr, latOK := latByID[entry.ID]
		sr, speedOK := speedByID[entry.ID]
		if !latOK && !speedOK {
			continue
		}
		entry.Baseline = mergeProbe(entry.Baseline, lr, latOK, sr, speedOK, now)
	}
	if data.Direct != nil {
		lr, latOK := latByID[core.DirectID]
		sr, speedOK := speedByID[core.DirectID]
		if latOK || speedOK {
			data.Direct.Baseline = mergeProbe(nil, lr, latOK, sr, speedOK, now)
		}
	}
}

func mergeProbe(previous *baseline, lat core.ProbeResult, latPresent bool, speed core.ProbeResult, speedPresent bool, now time.Time) *baseline {
	b := &baseline{Source: "mirrorgate-probe", CheckedAt: now}
	if latPresent && !lat.ProbedAt.IsZero() {
		b.CheckedAt = lat.ProbedAt
	}
	var notes []string
	if latPresent {
		if lat.OK {
			b.LatencyOK = true
			b.LatencyMS = lat.LatencyMS
			b.LatencyStatus = lat.StatusCode
		} else if lat.Skipped {
			b.LatencyError = "该镜像不支持延迟探测路径"
		} else {
			b.LatencyStatus = lat.StatusCode
			b.LatencyError = lat.Error
			notes = append(notes, "延迟探测失败: "+lat.Error)
		}
	}
	if speedPresent {
		switch {
		case speed.OK && speed.Fallback:
			// Raw-only/native mirrors cannot serve the archive speed probe and
			// are probed via the small latency resource instead.
			b.SpeedFallback = true
			if !b.LatencyOK && speed.LatencyMS > 0 {
				b.LatencyOK = true
				b.LatencyMS = speed.LatencyMS
				b.LatencyStatus = speed.StatusCode
			}
		case speed.OK:
			b.SpeedOK = true
			b.SpeedBps = speed.SpeedBps
			b.SpeedStatus = speed.StatusCode
		case speed.Skipped:
			b.SpeedError = "该镜像不支持速度探测路径"
		default:
			b.SpeedStatus = speed.StatusCode
			b.SpeedError = speed.Error
			notes = append(notes, "速度探测失败: "+speed.Error)
		}
	}
	b.OK = b.LatencyOK || b.SpeedOK
	switch {
	case b.OK && b.LatencyOK && (b.SpeedOK || b.SpeedFallback):
		b.Status = "ok"
		b.Reliability = 1
		if b.SpeedFallback {
			b.Reliability = 0.7
		}
	case b.OK:
		b.Status = "degraded"
		b.Reliability = 0.55
	case isThrottle(b.LatencyStatus) || isThrottle(b.SpeedStatus):
		b.Status = "throttled"
		b.Reliability = 0
	case b.LatencyError == "" && b.SpeedError == "":
		b.Status = "unknown"
		b.Reliability = 0
	default:
		b.Status = "failed"
		b.Reliability = 0
	}
	b.Note = strings.Join(notes, "；")
	if len(b.Note) > 240 {
		b.Note = b.Note[:240]
	}
	if !b.OK && previous != nil && previous.OK {
		// Keep provenance of an earlier observation without pretending it is current.
		if b.Note == "" {
			b.Note = "此前来源(" + previous.Source + ")曾标记可用；本次未通过"
		}
	}
	return b
}

func isThrottle(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusForbidden
}
