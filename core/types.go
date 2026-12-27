// Package core implements MirrorGate's GitHub mirror registry, probing,
// health tracking, URL rewriting and routing engine.
package core

import (
	"errors"
	"net/http"
	"time"
)

// Version is the semantic version of the MirrorGate module.
const Version = "1.0.0"

// DirectID is the reserved mirror ID used for the official GitHub endpoints.
const DirectID = "direct"

// URL kinds. A kind describes how a GitHub URL is used, which in turn drives
// auto strategy selection and mirror route eligibility.
const (
	KindRelease  = "release"
	KindArchive  = "archive"
	KindRaw      = "raw"
	KindGit      = "git"
	KindWeb      = "web"
	KindGist     = "gist"
	KindCodeload = "codeload"
	KindAPI      = "api"
	KindOther    = "other"
)

// Routing strategies.
const (
	StrategyAuto        = "auto"
	StrategyLatency     = "latency"
	StrategySpeed       = "speed"
	StrategyBalanced    = "balanced"
	StrategyReliability = "reliability"
	StrategyPriority    = "priority"
	StrategyRoundRobin  = "round_robin"
	StrategySticky      = "sticky"
	StrategyDirectOnly  = "direct_only"
)

// Probe modes.
const (
	ProbeModeLatency = "latency"
	ProbeModeSpeed   = "speed"
)

// Sentinel errors. Use errors.Is to test them.
var (
	ErrInvalidURL       = errors.New("invalid url")
	ErrInvalidConfig    = errors.New("invalid config")
	ErrUnknownStrategy  = errors.New("unknown strategy")
	ErrMirrorNotFound   = errors.New("mirror not found")
	ErrNoRoute          = errors.New("no eligible route")
	ErrNotFound         = errors.New("resource not found")
	ErrUnauthorized     = errors.New("unauthorized")
	ErrChecksumMismatch = errors.New("sha256 mismatch")
	ErrInvalidMirror    = errors.New("invalid mirror definition")
	ErrConflict         = errors.New("conflict")
)

// Fixed probe samples committed in this repository (samples/). Browser
// probing and baseline probes reuse the same tiny latency file and 512 KiB
// speed file through each mirror, instead of the pasted link's path.
const (
	DefaultLatencyProbeURL = "https://raw.githubusercontent.com/cyqmq/mirrorgate/main/samples/probe-latency.txt"
	DefaultSpeedProbeURL   = "https://raw.githubusercontent.com/cyqmq/mirrorgate/main/samples/probe-speed.bin"
)

// Default tuning values.
const (
	DefaultProbeBytes       = 512 * 1024
	DefaultProbeTimeoutMS   = 8000
	DefaultProbeConcurrency = 6
	DefaultProbeTTLSeconds  = 600
	DefaultFailureThreshold = 2
	DefaultCooldownSeconds  = 60
	DefaultMaxCooldownSecs  = 900
	DefaultEWMA             = 0.4
	DefaultLatencySamples   = 1
	MaxProbeSamples         = 5
	MaxProbeBytes           = 32 * 1024 * 1024
	latencyProbeReadLimit   = 4096
)

// ProbeConfig controls synthetic latency/throughput probing.
type ProbeConfig struct {
	// Mode is the default probe mode: "latency" or "speed".
	Mode string `json:"mode,omitempty"`
	// LatencyURL is a small file used by latency probes.
	LatencyURL string `json:"latencyUrl,omitempty"`
	// SpeedURL is a larger file downloaded (Range) by speed probes.
	SpeedURL string `json:"speedUrl,omitempty"`
	// Bytes is how many bytes of SpeedURL are sampled.
	Bytes int64 `json:"bytes,omitempty"`
	// TimeoutMS is the per-sample timeout.
	TimeoutMS int `json:"timeoutMs,omitempty"`
	// Concurrency bounds parallel probes.
	Concurrency int `json:"concurrency,omitempty"`
	// Samples is the number of samples per mirror; all must succeed.
	Samples int `json:"samples,omitempty"`
	// TTLSeconds is how long cached probe data stays fresh.
	TTLSeconds int `json:"ttlSeconds,omitempty"`
	// FailureThreshold is the number of consecutive failures before a circuit opens.
	FailureThreshold int `json:"failureThreshold,omitempty"`
	// CooldownSeconds is the base circuit cooldown; it doubles on repeated failures.
	CooldownSeconds int `json:"cooldownSeconds,omitempty"`
	// MaxCooldownSeconds caps circuit cooldown (and Retry-After).
	MaxCooldownSeconds int `json:"maxCooldownSeconds,omitempty"`
	// EWMA is the smoothing factor (0..1) for latency, speed and reliability.
	EWMA float64 `json:"ewma,omitempty"`
	// AutoProbe enables automatic probing before score-based routing.
	AutoProbe *bool `json:"autoProbe,omitempty"`
}

