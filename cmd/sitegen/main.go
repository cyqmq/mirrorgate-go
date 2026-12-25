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
	OfflineSince any         `json:"offlineSince,omitempty"`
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
	Source        string                 `json:"source"`
	CheckedAt     time.Time              `json:"checkedAt"`
	OK            bool                   `json:"ok"`
	Status        string                 `json:"status"`                  // ok | degraded | throttled | failed | unknown
	Verification  string                 `json:"verification,omitempty"`  // single | multi
	VerifiedKinds []string               `json:"verifiedKinds,omitempty"` // kinds confirmed by multi-vantage probes
	KindResults   map[string]*kindResult `json:"kindResults,omitempty"`
	Partial       bool                   `json:"partial,omitempty"`
	Error         string                 `json:"error,omitempty"`
	ErrorKind     string                 `json:"errorKind,omitempty"`
	Cors          string                 `json:"cors,omitempty"` // yes | origin | no | unknown
	LatencyOK     bool                   `json:"latencyOk,omitempty"`
	LatencyMS     float64                `json:"latencyMs,omitempty"`
	LatencyStatus int                    `json:"latencyStatus,omitempty"`
	LatencyError  string                 `json:"latencyError,omitempty"`
	SpeedOK       bool                   `json:"speedOk,omitempty"`
	SpeedBps      float64                `json:"speedBps,omitempty"`
	SpeedStatus   int                    `json:"speedStatus,omitempty"`
	SpeedError    string                 `json:"speedError,omitempty"`
	SpeedFallback bool                   `json:"speedFallback,omitempty"`
	Reliability   float64                `json:"reliability,omitempty"`
	Note          string                 `json:"note,omitempty"`
	Regions       map[string]regionStats `json:"regions,omitempty"`
	RegionsKind   string                 `json:"regionsKind,omitempty"`
	Globalping    map[string]interface{} `json:"globalping,omitempty"`
}

type kindResult struct {
	Kind         string       `json:"kind"`
	Status       string       `json:"status"` // ok | degraded | throttled | failed | unknown
	OK           bool         `json:"ok"`
	Reachable    bool         `json:"reachable"`
	Throttled    bool         `json:"throttled"`
	LatencyMS    float64      `json:"latencyMs"`
	SpeedBps     float64      `json:"speedBps"`
	Error        string       `json:"error"`
	ErrorKind    string       `json:"errorKind"`
	Cors         string       `json:"cors,omitempty"`
	Source       string       `json:"source"`
	Verification string       `json:"verification"`
	CheckedAt    string       `json:"checkedAt,omitempty"`
	Monitor      *kindMonitor `json:"monitor,omitempty"`
}

// kindMonitor is the fresh single-point monitor observation kept alongside a
// multi-vantage kind verdict (never overwriting the authoritative verdict).
type kindMonitor struct {
	Status       string  `json:"status"`
	OK           bool    `json:"ok"`
	Throttled    bool    `json:"throttled"`
	LatencyMS    float64 `json:"latencyMs"`
	SpeedBps     float64 `json:"speedBps"`
	Error        string  `json:"error"`
	ErrorKind    string  `json:"errorKind"`
	Verification string  `json:"verification"`
	CheckedAt    string  `json:"checkedAt,omitempty"`
}

type regionStats struct {
	Probes      int     `json:"probes"`
	OK          int     `json:"ok"`
	Throttled   int     `json:"throttled"`
	Failed      int     `json:"failed"`
	Reliability float64 `json:"reliability"`
	LatencyMS   float64 `json:"latencyMs"`
	LatencyOK   bool    `json:"latencyOk"`
	SpeedBps    float64 `json:"speedBps"`
	SpeedOK     bool    `json:"speedOk"`
}

// rawKindResult decodes a monitor-station kindResults entry. Its `status` is
// either the HTTP status code (number) or, in already-merged baselines, a
// semantic status string; normKind accepts both, like apply-monitor-baseline.
type rawKindResult struct {
	Kind         string          `json:"kind"`
	Status       json.RawMessage `json:"status"`
	OK           *bool           `json:"ok"`
	Reachable    *bool           `json:"reachable"`
	Throttled    bool            `json:"throttled"`
	LatencyMS    float64         `json:"latencyMs"`
	SpeedBps     float64         `json:"speedBps"`
	Error        string          `json:"error"`
	ErrorKind    string          `json:"errorKind"`
	Cors         string          `json:"cors"`
	Source       string          `json:"source"`
	Verification string          `json:"verification"`
	CheckedAt    string          `json:"checkedAt"`
}

