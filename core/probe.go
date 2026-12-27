package core

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type probeTarget struct {
	mirror Mirror
	direct bool
	id     string
	name   string
}

// Probe runs latency or throughput probes against enabled mirrors (and the
// direct endpoint, when enabled) or against the explicitly listed mirror IDs.
func (e *Engine) Probe(ctx context.Context, opts ProbeOptions) (*ProbeReport, error) {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = e.cfg.Probe.Mode
	}
	if !validProbeMode(mode) {
		return nil, fmt.Errorf("%w: probe mode must be %q or %q", ErrInvalidConfig, ProbeModeLatency, ProbeModeSpeed)
	}
	bytesLimit := opts.Bytes
	if bytesLimit == 0 {
		bytesLimit = e.cfg.Probe.Bytes
	}
	if bytesLimit < 0 {
		return nil, fmt.Errorf("%w: bytes must not be negative", ErrInvalidConfig)
	}
	if bytesLimit > MaxProbeBytes {
		bytesLimit = MaxProbeBytes
	}
	timeoutMS := opts.TimeoutMS
	if timeoutMS == 0 {
		timeoutMS = e.cfg.Probe.TimeoutMS
	}
	if timeoutMS < 0 {
		return nil, fmt.Errorf("%w: timeoutMs must not be negative", ErrInvalidConfig)
	}
	concurrency := opts.Concurrency
	if concurrency == 0 {
		concurrency = e.cfg.Probe.Concurrency
	}
	if concurrency < 0 {
		return nil, fmt.Errorf("%w: concurrency must not be negative", ErrInvalidConfig)
	}
	samples := opts.Samples
	if samples == 0 {
		samples = e.cfg.Probe.Samples
	}
	if samples < 1 || samples > MaxProbeSamples {
		return nil, fmt.Errorf("%w: samples must be between 1 and %d", ErrInvalidConfig, MaxProbeSamples)
	}

	targets, err := e.selectProbeTargets(opts.MirrorIDs)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: no enabled mirrors to probe", ErrNoRoute)
	}

	// Resolve the canonical probe source URL for the requested mode.
	sourceRaw := opts.URL
	if sourceRaw == "" {
		if mode == ProbeModeLatency {
			sourceRaw = e.cfg.Probe.LatencyURL
		} else {
			sourceRaw = e.cfg.Probe.SpeedURL
		}
	}
	source, err := parseURL(strings.TrimSpace(sourceRaw), true)
	if err != nil {
		return nil, err
	}
	latencySource, _ := parseURL(e.cfg.Probe.LatencyURL, true)

	started := e.now()
	results := make([]ProbeResult, len(targets))
	sem := make(chan struct{}, maxInt(concurrency, 1))
	var wg sync.WaitGroup
	for i := range targets {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			t := targets[idx]
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[idx] = ProbeResult{
					MirrorID: t.id, MirrorName: t.name, Direct: t.direct, Mode: mode,
					Error: ctx.Err().Error(), ProbedAt: e.now(),
				}
				return
			}
			defer func() { <-sem }()
			results[idx] = e.probeTarget(ctx, t, mode, source, latencySource, bytesLimit, time.Duration(timeoutMS)*time.Millisecond, samples)
		}(i)
	}
	wg.Wait()

	now := e.now()
	e.mu.Lock()
	for i := range results {
		r := &results[i]
		if r.Skipped {
			continue
		}
		e.applyProbeResultLocked(r, now)
	}
	e.mu.Unlock()
	_ = e.saveState()

	report := &ProbeReport{
		Mode:       mode,
		ProbeURL:   probeSourceDisplay(mode, source),
		StartedAt:  started,
		DurationMS: round(float64(now.Sub(started).Microseconds())/1000, 2),
		Total:      len(results),
		Results:    results,
	}
	for _, r := range results {
		if r.OK {
			report.OKCount++
		}
	}
	sortProbeResults(report.Results, mode)
	if len(report.Results) > 0 && report.Results[0].OK {
		report.Best = report.Results[0].MirrorID
	} else {
		for _, r := range report.Results {
			if r.OK {
				report.Best = r.MirrorID
				break
			}
		}
	}
	return report, nil
}

func probeSourceDisplay(mode string, source URLInfo) string {
	if mode == ProbeModeSpeed && source.Kind == KindOther {
		return source.Original
	}
	return source.FullURL()
}