// ResolvedProbeConfig is the normalized probe configuration.
type ResolvedProbeConfig struct {
	Mode               string  `json:"mode"`
	LatencyURL         string  `json:"latencyUrl"`
	SpeedURL           string  `json:"speedUrl"`
	Bytes              int64   `json:"bytes"`
	TimeoutMS          int     `json:"timeoutMs"`
	Concurrency        int     `json:"concurrency"`
	Samples            int     `json:"samples"`
	TTLSeconds         int     `json:"ttlSeconds"`
	FailureThreshold   int     `json:"failureThreshold"`
	CooldownSeconds    int     `json:"cooldownSeconds"`
	MaxCooldownSeconds int     `json:"maxCooldownSeconds"`
	EWMA               float64 `json:"ewma"`
	AutoProbe          bool    `json:"autoProbe"`
}

// Config is the engine configuration. It is JSON-friendly so the same shape
// can be used by the CLI, the C ABI, gomobile bindings and host applications.
type Config struct {
	// DisableBuiltin prevents loading the embedded mirror catalog.
	DisableBuiltin bool `json:"disableBuiltin,omitempty"`
	// Mirrors are merged into the registry. A definition with the same ID as a
	// built-in replaces that entry; new IDs are appended.
	Mirrors []Mirror `json:"mirrors,omitempty"`
	// EnableDirect controls whether github.com itself participates in routing
	// and probing. It defaults to true. Non-GitHub URLs always pass through.
	EnableDirect *bool `json:"enableDirect,omitempty"`
	// AllowInsecure permits plain http:// mirror templates (not recommended).
	AllowInsecure bool `json:"allowInsecure,omitempty"`
	// InsecureTLS disables TLS certificate verification (testing only).
	InsecureTLS bool `json:"insecureTLS,omitempty"`
	// DefaultStrategy is used when RouteOptions.Strategy is empty. Default "auto".
	DefaultStrategy string `json:"defaultStrategy,omitempty"`
	// StateFile enables persistence of health/probe state as JSON.
	StateFile string `json:"stateFile,omitempty"`
	// UserAgent overrides the outbound User-Agent.
	UserAgent string `json:"userAgent,omitempty"`
	// HTTPProxy is an optional proxy URL (http/https/socks5) used for outbound requests.
	HTTPProxy string `json:"httpProxy,omitempty"`
	// AllowRemoteCatalog enables fetching a signed remote mirror catalog.
	// Default false: only the embedded catalog + local overrides are used.
	AllowRemoteCatalog bool `json:"allowRemoteCatalog,omitempty"`
	// CatalogURLs are candidate URLs for the signed catalog, tried in order
	// (e.g. https://ms.example.com/api/catalog and a GitHub Releases asset).
	CatalogURLs []string `json:"catalogUrls,omitempty"`
	// CatalogChannel selects the catalog channel (default "stable").
	CatalogChannel string `json:"catalogChannel,omitempty"`
	// CatalogCacheFile caches the last verified remote catalog on disk
	// (defaults to "<stateFile>.catalog.json" when StateFile is set).
	CatalogCacheFile string `json:"catalogCacheFile,omitempty"`
	// Probe holds probe tuning.
	Probe ProbeConfig `json:"probe,omitempty"`
	// Transport optionally replaces the HTTP transport (useful for tests or
	// custom networking). It is ignored by JSON serialization.
	Transport http.RoundTripper `json:"-"`
}

