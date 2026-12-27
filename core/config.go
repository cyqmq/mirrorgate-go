package core

import (
	"fmt"
	"math"
	"net/url"
	"strings"
)

// Bool returns a pointer to b. It is a convenience for optional boolean
// configuration fields such as Config.EnableDirect and ProbeConfig.AutoProbe.
func Bool(b bool) *bool { return &b }

var validStrategies = map[string]bool{
	StrategyAuto: true, StrategyLatency: true, StrategySpeed: true, StrategyBalanced: true,
	StrategyReliability: true, StrategyPriority: true, StrategyRoundRobin: true,
	StrategySticky: true, StrategyDirectOnly: true,
}

func validProbeMode(mode string) bool {
	return mode == ProbeModeLatency || mode == ProbeModeSpeed
}

func resolveConfig(cfg Config) (ResolvedConfig, error) {
	out := ResolvedConfig{
		DisableBuiltin:     cfg.DisableBuiltin,
		EnableDirect:       true,
		AllowInsecure:      cfg.AllowInsecure,
		InsecureTLS:        cfg.InsecureTLS,
		DefaultStrategy:    strings.TrimSpace(cfg.DefaultStrategy),
		StateFile:          strings.TrimSpace(cfg.StateFile),
		UserAgent:          strings.TrimSpace(cfg.UserAgent),
		AllowRemoteCatalog: cfg.AllowRemoteCatalog,
		CatalogChannel:     strings.ToLower(strings.TrimSpace(cfg.CatalogChannel)),
		CatalogCacheFile:   strings.TrimSpace(cfg.CatalogCacheFile),
	}
	if out.CatalogChannel == "" {
		out.CatalogChannel = "stable"
	}
	for _, raw := range cfg.CatalogURLs {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" || (u.Scheme != "https" && !(out.AllowInsecure && u.Scheme == "http")) {
			return out, fmt.Errorf("%w: catalogUrls must be absolute https URLs (http only with allowInsecure)", ErrInvalidConfig)
		}
		if u.User != nil {
			return out, fmt.Errorf("%w: catalogUrls must not contain credentials", ErrInvalidConfig)
		}
		out.CatalogURLs = append(out.CatalogURLs, u.String())
	}
	if out.AllowRemoteCatalog && len(out.CatalogURLs) == 0 {
		return out, fmt.Errorf("%w: allowRemoteCatalog requires at least one catalogUrls entry", ErrInvalidConfig)
	}
	if out.CatalogCacheFile == "" && out.StateFile != "" {
		out.CatalogCacheFile = out.StateFile + ".catalog.json"
	}
	if cfg.EnableDirect != nil {
		out.EnableDirect = *cfg.EnableDirect
	}
	if out.DefaultStrategy == "" {
		out.DefaultStrategy = StrategyAuto
	}
	if !validStrategies[out.DefaultStrategy] {
		return out, fmt.Errorf("%w: %w: unknown defaultStrategy %q", ErrInvalidConfig, ErrUnknownStrategy, out.DefaultStrategy)
	}
	if out.UserAgent == "" {
		out.UserAgent = "mirrorgate/" + Version
	} else if strings.ContainsAny(out.UserAgent, "\r\n") {
		return out, fmt.Errorf("%w: userAgent must be a single line", ErrInvalidConfig)
	}

	p := cfg.Probe
	rp := ResolvedProbeConfig{
		Mode:               strings.ToLower(strings.TrimSpace(p.Mode)),
		LatencyURL:         strings.TrimSpace(p.LatencyURL),
		SpeedURL:           strings.TrimSpace(p.SpeedURL),
		Bytes:              p.Bytes,
		TimeoutMS:          p.TimeoutMS,
		Concurrency:        p.Concurrency,
		Samples:            p.Samples,
		TTLSeconds:         p.TTLSeconds,
		FailureThreshold:   p.FailureThreshold,
		CooldownSeconds:    p.CooldownSeconds,
		MaxCooldownSeconds: p.MaxCooldownSeconds,
		EWMA:               p.EWMA,
		AutoProbe:          true,
	}
	if rp.Mode == "" {
		rp.Mode = ProbeModeSpeed
	}
	if !validProbeMode(rp.Mode) {
		return out, fmt.Errorf("%w: probe.mode must be %q or %q", ErrInvalidConfig, ProbeModeLatency, ProbeModeSpeed)
	}
	if rp.LatencyURL == "" {
		rp.LatencyURL = DefaultLatencyProbeURL
	}
	if rp.SpeedURL == "" {
		rp.SpeedURL = DefaultSpeedProbeURL
	}
	for name, raw := range map[string]string{"probe.latencyUrl": rp.LatencyURL, "probe.speedUrl": rp.SpeedURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return out, fmt.Errorf("%w: %s must be an absolute http(s) URL", ErrInvalidConfig, name)
		}
		if u.User != nil {
			return out, fmt.Errorf("%w: %s must not contain credentials", ErrInvalidConfig, name)
		}
	}
	if rp.Bytes == 0 {
		rp.Bytes = DefaultProbeBytes
	}
	if rp.Bytes < 0 {
		return out, fmt.Errorf("%w: probe.bytes must not be negative", ErrInvalidConfig)
	}
	if rp.Bytes > MaxProbeBytes {
		rp.Bytes = MaxProbeBytes
	}
	if rp.TimeoutMS == 0 {
		rp.TimeoutMS = DefaultProbeTimeoutMS
	}
	if rp.TimeoutMS < 0 {
		return out, fmt.Errorf("%w: probe.timeoutMs must not be negative", ErrInvalidConfig)
	}
	if rp.Concurrency == 0 {
		rp.Concurrency = DefaultProbeConcurrency
	}
	if rp.Concurrency < 0 {
		return out, fmt.Errorf("%w: probe.concurrency must not be negative", ErrInvalidConfig)
	}
	if rp.Concurrency > 64 {
		rp.Concurrency = 64
	}
	if rp.Samples == 0 {
		rp.Samples = 1
	}
	if rp.Samples < 0 || rp.Samples > MaxProbeSamples {
		return out, fmt.Errorf("%w: probe.samples must be between 1 and %d", ErrInvalidConfig, MaxProbeSamples)
	}
	if rp.TTLSeconds == 0 {
		rp.TTLSeconds = DefaultProbeTTLSeconds
	}
	if rp.TTLSeconds < 0 {
		return out, fmt.Errorf("%w: probe.ttlSeconds must not be negative", ErrInvalidConfig)
	}
	if rp.FailureThreshold == 0 {
		rp.FailureThreshold = DefaultFailureThreshold
	}
	if rp.FailureThreshold < 0 {
		return out, fmt.Errorf("%w: probe.failureThreshold must not be negative", ErrInvalidConfig)
	}
	if rp.CooldownSeconds == 0 {
		rp.CooldownSeconds = DefaultCooldownSeconds
	}
	if rp.CooldownSeconds < 0 {
		return out, fmt.Errorf("%w: probe.cooldownSeconds must not be negative", ErrInvalidConfig)
	}
	if rp.MaxCooldownSeconds == 0 {
		rp.MaxCooldownSeconds = DefaultMaxCooldownSecs
	}
	if rp.MaxCooldownSeconds < 0 {
		return out, fmt.Errorf("%w: probe.maxCooldownSeconds must not be negative", ErrInvalidConfig)
	}
	if rp.MaxCooldownSeconds < rp.CooldownSeconds {
		rp.MaxCooldownSeconds = rp.CooldownSeconds
	}
	if rp.EWMA == 0 {
		rp.EWMA = DefaultEWMA
	}
	if !(rp.EWMA > 0 && rp.EWMA <= 1) {
		return out, fmt.Errorf("%w: probe.ewma must be within (0, 1]", ErrInvalidConfig)
	}
	if p.AutoProbe != nil {
		rp.AutoProbe = *p.AutoProbe
	}
	out.Probe = rp
	return out, nil
}

func (p ResolvedProbeConfig) ttl() float64 { return float64(p.TTLSeconds) }

// round rounds x to the given number of decimal places.
func round(x float64, places int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	m := math.Pow(10, float64(places))
	return math.Round(x*m) / m
}

func clamp(x, lo, hi float64) float64 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}