// selectProbeTargets resolves ProbeOptions.MirrorIDs or returns all active targets.
func (e *Engine) selectProbeTargets(ids []string) ([]probeTarget, error) {
	var targets []probeTarget
	if len(ids) > 0 {
		seen := map[string]bool{}
		for _, raw := range ids {
			id := strings.ToLower(strings.TrimSpace(raw))
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if id == DirectID {
				if !e.cfg.EnableDirect {
					return nil, fmt.Errorf("%w: %s (direct endpoint is disabled)", ErrMirrorNotFound, DirectID)
				}
				targets = append(targets, probeTarget{direct: true, id: DirectID, name: "GitHub Direct"})
				continue
			}
			m, ok := e.registry().Get(id)
			if !ok {
				return nil, fmt.Errorf("%w: %s", ErrMirrorNotFound, id)
			}
			if m.Disabled {
				return nil, fmt.Errorf("%w: mirror %s is disabled", ErrMirrorNotFound, id)
			}
			targets = append(targets, probeTarget{mirror: m, id: m.ID, name: m.Name})
		}
		return targets, nil
	}
	for _, m := range e.registry().Enabled() {
		targets = append(targets, probeTarget{mirror: m, id: m.ID, name: m.Name})
	}
	if e.cfg.EnableDirect {
		targets = append(targets, probeTarget{direct: true, id: DirectID, name: "GitHub Direct"})
	}
	return targets, nil
}

// probeTarget probes one mirror. For speed probes, mirrors that cannot serve
// the speed URL (e.g. native raw-only mirrors) fall back to the latency URL.
func (e *Engine) probeTarget(ctx context.Context, t probeTarget, mode string, source, latencySource URLInfo, bytesLimit int64, timeout time.Duration, samples int) ProbeResult {
	res := ProbeResult{MirrorID: t.id, MirrorName: t.name, Direct: t.direct, Mode: mode, Samples: samples}
	actualMode := mode
	useSource := source
	useLatencyFallback := false
	var targetURL string
	if t.direct {
		targetURL = DirectTarget(source)
	} else {
		u, ok, reason := MatchRoute(t.mirror, source, true)
		if ok {
			targetURL = u
		}
		if !ok && mode == ProbeModeSpeed {
			if lu, lok, _ := MatchRoute(t.mirror, latencySource, true); lok {
				targetURL = lu
				actualMode = ProbeModeLatency
				useSource = latencySource
				useLatencyFallback = true
				ok = true
			}
		}
		if !ok {
			res.TargetURL = targetURLHint(t, source)
			res.Error = "mirror cannot serve probe URL: " + reason
			res.Skipped = true
			res.ProbedAt = e.now()
			return res
		}
	}
	if useLatencyFallback {
		res.Mode = ProbeModeLatency
		res.Fallback = true
	}
	res.TargetURL = targetURL

	limit := int64(latencyProbeReadLimit)
	if actualMode == ProbeModeSpeed {
		limit = bytesLimit
	}
	canonicalLatency := useSource.Original == DefaultLatencyProbeURL
	canonicalSpeed := actualMode == ProbeModeSpeed && useSource.Original == DefaultSpeedProbeURL

	var oks []probeSample
	var lastFail probeSample
	for i := 0; i < samples; i++ {
		if ctx.Err() != nil {
			lastFail = probeSample{err: ctx.Err().Error(), errKind: errCanceled}
			break
		}
		s := e.runProbeSample(ctx, targetURL, limit, timeout, actualMode, canonicalLatency, canonicalSpeed)
		if s.ok {
			oks = append(oks, s)
		} else {
			lastFail = s
		}
	}
	res.ProbedAt = e.now()
	if len(oks) == 0 {
		res.Error = lastFail.err
		if res.Error == "" {
			res.Error = "probe failed"
		}
		res.StatusCode = lastFail.statusCode
		res.retryAfter = lastFail.retryAfter
		return res
	}
	if len(oks) != samples {
		res.Error = fmt.Sprintf("%d/%d probe samples failed: %s", samples-len(oks), samples, lastFail.err)
		res.StatusCode = lastFail.statusCode
		res.retryAfter = lastFail.retryAfter
		return res
	}
	okRes := aggregateSamples(oks, actualMode)
	res.OK = true
	res.StatusCode = okRes.statusCode
	res.LatencyMS = round(okRes.latency.Seconds()*1000, 2)
	res.TotalMS = round(okRes.total.Seconds()*1000, 2)
	res.Bytes = okRes.n
	if actualMode == ProbeModeSpeed {
		res.SpeedBps = round(okRes.speed, 0)
	}
	return res
}

func targetURLHint(t probeTarget, source URLInfo) string {
	if t.direct {
		return DirectTarget(source)
	}
	return source.Original
}

type sampleErrKind int

const (
	errNone sampleErrKind = iota
	errNetwork
	errTimeout
	errCanceled
	errStatus
	errBody
	errValidation
)

