package core

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"
)

type scoreWeights struct {
	lat, speed, rel, prio float64
}

func strategyWeights(effective string) scoreWeights {
	switch effective {
	case StrategyLatency:
		return scoreWeights{lat: 0.65, speed: 0.10, rel: 0.20, prio: 0.05}
	case StrategySpeed:
		return scoreWeights{lat: 0.15, speed: 0.60, rel: 0.20, prio: 0.05}
	case StrategyReliability:
		return scoreWeights{lat: 0.15, speed: 0.15, rel: 0.65, prio: 0.05}
	default: // balanced
		return scoreWeights{lat: 0.35, speed: 0.40, rel: 0.20, prio: 0.05}
	}
}

func isScoringPreset(effective string) bool {
	switch effective {
	case StrategyLatency, StrategySpeed, StrategyBalanced, StrategyReliability:
		return true
	}
	return false
}

// Purpose pools (Phase 1): candidate filtering + weight preset, layered on top
// of the existing scoring core. A kind maps to a pool; pools that need a
// capability (clone/browse/api) only consider mirrors whose Caps declare it.
const (
	poolSpeed   = "speed"
	poolLatency = "latency"
	poolClone   = "clone"
	poolBrowse  = "browse"
	poolAPI     = "api"
)

// kindPool maps a URL kind to its routing pool.
func kindPool(kind string) string {
	switch kind {
	case KindRelease, KindArchive, KindCodeload:
		return poolSpeed
	case KindRaw, KindGist:
		return poolLatency
	case KindGit:
		return poolClone
	case KindWeb:
		return poolBrowse
	case KindAPI:
		return poolAPI
	}
	return poolLatency
}

func isSpeedKind(kind string) bool {
	return kindPool(kind) == poolSpeed
}

// chooseEffective resolves "auto" to a concrete scoring preset for kind and
// returns the probe mode needed to score it ("" for deterministic strategies).
func (e *Engine) chooseEffective(strategy, kind string) (effective, needMode string) {
	switch strategy {
	case StrategyAuto:
		if isSpeedKind(kind) {
			return StrategySpeed, ProbeModeSpeed
		}
		return StrategyLatency, ProbeModeLatency
	case StrategyLatency:
		return StrategyLatency, ProbeModeLatency
	case StrategySpeed:
		return StrategySpeed, ProbeModeSpeed
	case StrategyBalanced:
		return StrategyBalanced, ProbeModeSpeed
	case StrategyReliability:
		return StrategyReliability, e.cfg.Probe.Mode
	case StrategyPriority, StrategyRoundRobin, StrategySticky, StrategyDirectOnly:
		return strategy, ""
	default:
		return StrategyBalanced, ProbeModeSpeed
	}
}