// ResolvedConfig is the fully normalized engine configuration.
type ResolvedConfig struct {
	DisableBuiltin     bool                `json:"disableBuiltin"`
	EnableDirect       bool                `json:"enableDirect"`
	AllowInsecure      bool                `json:"allowInsecure"`
	InsecureTLS        bool                `json:"insecureTLS"`
	DefaultStrategy    string              `json:"defaultStrategy"`
	StateFile          string              `json:"stateFile,omitempty"`
	UserAgent          string              `json:"userAgent"`
	AllowRemoteCatalog bool                `json:"allowRemoteCatalog"`
	CatalogURLs        []string            `json:"catalogUrls,omitempty"`
	CatalogChannel     string              `json:"catalogChannel,omitempty"`
	CatalogCacheFile   string              `json:"catalogCacheFile,omitempty"`
	Probe              ResolvedProbeConfig `json:"probe"`
}

// Caps describes what a mirror can actually do, complementing the URL kinds.
// Browse distinguishes a full-site mirror (can proxy HTML pages) from a
// prefix-only proxy; API marks API acceleration; Clone marks Smart HTTP.
type Caps struct {
	Raw       bool `json:"raw,omitempty"`
	Downloads bool `json:"downloads,omitempty"`
	Clone     bool `json:"clone,omitempty"`
	API       bool `json:"api,omitempty"`
	Browse    bool `json:"browse,omitempty"`
}

// IsZero reports whether no capability is declared.
func (c Caps) IsZero() bool {
	return !c.Raw && !c.Downloads && !c.Clone && !c.API && !c.Browse
}

// Or returns the union of two capability sets.
func (c Caps) Or(o Caps) Caps {
	return Caps{
		Raw:       c.Raw || o.Raw,
		Downloads: c.Downloads || o.Downloads,
		Clone:     c.Clone || o.Clone,
		API:       c.API || o.API,
		Browse:    c.Browse || o.Browse,
	}
}

// MirrorRoute maps one or more URL kinds to a target URL template.
type MirrorRoute struct {
	Kinds    []string `json:"kinds"`
	Template string   `json:"template"`
	Caps     Caps     `json:"caps,omitempty"`
}

// Mirror describes one GitHub acceleration endpoint (or a native mirror).
type Mirror struct {
	ID             string        `json:"id"`
	Name           string        `json:"name,omitempty"`
	Homepage       string        `json:"homepage,omitempty"`
	Priority       int           `json:"priority,omitempty"`
	Weight         float64       `json:"weight,omitempty"`
	AllowSensitive bool          `json:"allowSensitive,omitempty"`
	Disabled       bool          `json:"disabled,omitempty"`
	Tags           []string      `json:"tags,omitempty"`
	Caps           Caps          `json:"caps,omitempty"`
	Routes         []MirrorRoute `json:"routes"`
}

// ProbeOptions customizes an explicit probe run.
type ProbeOptions struct {
	Mode        string   `json:"mode,omitempty"`
	Bytes       int64    `json:"bytes,omitempty"`
	TimeoutMS   int      `json:"timeoutMs,omitempty"`
	Concurrency int      `json:"concurrency,omitempty"`
	Samples     int      `json:"samples,omitempty"`
	MirrorIDs   []string `json:"mirrorIds,omitempty"`
	// URL overrides the probe target for both modes. Mirrors rewrite it using
	// their templates; placeholder-based templates may not be usable.
	URL string `json:"url,omitempty"`
}

// ProbeResult is the outcome of probing one mirror.
type ProbeResult struct {
	MirrorID   string    `json:"mirrorId"`
	MirrorName string    `json:"mirrorName"`
	Direct     bool      `json:"direct,omitempty"`
	Mode       string    `json:"mode"`
	TargetURL  string    `json:"targetUrl"`
	OK         bool      `json:"ok"`
	StatusCode int       `json:"statusCode,omitempty"`
	LatencyMS  float64   `json:"latencyMs,omitempty"`
	TotalMS    float64   `json:"totalMs,omitempty"`
	Bytes      int64     `json:"bytes,omitempty"`
	SpeedBps   float64   `json:"speedBps,omitempty"`
	Samples    int       `json:"samples"`
	Fallback   bool      `json:"fallback,omitempty"` // speed probe fell back to latency probe
	Skipped    bool      `json:"skipped,omitempty"`  // mirror has no route for the probe URL
	Error      string    `json:"error,omitempty"`
	ProbedAt   time.Time `json:"probedAt"`

	retryAfter time.Duration
}