type probeSample struct {
	ok         bool
	statusCode int
	latency    time.Duration
	total      time.Duration
	readDur    time.Duration
	n          int64
	speed      float64
	retryAfter time.Duration
	err        string
	errKind    sampleErrKind
}

func (e *Engine) runProbeSample(parent context.Context, targetURL string, limit int64, timeout time.Duration, mode string, canonicalLatency, canonicalSpeed bool) probeSample {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return probeSample{err: "build probe request: " + err.Error(), errKind: errNetwork}
	}
	req.Header.Set("User-Agent", e.cfg.UserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", limit-1))

	start := time.Now()
	var firstByteNs atomic.Int64
	var fbOnce sync.Once
	trace := &httptrace.ClientTrace{
		GotFirstResponseByte: func() {
			fbOnce.Do(func() { firstByteNs.Store(time.Now().UnixNano()) })
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))

	resp, err := e.client.Do(req)
	if err != nil {
		kind := errNetwork
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kind = errTimeout
			err = fmt.Errorf("timeout after %s", timeout)
		} else if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			kind = errCanceled
		}
		return probeSample{err: err.Error(), errKind: kind}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return probeSample{
			statusCode: resp.StatusCode,
			retryAfter: retryAfter,
			err:        fmt.Sprintf("http %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)),
			errKind:    errStatus,
		}
	}
	firstByte := time.Now()
	if ns := firstByteNs.Load(); ns != 0 {
		firstByte = time.Unix(0, ns)
	}

	// Some mirrors (notably CDN-fronted proxies) force gzip/deflate even when
	// the client asked for identity. Decode so the payload can be validated;
	// gzip.NewReader consumes only the header, keeping latency measurements fair.
	var bodyReader io.Reader = resp.Body
	if ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); ce != "" && ce != "identity" {
		switch ce {
		case "gzip", "x-gzip":
			gz, gerr := gzip.NewReader(resp.Body)
			if gerr != nil {
				return probeSample{statusCode: resp.StatusCode, err: "decode gzip probe response: " + gerr.Error(), errKind: errValidation}
			}
			defer gz.Close()
			bodyReader = gz
		case "deflate":
			fr := flate.NewReader(resp.Body)
			defer fr.Close()
			bodyReader = fr
		default:
			return probeSample{statusCode: resp.StatusCode, err: "unsupported Content-Encoding in probe response: " + ce, errKind: errValidation}
		}
	}

	buf := make([]byte, 32*1024)
	var body bytes.Buffer
	var n int64
	var readErr error
	for n < limit {
		want := int64(len(buf))
		if rem := limit - n; rem < want {
			want = rem
		}
		nr, er := bodyReader.Read(buf[:want])
		if nr > 0 {
			if body.Len() < 512 {
				take := 512 - body.Len()
				if take > nr {
					take = nr
				}
				body.Write(buf[:take])
			}
			n += int64(nr)
		}
		if er != nil {
			if er != io.EOF {
				readErr = er
			}
			break
		}
	}
	end := time.Now()
	if readErr != nil {
		kind := errBody
		if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kind = errTimeout
		}
		return probeSample{statusCode: resp.StatusCode, err: "read body: " + readErr.Error(), errKind: kind}
	}
	if err := validateProbeBody(targetURL, body.Bytes(), resp.Header.Get("Content-Type"), mode, canonicalLatency, canonicalSpeed); err != nil {
		return probeSample{statusCode: resp.StatusCode, err: err.Error(), errKind: errValidation}
	}

	readDur := end.Sub(firstByte)
	if readDur <= 0 {
		readDur = time.Microsecond
	}
	s := probeSample{
		ok:         true,
		statusCode: resp.StatusCode,
		latency:    firstByte.Sub(start),
		total:      end.Sub(start),
		readDur:    readDur,
		n:          n,
		speed:      float64(n) / readDur.Seconds(),
	}
	return s
}

func validateProbeBody(targetURL string, prefix []byte, contentType, mode string, canonicalLatency, canonicalSpeed bool) error {
	trimmed := bytes.TrimSpace(prefix)
	if len(trimmed) == 0 {
		return fmt.Errorf("invalid probe response: empty body")
	}
	lowerURL := strings.ToLower(targetURL)
	if u := strings.IndexAny(lowerURL, "?#"); u >= 0 {
		lowerURL = lowerURL[:u]
	}
	targetIsHTML := strings.HasSuffix(lowerURL, ".html") || strings.HasSuffix(lowerURL, ".htm") || strings.HasSuffix(lowerURL, "/")
	lowerCT := strings.ToLower(contentType)
	isHTML := strings.Contains(lowerCT, "text/html") || bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<!doctype html")) || bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<html"))
	if isHTML && !targetIsHTML {
		return fmt.Errorf("invalid probe response: got an HTML page instead of the probe resource")
	}
	if canonicalLatency {
		if string(trimmed) != "Hello World!" {
			return fmt.Errorf("invalid probe response: unexpected content for latency probe")
		}
	}
	if canonicalSpeed {
		if len(prefix) < 4 || prefix[0] != 'P' || prefix[1] != 'K' ||
			!(prefix[2] == 3 && prefix[3] == 4) && !(prefix[2] == 5 && prefix[3] == 6) && !(prefix[2] == 7 && prefix[3] == 8) {
			return fmt.Errorf("invalid probe response: speed probe target is not a ZIP archive")
		}
	}
	_ = mode
	return nil
}