type probeSettings struct {
	TimeoutMS   int
	Concurrency int
	Bytes       int64
}

func main() {
	var (
		hiwikiURL       = flag.String("hiwiki-url", defaultHiwikiURL, "hiwiki mirror speeds endpoint")
		lifecycleURL    = flag.String("lifecycle-url", defaultLifecycleURL, "hiwiki mirror lifecycle endpoint")
		hiwikiFile      = flag.String("hiwiki-file", "", "optional local JSON file with hiwiki speed data (overrides -hiwiki-url; hiwiki serves Brotli, which Go's stdlib cannot decode)")
		lifecycleFile   = flag.String("lifecycle-file", "", "optional local JSON file with hiwiki lifecycle data")
		noLifecycle     = flag.Bool("no-lifecycle", false, "skip hiwiki lifecycle entirely (offline/reproducible builds)")
		offlineFile     = flag.String("offline-file", "", "optional JSON map of mirror id -> offlineSince timestamp (reproducible builds without lifecycle data)")
		fallbackPath    = flag.String("fallback", defaultFallbackPath, "snapshot used when the hiwiki endpoint is unavailable")
		outPath         = flag.String("out", defaultOutputPath, "output JSON path")
		workerOut       = flag.String("worker-out", "edge/src/mirrors.generated.js", "output ES module for the go. Worker (empty to skip)")
		doProbe         = flag.Bool("probe", true, "run MirrorGate latency/speed probes against candidates")
		timeoutMS       = flag.Int("probe-timeout-ms", 5000, "per-probe timeout in milliseconds")
		concurrency     = flag.Int("probe-concurrency", 8, "maximum concurrent probes")
		probeBytes      = flag.Int64("probe-bytes", 256*1024, "bytes sampled by speed probes")
		monitorBaseline = flag.String("monitor-baseline", "site/data/baseline.monitor.json", "monitor-station baseline JSON (map of mirror id -> baseline); empty to disable")
		monitorURL      = flag.String("monitor-baseline-url", "", "fetch the monitor baseline from this /api/baseline URL instead of the local file")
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
	if *offlineFile != "" {
		applyOfflineOverrides(data, *offlineFile)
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

// isMirrorOffline reports whether a mirror carries a non-empty offline marker.
// The marker may be a JSON number (commit-time epoch ms override) or a string
// (hiwiki lifecycle snapshot).
func isMirrorOffline(m *siteMirror) bool {
	if m == nil || m.OfflineSince == nil {
		return false
	}
	switch v := m.OfflineSince.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case json.RawMessage:
		return len(strings.TrimSpace(string(v))) > 0 && strings.TrimSpace(string(v)) != "null"
	default:
		return true
	}
}

// applyOfflineOverrides restores manual offline markers in reproducible
// (-no-lifecycle) builds. The override file is a JSON map of mirror id ->
// offlineSince (e.g. {"hi-gh-acmsz-top": 1798176000000}). Values are kept as
// raw JSON so numeric markers stay numbers in the published snapshot.
func applyOfflineOverrides(data *siteData, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: reading offline overrides %s: %v\n", path, err)
		return
	}
	var overrides map[string]json.RawMessage
	if err := json.Unmarshal(raw, &overrides); err != nil {
		fmt.Fprintf(os.Stderr, "sitegen: WARNING: parsing offline overrides %s: %v\n", path, err)
		return
	}
	applied := 0
	for _, m := range data.Mirrors {
		v, ok := overrides[m.ID]
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		m.OfflineSince = v
		applied++
	}
	fmt.Fprintf(os.Stderr, "sitegen: applied %d offline overrides from %s\n", applied, path)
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
	ID          string                   `json:"id"`
	Source      string                   `json:"source"`
	CheckedAt   int64                    `json:"checkedAt"` // epoch ms
	Status      string                   `json:"status"`    // ok | degraded | throttled | failed | unknown
	Partial     bool                     `json:"partial"`
	Error       string                   `json:"error"`
	ErrorKind   string                   `json:"errorKind"`
	Note        string                   `json:"note"`
	LatencyMS   float64                  `json:"latencyMs"`
	SpeedBps    float64                  `json:"speedBps"`
	Reliability float64                  `json:"reliability"`
	KindResults map[string]rawKindResult `json:"kindResults"`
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
		if isMirrorOffline(m) {
			continue
		}
		e, ok := entries[m.ID]
		if !ok || e.Status == "" {
			continue
		}
		m.Baseline = monitorBaselineFor(e, m.Baseline)
		applied++
	}
	fmt.Fprintf(os.Stderr, "sitegen: monitor baseline applied to %d/%d mirrors\n", applied, len(data.Mirrors))
}

