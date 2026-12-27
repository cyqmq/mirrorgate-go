// Package gateway provides a local HTTP gateway that exposes MirrorGate's
// routing to any HTTP client (browsers, git, curl, package managers, ...).
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mirrorgate/core"
)

// Config configures a gateway Server.
type Config struct {
	// Engine is required.
	Engine *core.Engine
	// Listen is the TCP address used by ListenAndServe. Default 127.0.0.1:8787.
	Listen string
	// MaxBodyBytes bounds buffered POST bodies (git smart HTTP, LFS batch).
	// Default 64 MiB.
	MaxBodyBytes int64
	// AllowedOrigins lists browser Origins permitted to call the gateway.
	// Empty means all cross-origin browser requests are rejected (native
	// clients and curl do not send Origin and are unaffected).
	AllowedOrigins []string
}

// Server is the HTTP gateway.
type Server struct {
	engine *core.Engine
	cfg    Config
	client *http.Client
}

const (
	defaultMaxBody    = int64(64 << 20)
	maxErrorBodyBytes = 64 << 10
)

// New creates a gateway server.
func New(cfg Config) (*Server, error) {
	if cfg.Engine == nil {
		return nil, fmt.Errorf("%w: gateway requires an engine", core.ErrInvalidConfig)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8787"
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBody
	}
	return &Server{engine: cfg.Engine, cfg: cfg, client: cfg.Engine.HTTPClient()}, nil
}

// Handler returns the gateway's http.Handler (useful with httptest or custom servers).
func (s *Server) Handler() http.Handler { return s }

// ListenAddr returns the configured listen address.
func (s *Server) ListenAddr() string { return s.cfg.Listen }

// ListenAndServe listens on cfg.Listen and serves until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		err := <-errCh
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "cross-origin browser requests are not allowed")
		return
	}
	path := r.URL.Path
	switch {
	case path == "/healthz":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeMethodNotAllowed(w, "GET, HEAD")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "mirrorgate", "version": core.Version})
	case path == "/":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, "GET")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"service": "mirrorgate-gateway", "version": core.Version,
			"endpoints": []string{"/gh/<host>/<path>", "/api/status", "/api/mirrors", "/api/route?url=", "/api/resolve?url=", "/api/probe", "/healthz"},
			"example":   "/gh/github.com/octocat/Hello-World/archive/refs/heads/master.zip",
		})
	case strings.HasPrefix(path, "/api/"):
		s.serveAPI(w, r)
	case strings.HasPrefix(r.URL.EscapedPath(), "/gh/"):
		s.serveGitHub(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	for _, o := range s.cfg.AllowedOrigins {
		if o == "*" || strings.EqualFold(strings.TrimRight(o, "/"), strings.TrimRight(origin, "/")) {
			return true
		}
	}
	return false
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/status":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, "GET")
			return
		}
		writeJSON(w, http.StatusOK, s.engine.Snapshot())
	case "/api/mirrors":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, "GET")
			return
		}
		snap := s.engine.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"directEnabled": snap.DirectEnabled, "mirrors": snap.Mirrors, "generatedAt": snap.GeneratedAt,
		})
	case "/api/route", "/api/resolve":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, "GET")
			return
		}
		s.serveRouteAPI(w, r)
	case "/api/probe":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, "POST")
			return
		}
		s.serveProbeAPI(w, r)
	default:
		writeError(w, http.StatusNotFound, "unknown api endpoint")
	}
}

func parseRouteQuery(r *http.Request) (string, core.RouteOptions, error) {
	q := r.URL.Query()
	target := strings.TrimSpace(q.Get("url"))
	if target == "" {
		return "", core.RouteOptions{}, fmt.Errorf("missing url query parameter")
	}
	opts := core.RouteOptions{
		Strategy:  strings.TrimSpace(q.Get("strategy")),
		ProbeMode: strings.TrimSpace(q.Get("probeMode")),
		Key:       q.Get("key"),
	}
	if v := q.Get("fresh"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", opts, fmt.Errorf("invalid fresh value %q", v)
		}
		opts.Fresh = b
	}
	if v := q.Get("sensitive"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", opts, fmt.Errorf("invalid sensitive value %q", v)
		}
		opts.Sensitive = b
	}
	for _, x := range strings.Split(q.Get("exclude"), ",") {
		if x = strings.TrimSpace(x); x != "" {
			opts.Exclude = append(opts.Exclude, x)
		}
	}
	return target, opts, nil
}