// ProbeReport summarizes a probe run.
type ProbeReport struct {
	Mode       string        `json:"mode"`
	ProbeURL   string        `json:"probeUrl"`
	StartedAt  time.Time     `json:"startedAt"`
	DurationMS float64       `json:"durationMs"`
	OKCount    int           `json:"okCount"`
	Total      int           `json:"total"`
	Best       string        `json:"best,omitempty"`
	Results    []ProbeResult `json:"results"`
}

// MirrorHealth is the EWMA health record kept per mirror (including "direct").
type MirrorHealth struct {
	MirrorID            string    `json:"mirrorId"`
	Probes              int       `json:"probes"`
	Successes           int       `json:"successes"`
	LastMode            string    `json:"lastMode,omitempty"`
	Available           bool      `json:"available"`
	LatencyValid        bool      `json:"latencyValid"`
	SpeedValid          bool      `json:"speedValid"`
	LatencyMS           float64   `json:"latencyMs,omitempty"`
	SpeedBps            float64   `json:"speedBps,omitempty"`
	Reliability         float64   `json:"reliability"`
	ConsecutiveFailures int       `json:"consecutiveFailures"`
	CircuitLevel        int       `json:"circuitLevel"`
	CircuitOpenUntil    time.Time `json:"circuitOpenUntil,omitempty"`
	LastStatusCode      int       `json:"lastStatusCode,omitempty"`
	LastError           string    `json:"lastError,omitempty"`
	LastProbedAt        time.Time `json:"lastProbedAt,omitempty"`
	LastSuccessAt       time.Time `json:"lastSuccessAt,omitempty"`
	LastOutcomeAt       time.Time `json:"lastOutcomeAt,omitempty"`
}

// ScoreBreakdown holds normalized [0,1] scoring components of a candidate.
type ScoreBreakdown struct {
	Latency     float64 `json:"latency"`
	Speed       float64 `json:"speed"`
	Reliability float64 `json:"reliability"`
	Priority    float64 `json:"priority"`
}

// Candidate is one eligible or excluded target in a routing decision.
type Candidate struct {
	Rank        int            `json:"rank"`
	MirrorID    string         `json:"mirrorId"`
	MirrorName  string         `json:"mirrorName"`
	Direct      bool           `json:"direct,omitempty"`
	URL         string         `json:"url"`
	Score       float64        `json:"score"`
	Eligible    bool           `json:"eligible"`
	Reason      string         `json:"reason,omitempty"`
	LatencyMS   float64        `json:"latencyMs,omitempty"`
	SpeedBps    float64        `json:"speedBps,omitempty"`
	Reliability float64        `json:"reliability,omitempty"`
	Unprobed    bool           `json:"unprobed,omitempty"`
	CircuitOpen bool           `json:"circuitOpen,omitempty"`
	Breakdown   ScoreBreakdown `json:"breakdown"`

	priority int
	weight   float64
	speedOK  bool
	latOK    bool
}

// RouteOptions customizes a routing decision.
type RouteOptions struct {
	Strategy  string `json:"strategy,omitempty"`
	Fresh     bool   `json:"fresh,omitempty"`
	ProbeMode string `json:"probeMode,omitempty"`
	// Sensitive marks the request as carrying credentials (Authorization/Cookie).
	// Only mirrors with AllowSensitive and the direct endpoint stay eligible.
	Sensitive bool     `json:"sensitive,omitempty"`
	Exclude   []string `json:"exclude,omitempty"`
	// Key overrides the sticky-session hash key (defaults to the normalized URL).
	Key string `json:"key,omitempty"`
}

