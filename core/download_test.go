package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fileBehavior struct {
	failStatus   int
	failAlways   bool
	ignoreRange  bool
	prematureCut int64 // cut the first response body after N bytes
	noRange      bool  // do not advertise Accept-Ranges / no Range support
	status404    bool
	delay        bool
}

type fileServer struct {
	srv      *httptest.Server
	payload  []byte
	mu       sync.Mutex
	requests []recordedRequest
	cuts     atomic.Int32
}

type recordedRequest struct {
	Path     string
	Range    string
	Auth     string
	Encoding string
}

func newFileServer(t *testing.T, payload []byte, b fileBehavior) *fileServer {
	t.Helper()
	fs := &fileServer{payload: payload}
	fs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.mu.Lock()
		fs.requests = append(fs.requests, recordedRequest{Path: r.URL.RequestURI(), Range: r.Header.Get("Range"), Auth: r.Header.Get("Authorization"), Encoding: r.Header.Get("Accept-Encoding")})
		fs.mu.Unlock()
		if b.status404 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if b.failStatus != 0 && (b.failAlways || fs.cuts.Load() == 0) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "mirror exploded", b.failStatus)
			return
		}
		data := fs.payload
		status := http.StatusOK
		start := int64(0)
		if rng := r.Header.Get("Range"); rng != "" && !b.ignoreRange && !b.noRange {
			spec := strings.TrimPrefix(rng, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			s, err := strconv.ParseInt(parts[0], 10, 64)
			if err != nil || s < 0 {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			if s >= int64(len(data)) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			start = s
			status = http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		}
		body := data[start:]
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if !b.noRange {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.WriteHeader(status)
		cut := b.prematureCut
		if cut > 0 && fs.cuts.Add(1) == 1 {
			// Send only part of the advertised body then abort the connection.
			_, _ = w.Write(body[:cut])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(fs.srv.Close)
	return fs
}

func (fs *fileServer) reqs() []recordedRequest {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]recordedRequest(nil), fs.requests...)
}

func testBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) % 251)
	}
	return b
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func downloadMirror(id string, srv *httptest.Server, priority int, sensitive bool) Mirror {
	return Mirror{ID: id, Name: id, Priority: priority, AllowSensitive: sensitive,
		Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: srv.URL + "/{url}"}}}
}

func downloadEngineCfg(mirrors ...Mirror) Config {
	disabled := false
	return Config{
		DisableBuiltin: true, EnableDirect: &disabled, Mirrors: mirrors, AllowInsecure: true,
		Probe: ProbeConfig{AutoProbe: boolPtr(false)},
	}
}

func TestDownloadFailoverAndProgress(t *testing.T) {
	payload := testBytes(300_000)
	bad := newFileServer(t, payload, fileBehavior{failStatus: http.StatusBadGateway, failAlways: true})
	good := newFileServer(t, payload, fileBehavior{})
	cfg := downloadEngineCfg(downloadMirror("bad", bad.srv, 10, false), downloadMirror("good", good.srv, 1, false))
	e := mustEngine(t, cfg)
	dest := filepath.Join(t.TempDir(), "sub", "app.zip")

	var progressCount int
	var last Progress
	res, err := e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/app.zip", dest,
		DownloadOptions{Strategy: StrategyPriority}, func(p Progress) {
			progressCount++
			last = p
		})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if res.MirrorID != "good" || res.Bytes != int64(len(payload)) || res.Direct {
		t.Errorf("unexpected result: %+v", res)
	}
	if res.SHA256 != sha256Hex(payload) {
		t.Errorf("sha = %s", res.SHA256)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Errorf("downloaded content mismatch")
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part file should be renamed away, err=%v", err)
	}
	if len(res.Attempts) != 2 {
		t.Fatalf("expected 2 attempts (1 bad + 1 good), got %d: %+v", len(res.Attempts), res.Attempts)
	}
	if res.Attempts[0].OK || !res.Attempts[1].OK {
		t.Errorf("unexpected attempt outcomes: %+v", res.Attempts)
	}
	if res.Attempts[0].StatusCode != 502 || res.Attempts[0].MirrorID != "bad" {
		t.Errorf("first attempt should be bad mirror 502: %+v", res.Attempts[0])
	}
	if progressCount == 0 || !last.Done || last.Downloaded != int64(len(payload)) || last.MirrorID != "good" {
		t.Errorf("progress callback: count=%d last=%+v", progressCount, last)
	}
	if last.Percent < 99.9 || last.Total != int64(len(payload)) {
		t.Errorf("progress totals: %+v", last)
	}
	// Requests must ask for identity encoding and never carry restricted headers.
	for _, r := range append(bad.reqs(), good.reqs()...) {
		if r.Encoding != "identity" {
			t.Errorf("expected identity encoding, got %q", r.Encoding)
		}
		if r.Range != "" {
			t.Errorf("fresh download must not send Range, got %q", r.Range)
		}
	}
	// The failed mirror's circuit breaker counted the retries.
	if h := e.healthSnapshot("bad"); h == nil || h.ConsecutiveFailures == 0 {
		t.Errorf("failed attempts should be reported to health: %+v", h)
	}
}