// Route computes the best target URL for rawURL under opts. For score-based
// strategies it automatically probes stale/unprobed mirrors unless AutoProbe
// is disabled or opts.Fresh is false. Returned candidates include ineligible
// entries for transparency.
func (e *Engine) Route(ctx context.Context, rawURL string, opts RouteOptions) (*RouteDecision, error) {
	info, err := ParseGitHubURL(rawURL)
	if err != nil {
		return nil, err
	}
	// URL-embedded credentials (token/access_token/private_token/signature in
	// the query or fragment) must never leak to a third-party mirror.
	if info.Sensitive {
		opts.Sensitive = true
	}
	strategy := strings.ToLower(strings.TrimSpace(opts.Strategy))
	if strategy == "" {
		strategy = e.cfg.DefaultStrategy
	}
	if !validStrategies[strategy] {
		return nil, fmt.Errorf("%w: %q", ErrUnknownStrategy, strategy)
	}
	probeOverride := strings.ToLower(strings.TrimSpace(opts.ProbeMode))
	if probeOverride != "" && !validProbeMode(probeOverride) {
		return nil, fmt.Errorf("%w: probeMode must be %q or %q", ErrInvalidConfig, ProbeModeLatency, ProbeModeSpeed)
	}
	now := e.now()

	// Non-GitHub and CDN/object URLs are passed through untouched.
	if !info.GitHub || info.DirectOnly {
		return passthroughDecision(info, strategy, opts.Sensitive, now), nil
	}

	effective, needMode := e.chooseEffective(strategy, info.Kind)
	probed, probedMode := false, ""
	if strategy != StrategyDirectOnly {
		if opts.Fresh {
			fm := probeOverride
			if fm == "" {
				fm = needMode
			}
			if fm == "" {
				fm = e.cfg.Probe.Mode
			}
			if _, err := e.Probe(ctx, ProbeOptions{Mode: fm}); err != nil {
				return nil, fmt.Errorf("fresh probe: %w", err)
			}
			probed, probedMode = true, fm
		} else if needMode != "" && isScoringPreset(effective) && e.cfg.Probe.AutoProbe {
			did, err := e.autoProbe(ctx, needMode)
			if err != nil {
				return nil, fmt.Errorf("auto probe: %w", err)
			}
			if did {
				probed, probedMode = true, needMode
			}
		}
	}
	now = e.now()

	decision := &RouteDecision{
		Input:             info.FullURL(),
		Kind:              info.Kind,
		Strategy:          strategy,
		EffectiveStrategy: effective,
		Probed:            probed,
		ProbeMode:         probedMode,
		Sensitive:         opts.Sensitive,
		GeneratedAt:       now,
	}

	eligible, ineligible := e.buildCandidates(info, strategy, opts, now)

	if len(eligible) == 0 {
		decision.Candidates = append(candidatesToValues(ineligible), candidatesToValues(nil)...)
		return decision, ErrNoRoute
	}
	if strategy == StrategyDirectOnly {
		for _, c := range eligible {
			c.Reason = "forced by direct_only strategy"
			c.Score = 0
		}
	}
	e.rankCandidates(eligible, effective, info, opts)

	// Assign ranks, then append ineligible candidates.
	for i, c := range eligible {
		c.Rank = i + 1
	}
	decision.Candidates = make([]Candidate, 0, len(eligible)+len(ineligible))
	for _, c := range eligible {
		decision.Candidates = append(decision.Candidates, *c)
	}
	for _, c := range ineligible {
		decision.Candidates = append(decision.Candidates, *c)
	}
	sel := *eligible[0]
	decision.Selected = &sel
	decision.Why = whySelected(sel, effective, strategy, info, opts)
	return decision, nil
}

// ResolvedURL is a convenience wrapper around Route that returns only the
// selected target URL.
func (e *Engine) ResolvedURL(ctx context.Context, rawURL string, opts RouteOptions) (string, error) {
	d, err := e.Route(ctx, rawURL, opts)
	if d != nil && d.Selected != nil {
		if err != nil {
			return d.Selected.URL, err
		}
		return d.Selected.URL, nil
	}
	if err != nil {
		return "", err
	}
	return "", ErrNoRoute
}

func passthroughDecision(info URLInfo, strategy string, sensitive bool, now time.Time) *RouteDecision {
	url := DirectTarget(info)
	c := Candidate{
		Rank: 1, MirrorID: DirectID, MirrorName: "GitHub Direct", Direct: true,
		URL: url, Eligible: true, Reliability: 0,
	}
	why := "non-GitHub host: passed through unchanged"
	if info.GitHub {
		why = "CDN/object URL: fetched directly from GitHub"
	}
	return &RouteDecision{
		Input:             info.FullURL(),
		Kind:              info.Kind,
		Strategy:          strategy,
		EffectiveStrategy: "passthrough",
		Sensitive:         sensitive,
		Selected:          &c,
		Candidates:        []Candidate{c},
		Why:               why,
		GeneratedAt:       now,
	}
}