func aggregateSamples(samples []probeSample, mode string) probeSample {
	lat := make([]time.Duration, len(samples))
	tot := make([]time.Duration, len(samples))
	spd := make([]float64, len(samples))
	var bytesRead int64
	for i, s := range samples {
		lat[i] = s.latency
		tot[i] = s.total
		spd[i] = s.speed
		bytesRead = s.n
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	sort.Slice(tot, func(i, j int) bool { return tot[i] < tot[j] })
	sort.Float64s(spd)
	mid := len(samples) / 2
	return probeSample{
		ok:         true,
		statusCode: samples[0].statusCode,
		latency:    lat[mid],
		total:      tot[mid],
		n:          bytesRead,
		speed:      spd[mid],
	}
}

// applyProbeResultLocked folds one probe result into health state. Caller holds e.mu.
func (e *Engine) applyProbeResultLocked(r *ProbeResult, now time.Time) {
	h := e.ensureHealthLocked(r.MirrorID)
	alpha := e.cfg.Probe.EWMA
	p := e.cfg.Probe
	hadHistory := h.Probes > 0 || !h.LastOutcomeAt.IsZero()
	h.Probes++
	h.LastMode = r.Mode
	h.LastStatusCode = r.StatusCode
	h.LastProbedAt = now
	h.LastOutcomeAt = now
	if r.OK {
		h.Successes++
		if hadHistory {
			h.Reliability = h.Reliability + alpha*(1-h.Reliability)
		} else {
			h.Reliability = 1
		}
		h.ConsecutiveFailures = 0
		h.CircuitLevel = 0
		h.CircuitOpenUntil = time.Time{}
		h.Available = true
		h.LastError = ""
		h.LastSuccessAt = now
		if r.LatencyMS > 0 {
			if h.LatencyValid {
				h.LatencyMS = round(h.LatencyMS*(1-alpha)+r.LatencyMS*alpha, 2)
			} else {
				h.LatencyMS = round(r.LatencyMS, 2)
			}
			h.LatencyValid = true
		}
		if r.Mode == ProbeModeSpeed {
			if h.SpeedValid {
				h.SpeedBps = round(h.SpeedBps*(1-alpha)+r.SpeedBps*alpha, 0)
			} else {
				h.SpeedBps = round(r.SpeedBps, 0)
			}
			h.SpeedValid = true
		} else {
			// A latency-mode probe invalidates previously measured throughput;
			// the mirror has not been measured with a range request since.
			h.SpeedValid = false
			h.SpeedBps = 0
		}
	} else {
		if hadHistory {
			h.Reliability = h.Reliability * (1 - alpha)
		} else {
			h.Reliability = 0
		}
		h.Available = false
		h.LatencyValid = false
		h.SpeedValid = false
		h.LatencyMS = 0
		h.SpeedBps = 0
		reason := r.Error
		if reason == "" {
			reason = "probe failed"
		}
		maxCD := time.Duration(p.MaxCooldownSeconds) * time.Second
		if r.retryAfter > 0 {
			if r.retryAfter > maxCD {
				r.retryAfter = maxCD
			}
			h.ConsecutiveFailures++
			h.LastError = reason
			h.CircuitOpenUntil = now.Add(r.retryAfter)
			if h.CircuitLevel < 10 {
				h.CircuitLevel++
			}
		} else {
			e.registerFailureLocked(h, now, r.StatusCode, 0, reason)
		}
	}
}

func sortProbeResults(results []ProbeResult, mode string) {
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.OK != b.OK {
			return a.OK
		}
		if !a.OK {
			return false
		}
		if mode == ProbeModeLatency {
			if a.LatencyMS != b.LatencyMS {
				return a.LatencyMS < b.LatencyMS
			}
		} else {
			if a.SpeedBps != b.SpeedBps {
				return a.SpeedBps > b.SpeedBps
			}
			if a.LatencyMS != b.LatencyMS {
				return a.LatencyMS < b.LatencyMS
			}
		}
		return a.MirrorID < b.MirrorID
	})
}