func TestDownloadResumeFromPartialAndAbort(t *testing.T) {
	payload := testBytes(400_000)
	good := newFileServer(t, payload, fileBehavior{})
	e := mustEngine(t, downloadEngineCfg(downloadMirror("good", good.srv, 1, false)))
	dir := t.TempDir()
	dest := filepath.Join(dir, "resume.bin")
	part := dest + ".part"
	if err := os.WriteFile(part, payload[:123_456], 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/app.zip", dest, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("resume download: %v", err)
	}
	if res.ResumedFrom != 123_456 || res.Bytes != int64(len(payload)) {
		t.Errorf("resumedFrom=%d bytes=%d", res.ResumedFrom, res.Bytes)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Errorf("resumed content mismatch")
	}
	reqs := good.reqs()
	if len(reqs) != 1 || reqs[0].Range != "bytes=123456-" {
		t.Errorf("expected single Range request from offset, got %+v", reqs)
	}

	// A connection dropping mid-body is retried with Range and completes.
	payload2 := testBytes(500_000)
	flaky := newFileServer(t, payload2, fileBehavior{prematureCut: 200_000})
	e2 := mustEngine(t, downloadEngineCfg(downloadMirror("flaky", flaky.srv, 1, false)))
	dest2 := filepath.Join(dir, "flaky.bin")
	res2, err := e2.Download(context.Background(), "https://github.com/o/r/releases/download/v1/app2.zip", dest2, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("flaky download: %v", err)
	}
	got2, _ := os.ReadFile(dest2)
	if !bytes.Equal(got2, payload2) {
		t.Fatalf("content mismatch after resume: len=%d", len(got2))
	}
	if len(res2.Attempts) != 2 {
		t.Fatalf("expected 2 attempts, got %+v", res2.Attempts)
	}
	if !res2.Attempts[0].OK && res2.Attempts[0].BytesWritten == 0 {
		t.Errorf("first attempt should record partial bytes: %+v", res2.Attempts[0])
	}
	if res2.Attempts[1].StatusCode != http.StatusPartialContent || res2.Attempts[1].BytesWritten != int64(len(payload2))-200_000 {
		t.Errorf("second attempt should be a 206 resume: %+v", res2.Attempts[1])
	}
	reqs2 := flaky.reqs()
	if len(reqs2) != 2 || reqs2[1].Range == "" {
		t.Errorf("expected Range on retry, got %+v", reqs2)
	}
}