func (e *Engine) buildCandidates(info URLInfo, strategy string, opts RouteOptions, now time.Time) (eligible, ineligible []*Candidate) {
	excluded := map[string]bool{}
	for _, x := range opts.Exclude {
		excluded[strings.ToLower(strings.TrimSpace(x))] = true
	}

	for _, m := range e.registry().List() {
		if m.Disabled {
			continue
		}
		c := &Candidate{
			MirrorID: m.ID, MirrorName: m.Name, priority: m.Priority, weight: m.Weight,
			Breakdown: ScoreBreakdown{},
		}
		h := e.healthSnapshot(m.ID)
		fillCandidateHealth(c, h)
		target, routeOK, routeReason := MatchRoute(m, info, false)
		// Capability pool filter: git only from clone-capable mirrors, web HTML
		// only from browse-capable mirrors, api only from api-capable mirrors.
		if routeOK {
			if name := capForKind(info.Kind); name != "" && !capsHas(m.Caps, name) {
				routeOK = false
				routeReason = fmt.Sprintf("mirror lacks caps.%s required for kind %s", name, info.Kind)
			} else {
				c.URL = target
			}
		}
		open := isCircuitOpen(h, now)
		switch {
		case strategy == StrategyDirectOnly:
			c.Eligible = false
			c.Reason = "strategy is direct_only"
		case excluded[m.ID]:
			c.Eligible = false
			c.Reason = "excluded by options"
		case opts.Sensitive && !m.AllowSensitive:
			c.Eligible = false
			c.Reason = "request is sensitive; mirror is not allowed to receive credentials"
		case !routeOK:
			c.Eligible = false
			c.Reason = routeReason
		case open:
			c.Eligible = false
			c.CircuitOpen = true
			c.Reason = fmt.Sprintf("circuit open until %s: %s", h.CircuitOpenUntil.UTC().Format(time.RFC3339), h.LastError)
		default:
			c.Eligible = true
		}
		if c.Eligible {
			eligible = append(eligible, c)
		} else {
			ineligible = append(ineligible, c)
		}
	}

	// Direct endpoint (virtual mirror).
	if e.cfg.EnableDirect || strategy == StrategyDirectOnly {
		dm := directMirror()
		c := &Candidate{
			MirrorID: DirectID, MirrorName: dm.Name, Direct: true, URL: DirectTarget(info),
			priority: dm.Priority, weight: dm.Weight,
		}
		h := e.healthSnapshot(DirectID)
		fillCandidateHealth(c, h)
		open := isCircuitOpen(h, now)
		switch {
		case excluded[DirectID] && strategy != StrategyDirectOnly:
			c.Eligible = false
			c.Reason = "excluded by options"
		case excluded[DirectID] && strategy == StrategyDirectOnly:
			c.Eligible = false
			c.Reason = "excluded by options"
		case strategy == StrategyDirectOnly:
			c.Eligible = true
		case open:
			c.Eligible = false
			c.CircuitOpen = true
			c.Reason = fmt.Sprintf("circuit open until %s: %s", h.CircuitOpenUntil.UTC().Format(time.RFC3339), h.LastError)
		default:
			c.Eligible = true
		}
		// For passthrough-like kinds, only direct is sensible.
		if info.DirectOnly || !info.GitHub {
			c.Eligible = !excluded[DirectID]
			c.Reason = ""
		}
		if c.Eligible {
			eligible = append(eligible, c)
		} else {
			ineligible = append(ineligible, c)
		}
	}
	return eligible, ineligible
}

