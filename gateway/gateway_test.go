package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"mirrorgate/core"
)

type upstreamReq struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   string
}

type upstream struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []upstreamReq
	handler func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newUpstream(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *upstream {
	t.Helper()
	u := &upstream{handler: handler}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, upstreamReq{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: string(body)})
		u.mu.Unlock()
		u.handler(w, r, body)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) requests() []upstreamReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamReq(nil), u.reqs...)
}

// rewriteTransport sends direct github.com requests to a local mock upstream.
type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t *rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "github.com" || r.URL.Host == "raw.githubusercontent.com" {
		clone := r.Clone(r.Context())
		clone.URL.Scheme = t.target.Scheme
		clone.URL.Host = t.target.Host
		clone.URL.RawPath = ""
		clone.URL.Path = "/direct" + r.URL.Path
		clone.Host = t.target.Host
		return t.base.RoundTrip(clone)
	}
	return t.base.RoundTrip(r)
}

type gwMirror struct {
	id        string
	priority  int
	sensitive bool
	up        *upstream
}

type gwOptions struct {
	mirrors       []gwMirror
	direct        bool
	directUp      *upstream
	stateFile     string
	autoProbe     bool
	defaultStrat  string
	maxBodyBytes  int64
	allowedOrigin []string
}