func TestDownloadResumeIgnoresRangeAndCompletePart(t *testing.T) {
	payload := testBytes(120_000)
	// Server ignores Range and returns 200 for the whole file.
	noRange := newFileServer(t, payload, fileBehavior{ignoreRange: true})
	e := mustEngine(t, downloadEngineCfg(downloadMirror("norange", noRange.srv, 1, false)))
	dir := t.TempDir()
	dest := filepath.Join(dir, "full.bin")
	if err := os.WriteFile(dest+".part", []byte("garbage-prefix"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/full.zip", dest, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Errorf("range-ignoring server produced corrupt file (len=%d)", len(got))
	}
	if res.Bytes != int64(len(payload)) {
		t.Errorf("bytes = %d", res.Bytes)
	}

	// A .part that already holds the whole file triggers 416 with bytes */total.
	complete := newFileServer(t, payload, fileBehavior{})
	e2 := mustEngine(t, downloadEngineCfg(downloadMirror("complete", complete.srv, 1, false)))
	dest2 := filepath.Join(dir, "already.bin")
	if err := os.WriteFile(dest2+".part", payload, 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := e2.Download(context.Background(), "https://github.com/o/r/releases/download/v1/already.zip", dest2, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("complete part download: %v", err)
	}
	if res2.ResumedFrom != int64(len(payload)) || res2.Bytes != int64(len(payload)) || res2.SHA256 != sha256Hex(payload) {
		t.Errorf("unexpected complete-part result: %+v", res2)
	}
	got2, _ := os.ReadFile(dest2)
	if !bytes.Equal(got2, payload) {
		t.Errorf("complete-part content mismatch")
	}
}

func TestDownloadChecksumAndValidation(t *testing.T) {
	payload := testBytes(50_000)
	srv := newFileServer(t, payload, fileBehavior{})
	e := mustEngine(t, downloadEngineCfg(downloadMirror("m", srv.srv, 1, false)))
	dir := t.TempDir()
	ctx := context.Background()
	url := "https://github.com/o/r/releases/download/v1/a.zip"

	dest := filepath.Join(dir, "bad.bin")
	_, err := e.Download(ctx, url, dest, DownloadOptions{ExpectedSHA256: strings.Repeat("0", 64)}, nil)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("dest must not be created on checksum mismatch")
	}
	if _, statErr := os.Stat(dest + ".part"); !os.IsNotExist(statErr) {
		t.Errorf(".part must be removed on checksum mismatch")
	}

	// Correct checksum, upper-case hex accepted.
	destOK := filepath.Join(dir, "ok.bin")
	res, err := e.Download(ctx, url, destOK, DownloadOptions{ExpectedSHA256: strings.ToUpper(sha256Hex(payload))}, nil)
	if err != nil || res.SHA256 != sha256Hex(payload) {
		t.Fatalf("checksum download: res=%+v err=%v", res, err)
	}

	if _, err := e.Download(ctx, url, dir, DownloadOptions{}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("directory destination should fail with ErrInvalidConfig, got %v", err)
	}
	if _, err := e.Download(ctx, url, "", DownloadOptions{}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("empty destination should fail with ErrInvalidConfig, got %v", err)
	}
	if _, err := e.Download(ctx, url, dest, DownloadOptions{ExpectedSHA256: "xyz"}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("invalid checksum option should fail with ErrInvalidConfig, got %v", err)
	}
	if _, err := e.Download(ctx, url, dest, DownloadOptions{Headers: map[string]string{"Range": "bytes=0-1"}}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("restricted header should fail with ErrInvalidConfig, got %v", err)
	}
	if _, err := e.Download(ctx, url, dest, DownloadOptions{Headers: map[string]string{"X-Test": "a\r\nInjected: 1"}}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("CRLF header should fail with ErrInvalidConfig, got %v", err)
	}
}

func TestDownloadFatalStatusesAndSensitiveRouting(t *testing.T) {
	payload := testBytes(1000)
	notFound := newFileServer(t, payload, fileBehavior{status404: true})
	good := newFileServer(t, payload, fileBehavior{})
	// notFound mirror is prioritized first; its 404 is treated as fatal.
	e := mustEngine(t, downloadEngineCfg(downloadMirror("nf", notFound.srv, 10, false), downloadMirror("good", good.srv, 1, false)))
	dest := filepath.Join(t.TempDir(), "x.bin")
	_, err := e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/missing.zip", dest, DownloadOptions{Strategy: StrategyPriority}, nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if len(good.reqs()) != 0 {
		t.Errorf("fatal 404 should not fail over to another mirror, got %d good requests", len(good.reqs()))
	}

	// Authorization header marks the request sensitive: plain mirrors are ineligible.
	_, err = e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/a.zip", dest,
		DownloadOptions{Strategy: StrategyPriority, Headers: map[string]string{"Authorization": "Bearer secret"}}, nil)
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("expected ErrNoRoute for sensitive request on plain mirrors, got %v", err)
	}
	if len(notFound.reqs()) != 1 || len(good.reqs()) != 0 {
		t.Errorf("sensitive request must not reach plain mirrors: nf=%d good=%d", len(notFound.reqs()), len(good.reqs()))
	}

	// A mirror with AllowSensitive receives the credential header.
	authSrv := newFileServer(t, payload, fileBehavior{})
	e2 := mustEngine(t, downloadEngineCfg(downloadMirror("auth", authSrv.srv, 1, true)))
	dest2 := filepath.Join(t.TempDir(), "auth.bin")
	if _, err := e2.Download(context.Background(), "https://github.com/o/r/releases/download/v1/a.zip", dest2,
		DownloadOptions{Headers: map[string]string{"Authorization": "Bearer secret", "Cookie": "a=b"}}, nil); err != nil {
		t.Fatalf("sensitive download to allowed mirror: %v", err)
	}
	reqs := authSrv.reqs()
	if len(reqs) != 1 || reqs[0].Auth != "Bearer secret" {
		t.Errorf("credential header not forwarded: %+v", reqs)
	}
}

func TestDownloadRetryAfterOpensCircuit(t *testing.T) {
	payload := testBytes(1000)
	limited := newFileServer(t, payload, fileBehavior{failStatus: http.StatusTooManyRequests, failAlways: true})
	good := newFileServer(t, payload, fileBehavior{})
	cfg := downloadEngineCfg(downloadMirror("limited", limited.srv, 10, false), downloadMirror("good", good.srv, 1, false))
	cfg.Probe.FailureThreshold = 5
	e := mustEngine(t, cfg)
	dest := filepath.Join(t.TempDir(), "r.bin")
	// Priority strategy puts "limited" first; after the 429 with Retry-After it
	// falls back to "good" and the circuit for "limited" opens immediately.
	res, err := e.Download(context.Background(), "https://github.com/o/r/releases/download/v1/a.zip", dest, DownloadOptions{Strategy: StrategyPriority}, nil)
	if err != nil {
		t.Fatalf("download should fail over after 429: %v", err)
	}
	if res.MirrorID != "good" {
		t.Errorf("expected failover to good, got %+v", res)
	}
	h := e.healthSnapshot("limited")
	if h == nil || h.CircuitOpenUntil.IsZero() || !h.CircuitOpenUntil.After(time.Now()) {
		t.Errorf("429 Retry-After should open circuit: %+v", h)
	}
}