func (s *Server) serveRouteAPI(w http.ResponseWriter, r *http.Request) {
	target, opts, err := parseRouteQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	decision, err := s.engine.Route(r.Context(), target, opts)
	if err != nil && decision == nil {
		writeRouteError(w, err)
		return
	}
	if r.URL.Path == "/api/resolve" {
		if decision.Selected == nil {
			writeError(w, http.StatusBadGateway, "no eligible route")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"url": decision.Selected.URL, "mirrorId": decision.Selected.MirrorID,
			"mirrorName": decision.Selected.MirrorName, "direct": decision.Selected.Direct,
			"strategy": decision.Strategy, "effectiveStrategy": decision.EffectiveStrategy,
			"kind": decision.Kind, "score": decision.Selected.Score, "why": decision.Why,
		})
		return
	}
	// Route returns a populated decision even when ErrNoRoute is reported, so
	// callers can inspect candidates and reasons.
	writeJSON(w, http.StatusOK, decision)
}

func writeRouteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, core.ErrInvalidURL), errors.Is(err, core.ErrUnknownStrategy), errors.Is(err, core.ErrInvalidConfig):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, core.ErrNoRoute):
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) serveProbeAPI(w http.ResponseWriter, r *http.Request) {
	var opts core.ProbeOptions
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil {
			writeError(w, http.StatusBadRequest, "invalid probe options: "+err.Error())
			return
		}
	}
	if opts.Mode == "" {
		opts.Mode = r.URL.Query().Get("mode")
	}
	// The probe URL override is attacker-controlled here; restrict it to public
	// GitHub hosts so an exposed gateway cannot be used as an SSRF primitive.
	if opts.URL != "" {
		if pinfo, perr := core.ParseGitHubURL(opts.URL); perr != nil || !pinfo.GitHub {
			writeError(w, http.StatusBadRequest, "probe url must be a public GitHub URL")
			return
		}
	}
	report, err := s.engine.Probe(r.Context(), opts)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

type bufferedResponse struct {
	status   int
	header   http.Header
	body     []byte
	mirrorID string
}