func fillCandidateHealth(c *Candidate, h *MirrorHealth) {
	if h == nil {
		c.Unprobed = true
		return
	}
	// Clamp out-of-range health so API consumers never see Reliability>1 or a
	// negative latency (which would silently disable the latency component).
	c.Reliability = clamp01(round(h.Reliability, 4))
	if h.Probes == 0 {
		c.Unprobed = true
	}
	c.LatencyMS = h.LatencyMS
	if c.LatencyMS < 0 {
		c.LatencyMS = 0
	}
	c.SpeedBps = h.SpeedBps
	if c.SpeedBps < 0 {
		c.SpeedBps = 0
	}
	c.latOK = h.Probes > 0 && h.Available && h.LatencyValid && h.LatencyMS > 0
	c.speedOK = h.Probes > 0 && h.Available && h.SpeedValid && h.SpeedBps > 0
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func candidatesToValues(cs []*Candidate) []Candidate {
	out := make([]Candidate, 0, len(cs))
	for _, c := range cs {
		out = append(out, *c)
	}
	return out
}

func (e *Engine) rankCandidates(eligible []*Candidate, effective string, info URLInfo, opts RouteOptions) {
	switch effective {
	case StrategyPriority, StrategyDirectOnly:
		applyPriorityNormalization(eligible)
		sortMirrorsStatic(eligible)
		for _, c := range eligible {
			c.Score = round(c.Breakdown.Priority*c.weight, 4)
			if c.Reason == "" {
				if effective == StrategyDirectOnly {
					c.Reason = "forced by direct_only strategy"
				} else {
					c.Reason = "static priority order"
				}
			}
		}
	case StrategyRoundRobin:
		sortMirrorsStatic(eligible)
		e.mu.Lock()
		n := uint64(len(eligible))
		start := int(e.rrCounter % n)
		e.rrCounter++
		e.mu.Unlock()
		rotateCandidates(eligible, start)
	case StrategySticky:
		key := opts.Key
		if key == "" {
			key = info.FullURL()
		}
		for _, c := range eligible {
			c.Score = round(rendezvousScore(c.MirrorID, key, c.weight), 4)
			c.Reason = "sticky selection for key"
		}
		sort.SliceStable(eligible, func(i, j int) bool {
			if eligible[i].Score != eligible[j].Score {
				return eligible[i].Score > eligible[j].Score
			}
			return staticLess(eligible[i], eligible[j])
		})
	default:
		scoreAndSort(eligible, effective)
	}
}

func applyPriorityNormalization(cands []*Candidate) {
	if len(cands) == 0 {
		return
	}
	minP, maxP := cands[0].priority, cands[0].priority
	for _, c := range cands[1:] {
		minP = minInt(minP, c.priority)
		maxP = maxInt(maxP, c.priority)
	}
	for _, c := range cands {
		if maxP == minP {
			c.Breakdown.Priority = 0.5
		} else {
			c.Breakdown.Priority = round(float64(c.priority-minP)/float64(maxP-minP), 4)
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// staticLess orders by priority desc, weight desc, non-direct first, then ID.
func staticLess(a, b *Candidate) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.weight != b.weight {
		return a.weight > b.weight
	}
	if a.Direct != b.Direct {
		return !a.Direct
	}
	return a.MirrorID < b.MirrorID
}

func rotateCandidates(c []*Candidate, start int) {
	if start <= 0 || start >= len(c) {
		return
	}
	rotated := make([]*Candidate, 0, len(c))
	rotated = append(rotated, c[start:]...)
	rotated = append(rotated, c[:start]...)
	copy(c, rotated)
	for i, x := range c {
		x.Reason = fmt.Sprintf("round-robin position %d/%d", i+1, len(c))
	}
}

// scoreAndSort implements the weighted scoring model for latency, speed,
// balanced and reliability presets.
func scoreAndSort(eligible []*Candidate, effective string) {
	if len(eligible) == 0 {
		return
	}
	w := strategyWeights(effective)
	applyPriorityNormalization(eligible)

	minLat := math.Inf(1)
	maxSpeed := 0.0
	for _, c := range eligible {
		if c.latOK && c.LatencyMS > 0 && c.LatencyMS < minLat {
			minLat = c.LatencyMS
		}
		if c.speedOK && c.SpeedBps > maxSpeed {
			maxSpeed = c.SpeedBps
		}
	}
	for _, c := range eligible {
		c.Breakdown.Latency, c.Breakdown.Speed, c.Breakdown.Reliability = 0, 0, 0
		available := c.latOK || c.speedOK
		if c.Unprobed {
			c.Score = 0
			c.Reason = "no probe data yet; ranked by static priority"
			c.Breakdown.Priority = round(priorityNorm(c, eligible), 4)
			continue
		}
		if !available {
			// Measured but failing: all quality components are zero.
			c.Score = round(c.weight*w.prio*c.Breakdown.Priority, 4)
			c.Reason = "last probe failed; ranked as unhealthy"
			continue
		}
		latN, speedN := 0.0, 0.0
		if c.latOK && !math.IsInf(minLat, 1) && minLat > 0 {
			latN = clamp(minLat/c.LatencyMS, 0, 1)
		}
		if c.speedOK && maxSpeed > 0 {
			speedN = clamp(c.SpeedBps/maxSpeed, 0, 1)
		}
		relN := clamp(c.Reliability, 0, 1)
		// Redistribute weights over components this candidate actually has.
		num, den := w.prio*c.Breakdown.Priority, w.prio
		if c.latOK {
			num += w.lat * latN
			den += w.lat
		}
		if c.speedOK {
			num += w.speed * speedN
			den += w.speed
		}
		if c.Reliability > 0 || c.latOK || c.speedOK {
			num += w.rel * relN
			den += w.rel
		}
		score := 0.0
		if den > 0 {
			score = c.weight * num / den
		}
		c.Breakdown.Latency = round(latN, 4)
		c.Breakdown.Speed = round(speedN, 4)
		c.Breakdown.Reliability = round(relN, 4)
		c.Score = round(score, 4)
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		ba, bb := scoreBucket(a), scoreBucket(b)
		if ba != bb {
			return ba < bb
		}
		switch ba {
		case 0:
			if a.Score != b.Score {
				return a.Score > b.Score
			}
			return staticLess(a, b)
		case 1:
			return staticLess(a, b)
		default:
			if a.Reliability != b.Reliability {
				return a.Reliability > b.Reliability
			}
			return staticLess(a, b)
		}
	})
}

func priorityNorm(c *Candidate, all []*Candidate) float64 {
	minP, maxP := all[0].priority, all[0].priority
	for _, x := range all[1:] {
		minP = minInt(minP, x.priority)
		maxP = maxInt(maxP, x.priority)
	}
	if maxP == minP {
		return 0.5
	}
	return float64(c.priority-minP) / float64(maxP-minP)
}

// scoreBucket: 0 = measured & available, 1 = unprobed, 2 = measured but failing.
func scoreBucket(c *Candidate) int {
	if c.Unprobed {
		return 1
	}
	if c.latOK || c.speedOK {
		return 0
	}
	return 2
}

func rendezvousScore(id, key string, weight float64) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	u := (float64(h.Sum64()) + 0.5) / 18446744073709551616.0
	if weight <= 0 {
		weight = 1
	}
	return -weight / math.Log(u)
}

func whySelected(c Candidate, effective, strategy string, info URLInfo, opts RouteOptions) string {
	switch {
	case strategy == StrategyDirectOnly:
		return fmt.Sprintf("selected %q because strategy is direct_only", c.MirrorName)
	case effective == StrategyPriority:
		return fmt.Sprintf("selected %q by static priority", c.MirrorName)
	case effective == StrategyRoundRobin:
		return fmt.Sprintf("selected %q by round-robin", c.MirrorName)
	case effective == StrategySticky:
		return fmt.Sprintf("selected %q by sticky hashing", c.MirrorName)
	case c.Unprobed:
		return fmt.Sprintf("selected %q by static priority (no probe data yet)", c.MirrorName)
	case scoreBucket(&c) == 2:
		return fmt.Sprintf("all candidates look unhealthy; selected %q as a last resort", c.MirrorName)
	default:
		detail := ""
		if c.latOK {
			detail += fmt.Sprintf(", latency %.2f ms", c.LatencyMS)
		}
		if c.speedOK {
			detail += fmt.Sprintf(", speed %s", FormatBps(c.SpeedBps))
		}
		return fmt.Sprintf("selected %q using %s scoring (score %.4f%s, reliability %.0f%%)",
			c.MirrorName, effective, c.Score, detail, c.Reliability*100)
	}
}

// targetNeedsProbe decides whether an active entity needs a probe. canLatency
// and canSpeed describe which canonical probe URLs the entity can serve.
func (e *Engine) targetNeedsProbe(h *MirrorHealth, needMode string, now time.Time, canLatency, canSpeed bool) bool {
	if isCircuitOpen(h, now) {
		return false
	}
	if !canLatency && !canSpeed {
		return false
	}
	if h == nil || h.Probes == 0 || !h.Available {
		// Fallback-capable mirrors only need a probe if they can serve something.
		if needMode == ProbeModeSpeed && !canSpeed && !canLatency {
			return false
		}
		if needMode == ProbeModeLatency && !canLatency {
			return false
		}
		return true
	}
	if now.Sub(h.LastProbedAt) > time.Duration(e.cfg.Probe.TTLSeconds)*time.Second {
		return true
	}
	switch needMode {
	case ProbeModeLatency:
		return canLatency && !h.LatencyValid
	case ProbeModeSpeed:
		if canSpeed {
			return !h.SpeedValid
		}
		// Speed probe will fall back to the latency URL.
		return canLatency && !h.LatencyValid
	}
	return false
}

// autoProbe probes only the targets that are stale, unprobed, recovering from
// an expired circuit, or missing the metric required by needMode.
func (e *Engine) autoProbe(ctx context.Context, needMode string) (bool, error) {
	now := e.now()
	latencyInfo, err := parseURL(e.cfg.Probe.LatencyURL, true)
	if err != nil {
		return false, err
	}
	speedInfo, err := parseURL(e.cfg.Probe.SpeedURL, true)
	if err != nil {
		return false, err
	}
	var ids []string
	for _, m := range e.registry().Enabled() {
		_, canSpeed, _ := MatchRoute(m, speedInfo, true)
		_, canLatency, _ := MatchRoute(m, latencyInfo, true)
		h := e.healthSnapshot(m.ID)
		if e.targetNeedsProbe(h, needMode, now, canLatency, canSpeed) {
			ids = append(ids, m.ID)
		}
	}
	if e.cfg.EnableDirect {
		h := e.healthSnapshot(DirectID)
		if e.targetNeedsProbe(h, needMode, now, true, true) {
			ids = append(ids, DirectID)
		}
	}
	if len(ids) == 0 {
		return false, nil
	}
	_, err = e.Probe(ctx, ProbeOptions{Mode: needMode, MirrorIDs: ids})
	if err != nil {
		return false, err
	}
	return true, nil
}