// forcedGzipServer always compresses its response, even when the client asks
// for identity and sends a Range header.
func forcedGzipServer(t *testing.T, payload []byte, contentType string) *httptest.Server {
	t.Helper()
	compress := func(data []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(data)
		_ = zw.Close()
		return buf.Bytes()
	}
	gzPayload := compress(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(gzPayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzPayload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProbeHandlesForcedGzip(t *testing.T) {
	payload := make([]byte, DefaultProbeBytes)
	copy(payload, []byte{'P', 'K', 3, 4})
	// One server serves both a gzipped README and the gzipped ZIP probe.
	readme := []byte("Hello World!\n")
	var zipBody bytes.Buffer
	zw := gzip.NewWriter(&zipBody)
	_, _ = zw.Write(payload)
	_ = zw.Close()
	readmeGz := func() []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, _ = w.Write(readme)
		_ = w.Close()
		return b.Bytes()
	}()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		if strings.Contains(r.URL.Path, "archive") || strings.Contains(r.URL.Path, "probe-speed.bin") {
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBody.Bytes())
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(readmeGz)
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	m := Mirror{ID: "gzip-proxy", Name: "gzip-proxy", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: srv.URL + "/{url}"}}}
	e := mustEngine(t, baseTestConfig(m))
	rep, err := e.Probe(context.Background(), ProbeOptions{Mode: ProbeModeLatency})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 1 || rep.OKCount != 1 || !rep.Results[0].OK {
		t.Fatalf("gzip latency probe failed: %+v", rep.Results)
	}
	rep, err = e.Probe(context.Background(), ProbeOptions{Mode: ProbeModeSpeed})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 1 || rep.OKCount != 1 || !rep.Results[0].OK || rep.Results[0].SpeedBps <= 0 {
		t.Fatalf("gzip speed probe failed: %+v", rep.Results)
	}
	if rep.Results[0].Fallback {
		t.Errorf("gzip speed probe should not fall back: %+v", rep.Results[0])
	}
}

func TestDownloadHandlesForcedGzip(t *testing.T) {
	payload := testBytes(80_000)
	srv := forcedGzipServer(t, payload, "application/octet-stream")
	e := mustEngine(t, downloadEngineCfg(downloadMirror("gzip", srv, 1, false)))
	dir := t.TempDir()
	url := "https://github.com/o/r/releases/download/v1/a.zip"

	dest := filepath.Join(dir, "fresh.bin")
	res, err := e.Download(context.Background(), url, dest, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("gzip download: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, payload) {
		t.Fatalf("gzip download content mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if res.Bytes != int64(len(payload)) || res.SHA256 != sha256Hex(payload) {
		t.Errorf("gzip download result: %+v", res)
	}

	// With a stale .part file the client sends Range; the server ignores it and
	// sends a full compressed body. The decoder must restart from zero cleanly.
	dest2 := filepath.Join(dir, "partial.bin")
	if err := os.WriteFile(dest2+".part", payload[:30_000], 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := e.Download(context.Background(), url, dest2, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("gzip download with partial: %v", err)
	}
	got2, _ := os.ReadFile(dest2)
	if !bytes.Equal(got2, payload) {
		t.Fatalf("gzip partial-download content mismatch: got %d bytes", len(got2))
	}
	if res2.ResumedFrom != 0 || res2.SHA256 != sha256Hex(payload) {
		t.Errorf("compressed responses must restart from zero: %+v", res2)
	}
}

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in                string
		start, end, total int64
		ok                bool
	}{
		{"bytes 0-99/100", 0, 99, 100, true},
		{"BYTES 10-19/*", 10, 19, -1, true},
		{"bytes */1234", -1, -1, 1234, true},
		{"bytes 5-4/10", 0, 0, -1, false},
		{"items 0-1/2", 0, 0, -1, false},
		{"", 0, 0, -1, false},
	}
	for _, tc := range cases {
		s, e, tot, ok := parseContentRange(tc.in)
		if ok != tc.ok || s != tc.start || e != tc.end || tot != tc.total {
			t.Errorf("parseContentRange(%q) = %d,%d,%d,%v; want %d,%d,%d,%v", tc.in, s, e, tot, ok, tc.start, tc.end, tc.total, tc.ok)
		}
	}
}