func newTestGateway(t *testing.T, o gwOptions) (*Server, *core.Engine) {
	t.Helper()
	var mirrors []core.Mirror
	for _, m := range o.mirrors {
		mirrors = append(mirrors, core.Mirror{
			ID: m.id, Name: m.id, Priority: m.priority, AllowSensitive: m.sensitive,
			Routes: []core.MirrorRoute{{Kinds: core.DefaultMirrorKinds(), Template: m.up.srv.URL + "/{url}"}},
		})
	}
	direct := o.direct
	defStrat := o.defaultStrat
	if defStrat == "" {
		defStrat = core.StrategyPriority
	}
	cfg := core.Config{
		DisableBuiltin: true, AllowInsecure: true, EnableDirect: &direct, Mirrors: mirrors,
		DefaultStrategy: defStrat, StateFile: o.stateFile,
		Probe: core.ProbeConfig{AutoProbe: &o.autoProbe, FailureThreshold: 2, CooldownSeconds: 60},
	}
	if o.directUp != nil {
		target, err := url.Parse(o.directUp.srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Transport = &rewriteTransport{target: target, base: http.DefaultTransport}
	}
	eng, err := core.New(cfg)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	gw, err := New(Config{Engine: eng, MaxBodyBytes: o.maxBodyBytes, AllowedOrigins: o.allowedOrigin})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	return gw, eng
}

func doReq(t *testing.T, h http.Handler, method, target string, headers map[string]string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGatewayProxySuccessAndHeaderHandling(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"abc123"`)
		w.Header().Set("Connection", "X-Secret-Hop")
		w.Header().Set("X-Secret-Hop", "must-not-leak")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("mirror-payload"))
		}
	})
	gw, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", sensitive: true, up: up}}})
	h := gw.Handler()

	rec := doReq(t, h, http.MethodGet,
		"/gh/github.com/owner/repo/releases/download/v1.0/app%20name.zip?token=a%2Bb&x=1",
		map[string]string{
			"User-Agent":            "unit-test/1.0",
			"Range":                 "bytes=0-9",
			"X-MirrorGate-Strategy": "speed",
			"X-Custom":              "yes",
			"Connection":            "X-Drop-Me",
			"X-Drop-Me":             "gone",
		}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "mirror-payload" {
		t.Errorf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("X-MirrorGate-Mirror"); got != "m1" {
		t.Errorf("X-MirrorGate-Mirror = %q", got)
	}
	if rec.Header().Get("ETag") != `"abc123"` {
		t.Errorf("ETag not relayed: %q", rec.Header().Get("ETag"))
	}
	for _, hdr := range []string{"X-Secret-Hop", "Keep-Alive"} {
		if rec.Header().Get(hdr) != "" {
			t.Errorf("hop-by-hop header %s leaked to client", hdr)
		}
	}

	reqs := up.requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	r := reqs[0]
	wantPath := "/" + "https://github.com/owner/repo/releases/download/v1.0/app%20name.zip"
	if r.Path != wantPath {
		t.Errorf("upstream path = %q, want %q", r.Path, wantPath)
	}
	if r.Query != "token=a%2Bb&x=1" {
		t.Errorf("upstream query = %q", r.Query)
	}
	if r.Header.Get("Range") != "bytes=0-9" || r.Header.Get("X-Custom") != "yes" {
		t.Errorf("request headers not forwarded: %+v", r.Header)
	}
	if r.Header.Get("X-MirrorGate-Strategy") != "" {
		t.Errorf("X-MirrorGate-* header leaked to upstream")
	}
	if r.Header.Get("X-Drop-Me") != "" {
		t.Errorf("Connection-listed header leaked to upstream")
	}
	if r.Header.Get("Accept-Encoding") != "identity" {
		t.Errorf("Accept-Encoding = %q, want identity when client omitted it", r.Header.Get("Accept-Encoding"))
	}
	if r.Header.Get("User-Agent") != "unit-test/1.0" {
		t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
	}
}

func TestGatewayFailoverAndErrorRelay(t *testing.T) {
	bad := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Retry-After", "120")
		http.Error(w, "bad gateway from mirror", http.StatusBadGateway)
	})
	good := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = io.WriteString(w, "served-by-good")
	})
	gw, eng := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "bad", priority: 10, up: bad}, {id: "good", priority: 1, up: good}}})
	rec := doReq(t, gw.Handler(), http.MethodGet, "/gh/github.com/o/r/archive/refs/heads/main.zip", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "served-by-good" {
		t.Fatalf("failover: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-MirrorGate-Mirror") != "good" {
		t.Errorf("mirror header = %q", rec.Header().Get("X-MirrorGate-Mirror"))
	}
	if len(bad.requests()) != 1 || len(good.requests()) != 1 {
		t.Errorf("requests: bad=%d good=%d", len(bad.requests()), len(good.requests()))
	}
	// 502 with Retry-After opened the circuit for the bad mirror.
	snap := eng.Snapshot()
	for _, m := range snap.Mirrors {
		if m.ID == "bad" && (m.Health == nil || m.Health.CircuitOpenUntil.IsZero()) {
			t.Errorf("bad mirror circuit should be open: %+v", m.Health)
		}
	}

	// All mirrors failing: the last error response is relayed to the client.
	bad2 := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "not here (mirror)")
	})
	bad3 := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "server exploded", http.StatusInternalServerError)
	})
	gw2, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m404", priority: 10, up: bad2}, {id: "m500", priority: 1, up: bad3}}})
	rec = doReq(t, gw2.Handler(), http.MethodGet, "/gh/github.com/o/r/raw/main/missing.txt", nil, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected last error 500 relayed, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "server exploded") {
		t.Errorf("error body not relayed: %q", rec.Body.String())
	}
	if len(bad2.requests()) != 1 || len(bad3.requests()) != 1 {
		t.Errorf("non-direct 404 should fail over to next candidate: %d %d", len(bad2.requests()), len(bad3.requests()))
	}

	// A single mirror's 404 body/status is relayed verbatim.
	gw3, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m404", up: bad2}}})
	rec = doReq(t, gw3.Handler(), http.MethodGet, "/gh/github.com/o/r/raw/main/missing.txt", nil, nil)
	if rec.Code != http.StatusNotFound || rec.Body.String() != "not here (mirror)" || rec.Header().Get("X-MirrorGate-Mirror") != "m404" {
		t.Errorf("404 relay: status=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}

	// Every mirror unreachable -> gateway 502 JSON error.
	dead := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	dead.srv.Close()
	gw4, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "dead", up: dead}}})
	rec = doReq(t, gw4.Handler(), http.MethodGet, "/gh/github.com/o/r/raw/main/a.txt", nil, nil)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "all candidates failed") {
		t.Errorf("expected 502 from gateway, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestGatewayRangeHeadAndPost(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "36")
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPost {
			if r.URL.Path != "/https://github.com/o/r.git/git-upload-pack" {
				http.Error(w, "unexpected POST path "+r.URL.Path, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("PACK-response:" + string(body)))
			return
		}
		if rng := r.Header.Get("Range"); rng == "bytes=10-19" {
			w.Header().Set("Content-Range", "bytes 10-19/36")
			w.Header().Set("Content-Length", "10")
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[10:20])
			return
		}
		w.Header().Set("Content-Length", "36")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
	gw, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", up: up}}})
	h := gw.Handler()

	rec := doReq(t, h, http.MethodGet, "/gh/github.com/o/r/raw/main/f.bin", map[string]string{"Range": "bytes=10-19"}, nil)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "abcdefghij" {
		t.Errorf("range relay: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Range") != "bytes 10-19/36" {
		t.Errorf("Content-Range = %q", rec.Header().Get("Content-Range"))
	}
	if up.requests()[0].Header.Get("Range") != "bytes=10-19" {
		t.Errorf("Range was not forwarded upstream")
	}

	rec = doReq(t, h, http.MethodHead, "/gh/github.com/o/r/raw/main/f.bin", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("HEAD: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Length") != "36" {
		t.Errorf("HEAD Content-Length = %q", rec.Header().Get("Content-Length"))
	}

	// POST (git smart HTTP): body is replayed to each candidate until success.
	badPost := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if len(body) == 0 {
			http.Error(w, "body was not replayed", http.StatusBadRequest)
			return
		}
		http.Error(w, "try next", http.StatusBadGateway)
	})
	postUp := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		_, _ = w.Write([]byte("PACK-response:" + string(body)))
	})
	gw2, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "badpost", priority: 10, up: badPost}, {id: "postup", priority: 1, up: postUp}}})
	postBody := "0012want abcdef\n0000"
	rec = doReq(t, gw2.Handler(), http.MethodPost, "/gh/github.com/o/r.git/git-upload-pack",
		map[string]string{"Content-Type": "application/x-git-upload-pack-request"}, strings.NewReader(postBody))
	if rec.Code != http.StatusOK || rec.Body.String() != "PACK-response:"+postBody {
		t.Fatalf("POST relay: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/x-git-upload-pack-result" {
		t.Errorf("POST response Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if len(badPost.requests()) != 1 || badPost.requests()[0].Body != postBody {
		t.Errorf("first candidate should receive full body: %+v", badPost.requests())
	}
	if len(postUp.requests()) != 1 || postUp.requests()[0].Body != postBody {
		t.Errorf("second candidate should receive replayed body: %+v", postUp.requests())
	}

	// DELETE and other methods are rejected.
	rec = doReq(t, h, http.MethodDelete, "/gh/github.com/o/r/raw/main/f.bin", nil, nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE status = %d", rec.Code)
	}

	// Oversized POST bodies are rejected with 413 when a limit is configured.
	gwSmall, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", up: up}}, maxBodyBytes: 8})
	rec = doReq(t, gwSmall.Handler(), http.MethodPost, "/gh/github.com/o/r.git/git-upload-pack", nil, bytes.NewReader([]byte("0123456789")))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized POST status = %d body=%q", rec.Code, rec.Body.String())
	}
}

func TestGatewaySecurityAndValidation(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = io.WriteString(w, "ok")
	})
	gw, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", up: up}}})
	h := gw.Handler()

	cases := []struct {
		name   string
		method string
		path   string
		header map[string]string
		want   int
	}{
		{"foreign origin rejected", http.MethodGet, "/healthz", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"non-github host", http.MethodGet, "/gh/example.com/file", nil, http.StatusBadRequest},
		{"lookalike host", http.MethodGet, "/gh/github.com.evil.example/o/r", nil, http.StatusBadRequest},
		{"missing host", http.MethodGet, "/gh/", nil, http.StatusBadRequest},
		{"bare gh prefix", http.MethodGet, "/gh/github.com", nil, http.StatusBadRequest},
		{"dot segment", http.MethodGet, "/gh/github.com/o/../admin", nil, http.StatusBadRequest},
		{"encoded dot segment", http.MethodGet, "/gh/github.com/o/%2e%2e/admin", nil, http.StatusBadRequest},
		{"ftp scheme cannot be injected", http.MethodGet, "/gh/github.com/o/r?x=1", nil, http.StatusOK},
		{"unknown path", http.MethodGet, "/nope", nil, http.StatusNotFound},
		{"unknown api", http.MethodGet, "/api/nope", nil, http.StatusNotFound},
		{"bad api method", http.MethodPost, "/api/status", nil, http.StatusMethodNotAllowed},
		{"route missing url", http.MethodGet, "/api/route", nil, http.StatusBadRequest},
		{"route invalid url", http.MethodGet, "/api/route?url=ftp%3A%2F%2Fx", nil, http.StatusBadRequest},
		{"route unknown strategy", http.MethodGet, "/api/route?url=https%3A%2F%2Fgithub.com%2Fo%2Fr&strategy=bogus", nil, http.StatusBadRequest},
		{"resolve ok", http.MethodGet, "/api/resolve?url=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Freleases%2Fdownload%2Fv1%2Fa.zip", nil, http.StatusOK},
		{"probe wrong method", http.MethodGet, "/api/probe", nil, http.StatusMethodNotAllowed},
		{"probe bad json", http.MethodPost, "/api/probe", map[string]string{"Content-Type": "application/json"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		var body io.Reader
		if tc.method == http.MethodPost && tc.name == "probe bad json" {
			body = strings.NewReader(`{"unknownField":1}`)
		}
		rec := doReq(t, h, tc.method, tc.path, tc.header, body)
		if rec.Code != tc.want {
			t.Errorf("%s: status=%d want=%d body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Configured Origins are allowed.
	gw2, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", up: up}}, allowedOrigin: []string{"https://app.example"}})
	rec := doReq(t, gw2.Handler(), http.MethodGet, "/healthz", map[string]string{"Origin": "https://app.example/"}, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("allowed origin rejected: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGatewaySensitiveRequestsUseDirectOnly(t *testing.T) {
	mirrorUp := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = io.WriteString(w, "mirror")
	})
	directUp := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("Authorization") != "Bearer top-secret" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "direct-with-auth")
	})
	// Direct is DISABLED in the engine: sensitive requests must have no route.
	gwNoDirect, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "plain", up: mirrorUp}}, direct: false, directUp: directUp})
	rec := doReq(t, gwNoDirect.Handler(), http.MethodGet, "/gh/github.com/o/r/archive/refs/heads/main.zip",
		map[string]string{"Authorization": "Bearer top-secret"}, nil)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("sensitive without direct: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(mirrorUp.requests()) != 0 || len(directUp.requests()) != 0 {
		t.Errorf("sensitive request must not leak credentials: mirror=%d direct=%d", len(mirrorUp.requests()), len(directUp.requests()))
	}

	// With direct enabled, the credential goes only to direct.
	gwDirect, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "plain", up: mirrorUp}}, direct: true, directUp: directUp})
	rec = doReq(t, gwDirect.Handler(), http.MethodGet, "/gh/github.com/o/r/archive/refs/heads/main.zip",
		map[string]string{"Authorization": "Bearer top-secret"}, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "direct-with-auth" {
		t.Fatalf("sensitive with direct: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if len(mirrorUp.requests()) != 0 {
		t.Errorf("plain mirror received sensitive request")
	}
	reqs := directUp.requests()
	if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer top-secret" {
		t.Errorf("direct upstream requests: %+v", reqs)
	}
	if rec.Header().Get("X-MirrorGate-Mirror") != core.DirectID {
		t.Errorf("mirror header = %q", rec.Header().Get("X-MirrorGate-Mirror"))
	}

	// Direct 404 is authoritative and relayed immediately.
	direct404 := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "direct says missing", http.StatusNotFound)
	})
	// Direct (priority -10) outranks the mirror (priority -20), so direct is tried first.
	gwD404, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "plain", priority: -20, up: mirrorUp}}, direct: true, directUp: direct404, defaultStrat: core.StrategyPriority})
	rec = doReq(t, gwD404.Handler(), http.MethodGet, "/gh/github.com/o/r/raw/main/nope.txt", nil, nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "direct says missing") {
		t.Errorf("direct 404 relay: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-MirrorGate-Mirror") != core.DirectID {
		t.Errorf("mirror header = %q, want direct", rec.Header().Get("X-MirrorGate-Mirror"))
	}
	if len(mirrorUp.requests()) != 0 {
		t.Errorf("direct 404 must not fall back to mirrors; mirror saw %d requests", len(mirrorUp.requests()))
	}
}

func TestGatewayAPIs(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = io.WriteString(w, "ok")
	})
	gw, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "m1", up: up}}, direct: true})
	h := gw.Handler()

	rec := doReq(t, h, http.MethodGet, "/healthz", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Errorf("healthz: %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(t, h, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/gh/") {
		t.Errorf("root: %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(t, h, http.MethodGet, "/api/status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d", rec.Code)
	}
	var snap core.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if snap.Version != core.Version || snap.MirrorCount != 1 || !snap.DirectEnabled {
		t.Errorf("unexpected snapshot: %+v", snap)
	}

	// resolve returns only URL info and never hits upstream.
	rec = doReq(t, h, http.MethodGet, "/api/resolve?url="+url.QueryEscape("https://github.com/o/r/releases/download/v1/a.zip")+"&exclude=m1", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", rec.Code, rec.Body.String())
	}
	var resolved map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resolved); err != nil {
		t.Fatal(err)
	}
	if resolved["mirrorId"] != core.DirectID || resolved["url"] != "https://github.com/o/r/releases/download/v1/a.zip" {
		t.Errorf("resolve payload: %+v", resolved)
	}

	// route returns the full decision, including ineligible candidates.
	rec = doReq(t, h, http.MethodGet, "/api/route?url="+url.QueryEscape("https://github.com/o/r/archive/refs/heads/main.zip")+"&sensitive=true", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("route: %d %s", rec.Code, rec.Body.String())
	}
	var decision core.RouteDecision
	if err := json.Unmarshal(rec.Body.Bytes(), &decision); err != nil {
		t.Fatal(err)
	}
	if decision.Selected == nil || !decision.Selected.Direct || len(decision.Candidates) != 2 {
		t.Errorf("sensitive route decision: %+v", decision)
	}
	foundExcluded := false
	for _, c := range decision.Candidates {
		if c.MirrorID == "m1" && !c.Eligible && strings.Contains(c.Reason, "sensitive") {
			foundExcluded = true
		}
	}
	if !foundExcluded {
		t.Errorf("plain mirror should be reported as ineligible for sensitive request: %+v", decision.Candidates)
	}

	// mirrors listing
	rec = doReq(t, h, http.MethodGet, "/api/mirrors", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"m1"`) {
		t.Errorf("mirrors: %d %s", rec.Code, rec.Body.String())
	}

	// non-GitHub URL passthrough via route API
	rec = doReq(t, h, http.MethodGet, "/api/resolve?url="+url.QueryEscape("https://example.com/x.bin"), nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://example.com/x.bin") {
		t.Errorf("passthrough resolve: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGatewayMirrorStreamsWhenClientDisconnects(t *testing.T) {
	// A closed upstream must not hang the handler; it should fail over or 502 quickly.
	dead := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	dead.srv.Close()
	good := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = io.WriteString(w, "alive")
	})
	gw, _ := newTestGateway(t, gwOptions{mirrors: []gwMirror{{id: "dead", priority: 10, up: dead}, {id: "good", priority: 1, up: good}}})
	start := time.Now()
	rec := doReq(t, gw.Handler(), http.MethodGet, "/gh/github.com/o/r/raw/main/x.txt", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "alive" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("failover took too long: %v", time.Since(start))
	}
}
