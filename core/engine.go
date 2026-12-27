package core

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Engine is the central MirrorGate object. It is safe for concurrent use.
type Engine struct {
	cfg       ResolvedConfig
	rawConfig Config
	client    *http.Client

	regMu sync.RWMutex
	reg   *Registry

	mu        sync.RWMutex
	health    map[string]*MirrorHealth
	rrCounter uint64
	now       func() time.Time

	saveMu      sync.Mutex
	lastSaveErr error

	// Remote catalog state (Phase 2).
	catalogMu            sync.Mutex
	catalogRemote        []Mirror
	catalogMeta          CatalogMeta
	catalogETags         map[string]string
	catalogSource        string
	catalogErr           string
	catalogFetchedAt     time.Time
	catalogKeyOverride   ed25519.PublicKey
	catalogKeyIDOverride string
}

func (e *Engine) registry() *Registry {
	e.regMu.RLock()
	r := e.reg
	e.regMu.RUnlock()
	return r
}

func (e *Engine) setRegistry(r *Registry) {
	e.regMu.Lock()
	e.reg = r
	e.regMu.Unlock()
}

// rebuildRegistry recreates the registry from builtin → remote catalog →
// config overrides. Config overrides always take precedence.
func (e *Engine) rebuildRegistry() error {
	e.catalogMu.Lock()
	remote := append([]Mirror(nil), e.catalogRemote...)
	e.catalogMu.Unlock()
	reg, err := newRegistryLayers(e.cfg.AllowInsecure, e.cfg.DisableBuiltin, remote, e.rawConfig.Mirrors)
	if err != nil {
		return err
	}
	e.setRegistry(reg)
	return nil
}

// New creates an Engine from cfg. Zero values in cfg select sensible defaults.
func New(cfg Config) (*Engine, error) {
	resolved, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	transport := cfg.Transport
	if transport == nil {
		base := http.DefaultTransport.(*http.Transport).Clone()
		if resolved.InsecureTLS {
			if base.TLSClientConfig == nil {
				base.TLSClientConfig = &tls.Config{}
			} else {
				base.TLSClientConfig = base.TLSClientConfig.Clone()
			}
			base.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // explicit opt-in for testing
		}
		if strings.TrimSpace(cfg.HTTPProxy) != "" {
			pu, err := url.Parse(strings.TrimSpace(cfg.HTTPProxy))
			if err != nil || pu.Scheme == "" || pu.Host == "" {
				return nil, fmt.Errorf("%w: invalid httpProxy %q", ErrInvalidConfig, cfg.HTTPProxy)
			}
			base.Proxy = http.ProxyURL(pu)
		}
		// Never transparently decompress: byte counts and Range semantics must
		// reflect exactly what the mirror sends.
		base.DisableCompression = true
		if base.ResponseHeaderTimeout == 0 {
			base.ResponseHeaderTimeout = 30 * time.Second
		}
		transport = base
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if err := checkRedirectTarget(req); err != nil {
				return err
			}
			return nil
		},
	}
	e := &Engine{
		cfg:          resolved,
		rawConfig:    cfg,
		client:       client,
		health:       map[string]*MirrorHealth{},
		now:          time.Now,
		catalogETags: map[string]string{},
	}
	if err := e.rebuildRegistry(); err != nil {
		return nil, err
	}
	e.loadState()
	if resolved.AllowRemoteCatalog {
		// Last trusted catalog from disk first, so a failed refresh keeps it.
		if env, ok := e.loadCatalogCache(); ok {
			_ = e.applyRemoteEnvelope(env, "cache")
		}
		refreshCtx, cancel := context.WithTimeout(context.Background(), catalogFetchTimeout+2*time.Second)
		if rerr := e.RefreshCatalog(refreshCtx); rerr != nil {
			e.setCatalogError(rerr)
		}
		cancel()
		// Rebuild with the latest trusted remote catalog (cache or refreshed).
		if err := e.rebuildRegistry(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// HTTPClient exposes the shared HTTP client (with its connection pool) for
// gateway/streaming use. Callers must not change its Transport.
func (e *Engine) HTTPClient() *http.Client { return e.client }

// checkRedirectTarget is the shared http.Client.CheckRedirect guard. It blocks
// redirects to non-HTTPS targets and to private/loopback/link-local addresses
// (localhost, 169.254.169.254, 10/8, 172.16/12, 192.168/16, ::1, ...), which
// would otherwise let a malicious or compromised mirror turn the engine, the
// downloader and the gateway into an SSRF / open-proxy primitive.
func checkRedirectTarget(req *http.Request) error {
	if req == nil || req.URL == nil {
		return errors.New("refusing invalid redirect")
	}
	u := req.URL
	if u.Scheme != "https" {
		return errors.New("refusing redirect to non-HTTPS target")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return errors.New("refusing redirect with empty host")
	}
	// Local/internal hostnames never belong in a public mirror chain.
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".home") {
		return errors.New("refusing redirect to local/internal host")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		if isPrivateOrLocalIP(ip) {
			return errors.New("refusing redirect to private/link-local address")
		}
		return nil
	}
	// A hostname may still resolve to an internal address; check it. On a DNS
	// error we let the request proceed (it will fail naturally if the host is
	// unreachable; the SSRF risk only exists if it resolves internally).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if isPrivateOrLocalIP(a.IP) {
			return errors.New("refusing redirect to private/link-local address")
		}
	}
	return nil
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// Config returns the resolved configuration.
func (e *Engine) Config() ResolvedConfig { return e.cfg }