var kindOrder = []string{"raw", "release", "archive", "web", "git", "gist", "codeload"}

// softKind reports whether a kind is a "bonus" capability (repository/git/gist
// pages). It is measured for per-kind routing (kindStatus) but must never drag
// the mirror's overall download status down: a mirror that 404s repo pages
// while serving downloads fine stays "ok" overall.
func softKind(k string) bool {
	return k == "web" || k == "git" || k == "gist"
}

// corsValue keeps only real browser-CORS evidence (yes/origin/no). "unknown" is
// treated as no evidence so a baseline without CORS data emits no cors field,
// keeping the published shape stable until the monitor has measured it.
func corsValue(c string) string {
	if c == "yes" || c == "origin" || c == "no" {
		return c
	}
	return ""
}

func isAvailableStatus(s string) bool { return s == "ok" || s == "degraded" }

func boolRef(v bool) *bool { return &v }

func isoFromMillis(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func rawStatusString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

// normKind ports apply-monitor-baseline.mjs normKind: accept both live monitor
// kind results (HTTP code in `status`) and already-merged semantic statuses.
func normKind(kind string, r *rawKindResult, defaultSource, defaultVerification string) *kindResult {
	if r == nil {
		return nil
	}
	status := rawStatusString(r.Status)
	if status == "" {
		switch {
		case r.Throttled:
			status = "throttled"
		case r.OK != nil && *r.OK:
			status = "ok"
		default:
			status = "failed"
		}
	}
	okFlag := isAvailableStatus(status) && (r.OK == nil || *r.OK)
	reachable := status != "failed"
	if r.Reachable != nil {
		reachable = *r.Reachable
	}
	source := r.Source
	if source == "" {
		source = defaultSource
	}
	verification := r.Verification
	if verification == "" {
		verification = defaultVerification
	}
	return &kindResult{
		Kind:         kind,
		Status:       status,
		OK:           okFlag,
		Reachable:    reachable,
		Throttled:    r.Throttled || status == "throttled",
		LatencyMS:    r.LatencyMS,
		SpeedBps:     r.SpeedBps,
		Error:        r.Error,
		ErrorKind:    r.ErrorKind,
		Cors:         corsValue(r.Cors),
		Source:       source,
		Verification: verification,
		CheckedAt:    r.CheckedAt,
	}
}

// monitorKinds ports apply-monitor-baseline.mjs monitorKinds: live entries
// carry per-kind results; legacy entries only have a single raw verdict.
func monitorKinds(entry monitorBaselineEntry) map[string]*kindResult {
	out := map[string]*kindResult{}
	if len(entry.KindResults) > 0 {
		for kind := range entry.KindResults {
			r := entry.KindResults[kind]
			out[kind] = normKind(kind, &r, "monitor", "single")
		}
		return out
	}
	statusJSON, _ := json.Marshal(entry.Status)
	raw := rawKindResult{
		Status:    statusJSON,
		OK:        boolRef(entry.Status == "ok"),
		Reachable: boolRef(entry.Status != "failed"),
		Throttled: entry.Status == "throttled",
		LatencyMS: entry.LatencyMS,
		SpeedBps:  entry.SpeedBps,
		Error:     entry.Error,
		ErrorKind: entry.ErrorKind,
	}
	if r := normKind("raw", &raw, "monitor", "single"); r != nil {
		out["raw"] = r
	}
	return out
}

func mapFloat(m map[string]interface{}, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

type gpVerdict struct {
	Status      string
	OK          bool
	Throttled   float64
	Failed      float64
	Probes      float64
	Reliability float64
}

func globalpingVerdict(prev *baseline) *gpVerdict {
	if prev == nil || prev.Globalping == nil {
		return nil
	}
	probes, _ := mapFloat(prev.Globalping, "probes")
	if probes <= 0 {
		return nil
	}
	okN, _ := mapFloat(prev.Globalping, "ok")
	thr, _ := mapFloat(prev.Globalping, "throttled")
	failed, _ := mapFloat(prev.Globalping, "failed")
	rel, hasRel := mapFloat(prev.Globalping, "reliability")
	if !hasRel {
		rel = okN / probes
	}
	v := &gpVerdict{Probes: probes, Throttled: thr, Failed: failed, Reliability: rel}
	switch {
	case thr/probes >= 0.5:
		v.Status, v.OK = "throttled", false
	case rel < 0.5:
		v.Status, v.OK = "failed", false
	case rel < 0.8:
		v.Status, v.OK = "degraded", true
	default:
		v.Status, v.OK = "ok", true
	}
	return v
}

func regionAggregate(regions map[string]regionStats) (latencyMs, speedBps float64) {
	var latSum, latW, speedSum, speedW float64
	for _, rg := range regions {
		w := float64(rg.Probes)
		if w == 0 {
			w = float64(rg.OK)
		}
		if w == 0 {
			w = 1
		}
		if rg.LatencyOK && rg.LatencyMS > 0 {
			latSum += rg.LatencyMS * w
			latW += w
		}
		if rg.SpeedOK && rg.SpeedBps > 0 {
			speedSum += rg.SpeedBps * w
			speedW += w
		}
	}
	if latW > 0 {
		latencyMs = latSum / latW
	}
	if speedW > 0 {
		speedBps = speedSum / speedW
	}
	return
}

// prevKinds ports apply-monitor-baseline.mjs prevKinds: previous per-kind
// results stay; Globalping regions/globalping stats describe archive.
func prevKinds(prev *baseline) map[string]*kindResult {
	out := map[string]*kindResult{}
	if prev == nil {
		return out
	}
	if prev.KindResults != nil {
		for kind := range prev.KindResults {
			kr := prev.KindResults[kind]
			if kr == nil {
				continue
			}
			defSource := kr.Source
			if defSource == "" {
				defSource = prev.Source
			}
			if defSource == "" {
				defSource = "globalping"
			}
			defVer := kr.Verification
			if defVer == "" {
				if prev.Source == "globalping" {
					defVer = "multi"
				} else {
					defVer = "single"
				}
			}
			statusJSON, _ := json.Marshal(kr.Status)
			out[kind] = normKind(kind, &rawKindResult{
				Kind: kr.Kind, Status: statusJSON, OK: boolRef(kr.OK), Reachable: boolRef(kr.Reachable),
				Throttled: kr.Throttled, LatencyMS: kr.LatencyMS, SpeedBps: kr.SpeedBps,
				Error: kr.Error, ErrorKind: kr.ErrorKind, Source: kr.Source, Verification: kr.Verification, CheckedAt: kr.CheckedAt,
			}, defSource, defVer)
		}
	}
	hasRegions := len(prev.Regions) > 0
	gpEvidence := prev.Source == "globalping" || prev.RegionsKind == "archive" || len(prev.Globalping) > 0
	if gpEvidence && hasRegions && out["archive"] == nil {
		verdict := globalpingVerdict(prev)
		if verdict == nil {
			okFlag := isAvailableStatus(prev.Status)
			if prev.Status != "ok" && prev.Status != "degraded" && prev.Status != "unknown" {
				okFlag = false
			}
			status := prev.Status
			if status == "" {
				status = "unknown"
			}
			verdict = &gpVerdict{Status: status, OK: okFlag, Reliability: prev.Reliability}
			if status == "throttled" {
				verdict.Throttled = 1
			}
			if status == "failed" {
				verdict.Failed = 1
			}
		}
		lat, spd := regionAggregate(prev.Regions)
		if lat == 0 {
			if r, ok := prev.Regions["全国"]; ok && r.LatencyMS > 0 {
				lat = r.LatencyMS
			}
		}
		if spd == 0 {
			if r, ok := prev.Regions["全国"]; ok && r.SpeedBps > 0 {
				spd = r.SpeedBps
			}
		}
		throttled := verdict.Throttled > 0 && verdict.Probes > 0 && verdict.Throttled/verdict.Probes >= 0.5
		errText := ""
		if verdict.Status == "failed" {
			errText = prev.Note
			if errText == "" {
				errText = "多视点探测失败"
			}
		}
		statusJSON, _ := json.Marshal(verdict.Status)
		out["archive"] = normKind("archive", &rawKindResult{
			Status: statusJSON, OK: boolRef(verdict.OK), Reachable: boolRef(isAvailableStatus(verdict.Status) || verdict.Status == "throttled"),
			Throttled: throttled, LatencyMS: lat, SpeedBps: spd, Error: errText,
		}, "globalping", "multi")
	}
	return out
}

func kindCheckedAt(entry monitorBaselineEntry) string {
	if entry.CheckedAt > 0 {
		return isoFromMillis(entry.CheckedAt)
	}
	return ""
}

func mergeKind(prevK, monK *kindResult, entry monitorBaselineEntry) *kindResult {
	if prevK != nil && prevK.Verification == "multi" {
		merged := *prevK
		if merged.LatencyMS <= 0 && monK != nil {
			merged.LatencyMS = monK.LatencyMS
		}
		if merged.SpeedBps <= 0 && monK != nil {
			merged.SpeedBps = monK.SpeedBps
		}
		if !prevK.OK {
			if merged.ErrorKind == "" && monK != nil {
				merged.ErrorKind = monK.ErrorKind
			}
			if merged.Error == "" && monK != nil {
				merged.Error = monK.Error
			}
		}
		if monK != nil {
			merged.Monitor = &kindMonitor{
				Status: monK.Status, OK: monK.OK, Throttled: monK.Throttled,
				LatencyMS: monK.LatencyMS, SpeedBps: monK.SpeedBps,
				Error: monK.Error, ErrorKind: monK.ErrorKind, Verification: "single",
				CheckedAt: kindCheckedAt(entry),
			}
		}
		return &merged
	}
	if monK != nil {
		merged := *monK
		merged.CheckedAt = kindCheckedAt(entry)
		return &merged
	}
	return prevK
}

// overallFromKinds ports apply-monitor-baseline.mjs overallFromKinds: derive
// the top-level status from every measured kind, mark partial availability and
// keep single-vs-multi verification honest.
func overallFromKinds(kindResults map[string]*kindResult, entry monitorBaselineEntry, prev *baseline) *baseline {
	kinds := make([]string, 0, len(kindResults))
	for k := range kindResults {
		kinds = append(kinds, k)
	}
	// Soft kinds (web/git/gist pages) are excluded from the overall download
	// status; they only participate in per-kind routing via kindStatus.
	primary := kinds[:0]
	for _, k := range kinds {
		if !softKind(k) {
			primary = append(primary, k)
		}
	}
	if len(primary) > 0 {
		kinds = primary
	}
	orderOf := func(k string) int {
		for i, o := range kindOrder {
			if o == k {
				return i
			}
		}
		return 99
	}
	sort.Slice(kinds, func(i, j int) bool {
		oi, oj := orderOf(kinds[i]), orderOf(kinds[j])
		if oi != oj {
			return oi < oj
		}
		return kinds[i] < kinds[j]
	})
	vals := make([]*kindResult, 0, len(kinds))
	available, allThrottled, allMulti := 0, len(kinds) > 0, len(kinds) > 0
	for _, k := range kinds {
		v := kindResults[k]
		vals = append(vals, v)
		if v.OK {
			available++
		}
		if !(v.Throttled || v.Status == "throttled") {
			allThrottled = false
		}
		if v.Verification != "multi" {
			allMulti = false
		}
	}
	allAvailable := len(vals) > 0 && available == len(vals)
	anyAvailable := available > 0
	partial := anyAvailable && !allAvailable

	status, note, errText, errorKind := "", "", "", ""
	switch {
	case allAvailable:
		var degradedKinds []string
		for _, k := range kinds {
			if kindResults[k].Status != "ok" {
				degradedKinds = append(degradedKinds, k)
			}
		}
		if len(degradedKinds) > 0 {
			status = "degraded"
			d := kindResults[degradedKinds[0]]
			note = d.Error
			if note == "" {
				note = "部分探针不可用（" + strings.Join(degradedKinds, "、") + "）"
			}
		} else {
			status = "ok"
		}
	case anyAvailable:
		status = "degraded"
		var badKinds []string
		for _, k := range kinds {
			if !kindResults[k].OK {
				badKinds = append(badKinds, k)
			}
		}
		note = "部分可用（" + strings.Join(badKinds, "、") + " 不可用）"
		bad := kindResults[badKinds[0]]
		errText = bad.Error
		if errText == "" {
			errText = note
		}
		errorKind = bad.ErrorKind
		if errorKind == "" {
			errorKind = "partial"
		}
	default:
		if allThrottled {
			status = "throttled"
		} else {
			status = "failed"
		}
		var bad *kindResult
		for _, v := range vals {
			if v.Error != "" {
				bad = v
				break
			}
		}
		if bad == nil && len(vals) > 0 {
			bad = vals[0]
		}
		if bad != nil {
			errText = bad.Error
			errorKind = bad.ErrorKind
		}
		note = errText
	}

	primaryKind := ""
	if partial {
		for _, k := range kinds {
			if kindResults[k].OK {
				primaryKind = k
				break
			}
		}
	} else if _, ok := kindResults["raw"]; ok {
		primaryKind = "raw"
	} else {
		for _, k := range kinds {
			if kindResults[k].OK {
				primaryKind = k
				break
			}
		}
		if primaryKind == "" && len(kinds) > 0 {
			primaryKind = kinds[0]
		}
	}
	var metric *kindResult
	if primaryKind != "" {
		metric = kindResults[primaryKind]
	}
	var latencyMs, speedBps float64
	if metric != nil {
		latencyMs = metric.LatencyMS
		speedBps = metric.SpeedBps
		if latencyMs <= 0 && metric.Kind == "archive" && prev != nil {
			if r, ok := prev.Regions["全国"]; ok && r.LatencyMS > 0 {
				latencyMs = r.LatencyMS
			}
		}
	}

	// When every kind came from Globalping's multi-vantage measurement, the
	// top-level source is globalping even though the overlay entry source is
	// the monitor (the monitor observation is kept only inside kind.monitor).
	allGlobalping := len(vals) > 0
	for _, v := range vals {
		if v.Source != "globalping" {
			allGlobalping = false
			break
		}
	}
	source := entry.Source
	if allGlobalping {
		source = "globalping"
	} else if source == "" {
		source = "monitor"
	}
	verifiedKinds := []string{}
	for _, k := range kinds {
		if kindResults[k].Verification == "multi" {
			verifiedKinds = append(verifiedKinds, k)
		}
	}
	reliability := 0.0
	if status == "ok" {
		reliability = 1
	} else if status == "degraded" {
		reliability = 0.5
	}
	// Best browser-CORS signal across measured kinds (yes > origin > no). No
	// evidence ("unknown") emits no cors field so the shape stays stable.
	bestCors := ""
	for _, v := range kindResults {
		c := corsValue(v.Cors)
		if c == "yes" {
			bestCors = "yes"
			break
		}
		if c == "origin" && bestCors != "yes" {
			bestCors = "origin"
		} else if c == "no" && bestCors == "" {
			bestCors = "no"
		}
	}
	b := &baseline{
		Source:        source,
		OK:            status == "ok",
		Status:        status,
		Verification:  "single",
		VerifiedKinds: verifiedKinds,
		KindResults:   kindResults,
		Partial:       partial,
		Cors:          bestCors,
		LatencyOK:     isAvailableStatus(status) && latencyMs > 0,
		LatencyMS:     latencyMs,
		Reliability:   reliability,
	}
	if allMulti {
		b.Verification = "multi"
	}
	if speedBps > 0 && isAvailableStatus(status) {
		b.SpeedOK = true
		b.SpeedBps = speedBps
	}
	if errText != "" {
		b.Error = errText
	}
	if errorKind != "" {
		b.ErrorKind = errorKind
	}
	if note != "" {
		b.Note = note
	}
	if entry.CheckedAt > 0 {
		b.CheckedAt = time.UnixMilli(entry.CheckedAt).UTC()
	}
	if prev != nil && len(prev.Regions) > 0 {
		b.Regions = prev.Regions
		b.RegionsKind = "archive"
	}
	if prev != nil && len(prev.Globalping) > 0 {
		gp := make(map[string]interface{}, len(prev.Globalping)+1)
		for k, v := range prev.Globalping {
			gp[k] = v
		}
		gp["kind"] = "archive"
		b.Globalping = gp
	}
	return b
}

func monitorBaselineFor(entry monitorBaselineEntry, prev *baseline) *baseline {
	merged := map[string]*kindResult{}
	mon := monitorKinds(entry)
	gp := prevKinds(prev)
	seen := map[string]bool{}
	for k := range gp {
		seen[k] = true
	}
	for k := range mon {
		seen[k] = true
	}
	for kind := range seen {
		k := mergeKind(gp[kind], mon[kind], entry)
		if k != nil {
			merged[kind] = k
		}
	}
	return overallFromKinds(merged, entry, prev)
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
		if isMirrorOffline(entry) {
			continue
		}
		if entry.probeMirror.ID != "" {
			cores = append(cores, entry.probeMirror)
		}
	}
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
		if isMirrorOffline(entry) {
			continue
		}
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

// probeErrorKind classifies a failed probe so DNS/blocked/timeout/http
// outcomes stay distinguishable in kindResults.
func probeErrorKind(res core.ProbeResult) string {
	if res.Skipped {
		return "unsupported"
	}
	if isThrottle(res.StatusCode) {
		return "throttled"
	}
	if res.StatusCode > 0 {
		return "http"
	}
	msg := strings.ToLower(res.Error)
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "超时") || strings.Contains(msg, "deadline") {
		return "timeout"
	}
	return "network"
}

func probeKindResult(kind string, mode string, res core.ProbeResult) *kindResult {
	k := &kindResult{Kind: kind, Source: "mirrorgate-probe", Verification: "single"}
	switch {
	case res.Skipped:
		k.Status = "unknown"
		k.Reachable = false
		k.Error = "该镜像不支持" + mode + "探测路径"
		k.ErrorKind = "unsupported"
	case res.OK:
		k.Status = "ok"
		k.OK = true
		k.Reachable = true
		k.LatencyMS = res.LatencyMS
		k.SpeedBps = res.SpeedBps
	case isThrottle(res.StatusCode):
		k.Status = "throttled"
		k.Reachable = true
		k.Throttled = true
		k.Error = res.Error
		if k.Error == "" {
			k.Error = fmt.Sprintf("HTTP %d（被限流/拒绝）", res.StatusCode)
		}
		k.ErrorKind = "throttled"
	default:
		k.Status = "failed"
		k.Reachable = res.StatusCode > 0
		k.Error = res.Error
		if k.Error == "" && res.StatusCode > 0 {
			k.Error = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		if k.Error == "" {
			k.Error = "探测失败"
		}
		k.ErrorKind = probeErrorKind(res)
	}
	return k
}

func mergeProbe(previous *baseline, lat core.ProbeResult, latPresent bool, speed core.ProbeResult, speedPresent bool, now time.Time) *baseline {
	checkedAt := now
	if latPresent && !lat.ProbedAt.IsZero() {
		checkedAt = lat.ProbedAt
	}
	checkedAt = checkedAt.UTC()

	// Latency uses the fixed raw sample; the speed sample exercises the
	// release/archive route. Record them as separate single-point kinds so a
	// working archive route never hides a broken raw route (and vice versa).
	kindResults := map[string]*kindResult{}
	if latPresent {
		kindResults["raw"] = probeKindResult("raw", "延迟", lat)
	}
	fallback := false
	if speedPresent {
		if speed.OK && speed.Fallback {
			// The mirror cannot serve the speed route; the engine fell back to
			// the raw latency sample. Keep that explicit instead of claiming an
			// archive result that was never measured.
			fallback = true
		} else {
			kindResults["archive"] = probeKindResult("archive", "速度", speed)
		}
	}
	entry := monitorBaselineEntry{Source: "mirrorgate-probe", CheckedAt: checkedAt.UnixMilli()}
	b := overallFromKinds(kindResults, entry, nil)
	if fallback {
		b.SpeedFallback = true
		if b.Status == "ok" {
			b.Reliability = 0.7
		}
		if speed.LatencyMS > 0 {
			b.LatencyMS = speed.LatencyMS
		}
	}
	// Keep provenance when a previously usable baseline failed this pass.
	if !b.OK && previous != nil && previous.OK && b.Note == "" {
		b.Note = "此前来源(" + previous.Source + ")曾标记可用；本次未通过"
	}
	return b
}

func isThrottle(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusForbidden
}