func (s *Server) serveGitHub(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		writeMethodNotAllowed(w, "GET, HEAD, POST")
		return
	}
	target, err := targetFromEscapedPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := core.ParseGitHubURL(target)
	if err != nil || !info.GitHub {
		writeError(w, http.StatusBadRequest, "only GitHub URLs under /gh/<github-host>/<path> are allowed")
		return
	}

	var body []byte
	if r.Method == http.MethodPost {
		limited := http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
		body, err = io.ReadAll(limited)
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", s.cfg.MaxBodyBytes))
			} else {
				writeError(w, http.StatusBadRequest, "read request body: "+err.Error())
			}
			return
		}
	}

	sensitive := r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != ""
	strategy := strings.TrimSpace(r.Header.Get("X-MirrorGate-Strategy"))
	decision, rerr := s.engine.Route(r.Context(), target, core.RouteOptions{Strategy: strategy, Sensitive: sensitive})
	if decision == nil {
		writeRouteError(w, rerr)
		return
	}
	if decision.Selected == nil {
		writeError(w, http.StatusBadGateway, "no eligible route: "+rerr.Error())
		return
	}

	baseHeaders := make(http.Header, len(r.Header))
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-mirrorgate-") || lk == "host" || lk == "content-length" {
			continue
		}
		baseHeaders[k] = append([]string(nil), vals...)
	}
	stripHopByHop(baseHeaders)
	if baseHeaders.Get("Accept-Encoding") == "" {
		baseHeaders.Set("Accept-Encoding", "identity")
	}

	var lastResp *bufferedResponse
	var debug []string
	for i := range decision.Candidates {
		c := decision.Candidates[i]
		if !c.Eligible {
			continue
		}
		if r.Context().Err() != nil {
			return
		}
		var bodyReader io.Reader
		if r.Method == http.MethodPost {
			bodyReader = bytes.NewReader(body)
		}
		outReq, reqErr := http.NewRequestWithContext(r.Context(), r.Method, c.URL, bodyReader)
		if reqErr != nil {
			s.engine.ReportFailure(c.MirrorID, 0, 0, reqErr.Error())
			debug = append(debug, c.MirrorID+": "+reqErr.Error())
			continue
		}
		for k, vals := range baseHeaders {
			for _, v := range vals {
				outReq.Header.Add(k, v)
			}
		}
		if r.Method == http.MethodPost {
			outReq.ContentLength = int64(len(body))
		}

		resp, derr := s.client.Do(outReq)
		if derr != nil {
			if r.Context().Err() != nil {
				return
			}
			s.engine.ReportFailure(c.MirrorID, 0, 0, derr.Error())
			debug = append(debug, c.MirrorID+": "+derr.Error())
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotModified {
			copyResponseHeaders(w.Header(), resp.Header)
			w.Header().Set("X-MirrorGate-Mirror", c.MirrorID)
			w.WriteHeader(resp.StatusCode)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			var copied int64
			streamStart := time.Now()
			if r.Method != http.MethodHead && resp.StatusCode != http.StatusNotModified {
				buf := make([]byte, 64*1024)
				n, copyErr := io.CopyBuffer(w, resp.Body, buf)
				copied = n
				if copyErr != nil && r.Context().Err() == nil {
					// The mirror dropped the body mid-stream: report a failure so
					// a broken stream opens the circuit instead of counting as ok.
					_ = resp.Body.Close()
					s.engine.ReportFailure(c.MirrorID, 0, 0, "stream: "+copyErr.Error())
					return
				}
			}
			_ = resp.Body.Close()
			// Passive throughput feedback: measured bytes/second of this real
			// request feed the mirror's speed EWMA alongside active probes.
			speedBps := 0.0
			if elapsed := time.Since(streamStart).Seconds(); elapsed > 0 && copied > 0 {
				speedBps = float64(copied) / elapsed
			}
			s.engine.ReportSuccessWithSpeed(c.MirrorID, speedBps)
			return
		}

		// Non-success: buffer a bounded error response for potential relay.
		br := &bufferedResponse{status: resp.StatusCode, header: resp.Header.Clone(), mirrorID: c.MirrorID}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
		_ = resp.Body.Close()
		if len(raw) > maxErrorBodyBytes {
			raw = append(raw[:maxErrorBodyBytes], []byte("\n[response truncated by mirrorgate]")...)
			br.header.Del("Content-Encoding")
			br.header.Del("Content-Length")
			br.header.Set("Content-Type", "text/plain; charset=utf-8")
		}
		br.body = raw
		lastResp = br
		status := resp.StatusCode
		retryAfter := core.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if core.IsMirrorFailureStatus(status) {
			if r.Context().Err() == nil {
				s.engine.ReportFailure(c.MirrorID, status, retryAfter, fmt.Sprintf("http %d", status))
			}
		}
		debug = append(debug, fmt.Sprintf("%s: http %d", c.MirrorID, status))
		// Authoritative client errors from direct GitHub should be relayed
		// immediately rather than masked by mirrors that may return 404 for
		// unsupported URL shapes.
		if c.Direct && (status == http.StatusUnauthorized || status == http.StatusNotFound || status == http.StatusGone) {
			break
		}
	}

	if lastResp != nil {
		copyResponseHeaders(w.Header(), lastResp.header)
		w.Header().Set("X-MirrorGate-Mirror", lastResp.mirrorID)
		w.WriteHeader(lastResp.status)
		_, _ = w.Write(lastResp.body)
		return
	}
	writeError(w, http.StatusBadGateway, "all candidates failed: "+strings.Join(debug, "; "))
}

func targetFromEscapedPath(r *http.Request) (string, error) {
	esc := r.URL.EscapedPath()
	const prefix = "/gh/"
	if !strings.HasPrefix(esc, prefix) {
		return "", fmt.Errorf("not a gateway path")
	}
	rest := strings.TrimPrefix(esc, prefix)
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return "", fmt.Errorf("expected /gh/<github-host>/<path>")
	}
	hostRaw, pathEsc := rest[:slash], rest[slash+1:]
	host, err := url.PathUnescape(hostRaw)
	if err != nil {
		return "", fmt.Errorf("invalid host encoding")
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !core.IsGitHubHost(host) {
		return "", fmt.Errorf("host %q is not an allowed GitHub host", host)
	}
	// Reject path traversal dot segments; they have no legitimate use here.
	for _, seg := range strings.Split(pathEsc, "/") {
		dec, _ := url.PathUnescape(seg)
		if dec == "." || dec == ".." {
			return "", fmt.Errorf("dot segments are not allowed")
		}
	}
	target := "https://" + host + "/" + pathEsc
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	return target, nil
}

var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func stripHopByHop(h http.Header) {
	for _, conn := range h.Values("Connection") {
		for _, field := range strings.Split(conn, ",") {
			if field = strings.TrimSpace(field); field != "" {
				h.Del(field)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

func copyResponseHeaders(dst, src http.Header) {
	clean := src.Clone()
	stripHopByHop(clean)
	for k, vals := range clean {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}