// Mirrors returns copies of all registered mirrors (excluding the direct endpoint).
func (e *Engine) Mirrors() []Mirror { return e.registry().List() }

// CatalogInfo returns the embedded catalog version and update date.
func (e *Engine) CatalogInfo() (version int, updatedAt string) { return CatalogInfo() }

func directMirror() Mirror {
	return Mirror{
		ID:             DirectID,
		Name:           "GitHub Direct",
		Homepage:       "https://github.com/",
		Priority:       -10,
		Weight:         1,
		AllowSensitive: true,
		Routes:         []MirrorRoute{{Kinds: append([]string(nil), KnownKinds...), Template: "{url}"}},
	}
}

// isKnownMirrorLocked reports whether id is a registry mirror or "direct".
func (e *Engine) isKnownMirror(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == DirectID {
		return true
	}
	_, ok := e.registry().Get(id)
	return ok
}

func (e *Engine) ensureHealthLocked(id string) *MirrorHealth {
	h, ok := e.health[id]
	if !ok {
		h = &MirrorHealth{MirrorID: id}
		e.health[id] = h
	}
	return h
}

func cloneHealth(h *MirrorHealth) *MirrorHealth {
	if h == nil {
		return nil
	}
	c := *h
	return &c
}

func (e *Engine) healthSnapshot(id string) *MirrorHealth {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return cloneHealth(e.health[id])
}

// ImportMirrors merges an external list (text lines or JSON) into the registry.
func (e *Engine) ImportMirrors(spec []byte, format string) (ImportResult, error) {
	return e.registry().Import(spec, format)
}