// RouteDecision is the result of routing a URL.
type RouteDecision struct {
	Input             string      `json:"input"`
	Kind              string      `json:"kind"`
	Strategy          string      `json:"strategy"`
	EffectiveStrategy string      `json:"effectiveStrategy"`
	Probed            bool        `json:"probed"`
	ProbeMode         string      `json:"probeMode,omitempty"`
	Sensitive         bool        `json:"sensitive,omitempty"`
	Selected          *Candidate  `json:"selected,omitempty"`
	Candidates        []Candidate `json:"candidates"`
	Why               string      `json:"why,omitempty"`
	GeneratedAt       time.Time   `json:"generatedAt"`
}

// MirrorStatus is a mirror plus its derived state and health.
type MirrorStatus struct {
	Mirror
	Direct  bool          `json:"direct,omitempty"`
	Enabled bool          `json:"enabled"`
	State   string        `json:"state"`
	Health  *MirrorHealth `json:"health,omitempty"`
}

// Snapshot is a point-in-time view of the engine.
type Snapshot struct {
	Version         string              `json:"version"`
	GeneratedAt     time.Time           `json:"generatedAt"`
	DefaultStrategy string              `json:"defaultStrategy"`
	Probe           ResolvedProbeConfig `json:"probe"`
	DirectEnabled   bool                `json:"directEnabled"`
	MirrorCount     int                 `json:"mirrorCount"`
	EnabledCount    int                 `json:"enabledCount"`
	Mirrors         []MirrorStatus      `json:"mirrors"`
}

// ImportIssue describes a rejected entry from an import spec.
type ImportIssue struct {
	Index  int    `json:"index"`
	Entry  string `json:"entry,omitempty"`
	Reason string `json:"reason"`
}

// ImportResult summarizes imported mirrors.
type ImportResult struct {
	Added   []string      `json:"added"`
	Skipped []string      `json:"skipped"`
	Invalid []ImportIssue `json:"invalid"`
	Total   int           `json:"total"`
}

// DownloadOptions customizes Engine.Download.
type DownloadOptions struct {
	Strategy       string            `json:"strategy,omitempty"`
	Fresh          bool              `json:"fresh,omitempty"`
	Sensitive      bool              `json:"sensitive,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	NoResume       bool              `json:"noResume,omitempty"`
	ExpectedSHA256 string            `json:"expectedSha256,omitempty"`
	// MaxCandidates limits how many ranked candidates are tried (0 = all).
	MaxCandidates int `json:"maxCandidates,omitempty"`
}

// Progress is delivered to the Download progress callback (throttled).
type Progress struct {
	URL        string  `json:"url"`
	Dest       string  `json:"dest"`
	MirrorID   string  `json:"mirrorId"`
	MirrorName string  `json:"mirrorName"`
	TargetURL  string  `json:"targetUrl"`
	Downloaded int64   `json:"downloaded"`
	Total      int64   `json:"total,omitempty"`
	Percent    float64 `json:"percent,omitempty"`
	SpeedBps   float64 `json:"speedBps,omitempty"`
	Attempt    int     `json:"attempt"`
	Done       bool    `json:"done,omitempty"`
}

// DownloadAttempt records one outbound download request.
type DownloadAttempt struct {
	Attempt      int     `json:"attempt"`
	MirrorID     string  `json:"mirrorId"`
	MirrorName   string  `json:"mirrorName"`
	Direct       bool    `json:"direct,omitempty"`
	URL          string  `json:"url"`
	StatusCode   int     `json:"statusCode,omitempty"`
	OK           bool    `json:"ok"`
	BytesWritten int64   `json:"bytesWritten"`
	Error        string  `json:"error,omitempty"`
	ElapsedMS    float64 `json:"elapsedMs"`
}

// DownloadResult describes a completed or failed download.
type DownloadResult struct {
	Input       string            `json:"input"`
	Dest        string            `json:"dest"`
	MirrorID    string            `json:"mirrorId,omitempty"`
	MirrorName  string            `json:"mirrorName,omitempty"`
	Direct      bool              `json:"direct,omitempty"`
	TargetURL   string            `json:"targetUrl,omitempty"`
	Bytes       int64             `json:"bytes"`
	ResumedFrom int64             `json:"resumedFrom,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	ContentType string            `json:"contentType,omitempty"`
	ElapsedMS   float64           `json:"elapsedMs"`
	Attempts    []DownloadAttempt `json:"attempts"`
}