// Snapshot returns the current registry and health view.
func (e *Engine) Snapshot() Snapshot {
	now := e.now()
	mirrors := e.registry().List()
	snap := Snapshot{
		Version:         Version,
		GeneratedAt:     now,
		DefaultStrategy: e.cfg.DefaultStrategy,
		Probe:           e.cfg.Probe,
		DirectEnabled:   e.cfg.EnableDirect,
		MirrorCount:     len(mirrors),
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, m := range mirrors {
		enabled := !m.Disabled
		if enabled {
			snap.EnabledCount++
		}
		st := MirrorStatus{Mirror: cloneMirror(m), Enabled: enabled, Health: cloneHealth(e.health[m.ID])}
		st.State = mirrorState(enabled, st.Health, now)
		snap.Mirrors = append(snap.Mirrors, st)
	}
	dm := directMirror()
	dh := cloneHealth(e.health[DirectID])
	ds := MirrorStatus{Mirror: dm, Direct: true, Enabled: e.cfg.EnableDirect, Health: dh}
	ds.State = mirrorState(e.cfg.EnableDirect, dh, now)
	snap.Mirrors = append(snap.Mirrors, ds)
	return snap
}

func mirrorState(enabled bool, h *MirrorHealth, now time.Time) string {
	if !enabled {
		return "disabled"
	}
	if h == nil || h.Probes == 0 {
		return "unknown"
	}
	if !h.CircuitOpenUntil.IsZero() && now.Before(h.CircuitOpenUntil) {
		return "cooling_down"
	}
	if h.Available {
		return "healthy"
	}
	return "unhealthy"
}

func isCircuitOpen(h *MirrorHealth, now time.Time) bool {
	return h != nil && !h.CircuitOpenUntil.IsZero() && now.Before(h.CircuitOpenUntil)
}

func (e *Engine) registerFailureLocked(h *MirrorHealth, now time.Time, statusCode int, retryAfter time.Duration, reason string) {
	p := e.cfg.Probe
	h.ConsecutiveFailures++
	h.LastStatusCode = statusCode
	h.LastError = reason
	maxCD := time.Duration(p.MaxCooldownSeconds) * time.Second
	if retryAfter > 0 {
		if retryAfter > maxCD {
			retryAfter = maxCD
		}
		h.CircuitOpenUntil = now.Add(retryAfter)
		if h.CircuitLevel < 10 {
			h.CircuitLevel++
		}
		return
	}
	// Rate-limited without a Retry-After: open a short cooldown immediately
	// instead of waiting for FailureThreshold, so the circuit half-opens quickly
	// (a single probe can confirm recovery) rather than hammering a mirror that
	// is already shedding load. 5xx still uses the configured threshold.
	if statusCode == 429 {
		h.CircuitOpenUntil = now.Add(time.Duration(p.CooldownSeconds) * time.Second)
		if h.CircuitLevel < 1 {
			h.CircuitLevel = 1
		}
		return
	}
	if h.ConsecutiveFailures >= p.FailureThreshold {
		level := h.CircuitLevel
		if level > 20 {
			level = 20
		}
		d := time.Duration(p.CooldownSeconds) * time.Second * time.Duration(1<<uint(level))
		if d <= 0 || d > maxCD {
			d = maxCD
		}
		h.CircuitLevel = level + 1
		h.CircuitOpenUntil = now.Add(d)
	}
}

// ReportSuccess records a successful real request through mirrorID. It closes
// the mirror's circuit breaker and improves its reliability EWMA.
func (e *Engine) ReportSuccess(mirrorID string) {
	e.ReportSuccessWithSpeed(mirrorID, 0)
}

// ReportSuccessWithSpeed is ReportSuccess plus a passive throughput sample
// (bytes/second) measured from the real request. The sample is folded into the
// mirror's speed EWMA so gateway/download traffic feeds the same throughput
// baseline as active probes; a non-positive or non-finite speedBps leaves the
// existing speed measurement untouched.
func (e *Engine) ReportSuccessWithSpeed(mirrorID string, speedBps float64) {
	mirrorID = strings.ToLower(strings.TrimSpace(mirrorID))
	if !e.isKnownMirror(mirrorID) {
		return
	}
	now := e.now()
	alpha := e.cfg.Probe.EWMA
	e.mu.Lock()
	h := e.ensureHealthLocked(mirrorID)
	hadHistory := h.Probes > 0 || !h.LastOutcomeAt.IsZero()
	if hadHistory {
		h.Reliability = h.Reliability + alpha*(1-h.Reliability)
	} else {
		h.Reliability = 1
	}
	if speedBps > 0 && !math.IsNaN(speedBps) && !math.IsInf(speedBps, 0) {
		if h.SpeedValid && h.SpeedBps > 0 {
			h.SpeedBps = round(h.SpeedBps*(1-alpha)+speedBps*alpha, 0)
		} else {
			h.SpeedBps = round(speedBps, 0)
		}
		h.SpeedValid = true
	}
	h.Available = true
	h.ConsecutiveFailures = 0
	h.CircuitLevel = 0
	h.CircuitOpenUntil = time.Time{}
	h.LastError = ""
	h.LastSuccessAt = now
	h.LastOutcomeAt = now
	e.mu.Unlock()
	_ = e.saveState()
}

// ReportFailure records a failed real request through mirrorID. A positive
// retryAfter (e.g. from Retry-After on HTTP 429/503) opens the circuit immediately.
func (e *Engine) ReportFailure(mirrorID string, statusCode int, retryAfter time.Duration, reason string) {
	mirrorID = strings.ToLower(strings.TrimSpace(mirrorID))
	if !e.isKnownMirror(mirrorID) {
		return
	}
	if reason == "" {
		if statusCode > 0 {
			reason = fmt.Sprintf("http %d", statusCode)
		} else {
			reason = "request failed"
		}
	}
	now := e.now()
	alpha := e.cfg.Probe.EWMA
	e.mu.Lock()
	h := e.ensureHealthLocked(mirrorID)
	hadHistory := h.Probes > 0 || !h.LastOutcomeAt.IsZero()
	if hadHistory {
		h.Reliability = h.Reliability * (1 - alpha)
	} else {
		h.Reliability = 0
	}
	e.registerFailureLocked(h, now, statusCode, retryAfter, reason)
	h.LastOutcomeAt = now
	e.mu.Unlock()
	_ = e.saveState()
}

// ---- state persistence ----

type persistedState struct {
	Version int                      `json:"version"`
	SavedAt time.Time                `json:"savedAt"`
	Health  map[string]*MirrorHealth `json:"health"`
}

func (e *Engine) loadState() {
	path := e.cfg.StateFile
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return // missing or unreadable cache is not fatal
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	for id, h := range st.Health {
		id = strings.ToLower(strings.TrimSpace(id))
		if h == nil || !e.isKnownMirror(id) {
			continue
		}
		c := *h
		c.MirrorID = id
		if c.Probes < 0 || c.Successes < 0 {
			continue
		}
		c.Reliability = clamp(c.Reliability, 0, 1)
		c.CircuitLevel = maxInt(c.CircuitLevel, 0)
		e.health[id] = &c
	}
}

// saveState atomically writes health state if StateFile is configured.
func (e *Engine) saveState() error {
	path := e.cfg.StateFile
	if path == "" {
		return nil
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.RLock()
	st := persistedState{Version: 1, SavedAt: e.now(), Health: make(map[string]*MirrorHealth, len(e.health))}
	for id, h := range e.health {
		st.Health[id] = cloneHealth(h)
	}
	e.mu.RUnlock()
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		e.setSaveErr(err)
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.setSaveErr(err)
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mirrorgate-state-*.tmp")
	if err != nil {
		e.setSaveErr(err)
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		e.setSaveErr(err)
		return err
	}
	if err := tmp.Close(); err != nil {
		e.setSaveErr(err)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		e.setSaveErr(err)
		return err
	}
	cleanup = false
	e.setSaveErr(nil)
	return nil
}

// setSaveErr must be called while saveMu is held.
func (e *Engine) setSaveErr(err error) {
	e.lastSaveErr = err
}

// LastStateError returns the error from the most recent state save, if any.
func (e *Engine) LastStateError() error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	return e.lastSaveErr
}

// Close flushes persisted state and releases idle HTTP connections.
func (e *Engine) Close() error {
	err := e.saveState()
	e.client.CloseIdleConnections()
	return err
}

// ParseRetryAfter parses an HTTP Retry-After header value (seconds or HTTP date).
// It returns 0 when the header is absent or unparseable.
func ParseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var secs int64
	if _, err := fmt.Sscanf(value, "%d", &secs); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// IsMirrorFailureStatus reports whether an HTTP status indicates a mirror-side
// failure (as opposed to a resource/auth error that another mirror cannot fix).
func IsMirrorFailureStatus(status int) bool {
	switch status {
	case http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooEarly,
		http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return status >= 500
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// FinishSpeed is a tiny helper used by callers to format bytes/s.
func FormatBps(bps float64) string {
	if math.IsNaN(bps) || bps <= 0 {
		return "-"
	}
	switch {
	case bps >= 1024*1024*1024:
		return fmt.Sprintf("%.2f GB/s", bps/(1024*1024*1024))
	case bps >= 1024*1024:
		return fmt.Sprintf("%.2f MB/s", bps/(1024*1024))
	case bps >= 1024:
		return fmt.Sprintf("%.1f KB/s", bps/1024)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}
