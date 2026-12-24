package core

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestSensitiveParamDetection ensures URL-embedded credentials are detected so
// Route can force sensitive-only routing (no leak to plain mirrors).
func TestSensitiveParamDetection(t *testing.T) {
	cases := []struct {
		query, fragment string
		want            bool
	}{
		{"token=abc", "", true},
		{"a=1&access_token=x", "", true},
		{"private_token=1", "", true},
		{"x=1&sig=abc&y=2", "", true},
		{"X-Amz-Credential=abc&X-Amz-Signature=def", "", true},
		{"googleaccessid=x&Signature=y", "", true},
		{"", "access_token=abc", true},
		{"", "token=abc", true},
		{"a=1&b=2", "", false},
		{"name=tokenizer", "", false}, // substring is not a match
		{"", "", false},
		{"", "frag=plain", false},
		{"a", "", false}, // value-only pair
		{"=value", "", false},
	}
	for _, c := range cases {
		if got := URLHasSensitiveParams(c.query, c.fragment); got != c.want {
			t.Errorf("URLHasSensitiveParams(%q,%q)=%v want %v", c.query, c.fragment, got, c.want)
		}
	}
}

// TestSensitiveURLForcesSensitiveRoute verifies Route refuses plain mirrors
// when the URL itself carries a token query parameter.
func TestSensitiveURLForcesSensitiveRoute(t *testing.T) {
	disabled := false
	plain := Mirror{ID: "plain", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://plain.example/{url}"}}}
	sens := Mirror{ID: "sens", AllowSensitive: true, Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://sens.example/{url}"}}}
	e := mustEngine(t, Config{DisableBuiltin: true, EnableDirect: &disabled, Mirrors: []Mirror{plain, sens},
		Probe: ProbeConfig{AutoProbe: boolPtr(false)}})

	d, err := e.Route(context.Background(),
		"https://github.com/o/r/releases/download/v1/a.zip?token=SECRET",
		RouteOptions{Strategy: StrategyPriority})
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if d.Selected == nil || d.Selected.MirrorID != "sens" {
		t.Fatalf("sensitive URL must route only to AllowSensitive mirror, got %+v", d.Selected)
	}
	if !d.Sensitive {
		t.Errorf("decision should be marked sensitive")
	}
}

// TestDownloadRejectsTruncatedPartial ensures a 206 resume that delivers fewer
// bytes than the declared total is never finalized (silent-corruption guard).
func TestDownloadRejectsTruncatedPartial(t *testing.T) {
	payload := testBytes(5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/octet-stream")
		start := int64(0)
		if rng := r.Header.Get("Range"); rng != "" {
			spec := strings.TrimPrefix(rng, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			s, _ := strconv.ParseInt(parts[0], 10, 64)
			start = s
			// Lie about the total: claim a 5000-byte file but deliver only
			// 100 bytes (short final range), then close cleanly.
			end := start + 99
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			n := int64(100)
			if start+n > int64(len(payload)) {
				n = int64(len(payload)) - start
			}
			_, _ = w.Write(payload[start : start+n])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	cfg := downloadEngineCfg(downloadMirror("trunc", srv, 1, false))
	e := mustEngine(t, cfg)
	dest := filepath.Join(t.TempDir(), "app.bin")

	// Seed a 2000-byte .part so Download resumes from byte 2000.
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part", payload[:2000], 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := e.Download(context.Background(),
		"https://github.com/o/r/releases/download/v1/app.bin", dest,
		DownloadOptions{Strategy: StrategyPriority}, nil)
	if err == nil {
		t.Fatalf("expected truncated resume to fail, got success: %+v", res)
	}
	if _, serr := os.Stat(dest); !os.IsNotExist(serr) {
		t.Errorf("destination must not exist after a truncated resume, stat err=%v", serr)
	}
}

// TestRedirectGuardBlocksPrivateAndNonHTTPS ensures the shared client refuses
// redirects to internal/private or plain-HTTP targets (SSRF / open-proxy).
func TestRedirectGuardBlocksPrivateAndNonHTTPS(t *testing.T) {
	bad := []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://127.0.0.1/admin",
		"https://[::1]/admin",
		"https://10.0.0.5/internal",
		"https://192.168.1.1/router",
		"https://localhost:8080/admin",
		"https://foo.internal/x",
	}
	for _, u := range bad {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", u, err)
		}
		if err := checkRedirectTarget(req); err == nil {
			t.Errorf("redirect to %q should be refused", u)
		}
	}
	// Public HTTPS redirects pass.
	for _, u := range []string{"https://github.com/o/r", "https://objects.githubusercontent.com/x"} {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", u, err)
		}
		if err := checkRedirectTarget(req); err != nil {
			t.Errorf("redirect to %q should be allowed, got %v", u, err)
		}
	}
}

// TestConfigRejectsNaN ensures NaN EWMA / weight are rejected instead of being
// accepted and poisoning health/state.
func TestConfigRejectsNaN(t *testing.T) {
	if _, err := New(Config{DisableBuiltin: true, Probe: ProbeConfig{EWMA: math.NaN()}}); err == nil {
		t.Errorf("NaN EWMA should be rejected")
	}
	m := Mirror{ID: "m", Weight: math.NaN(), Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://m.example/{url}"}}}
	if _, err := New(Config{DisableBuiltin: true, Mirrors: []Mirror{m}}); err == nil {
		t.Errorf("NaN weight should be rejected")
	}
}

// TestRouteRejectsDotSegments ensures Route/CLI reject dot-segment paths just
// like the /gh/ gateway does, so a literal ".." is never forwarded to mirrors.
func TestRouteRejectsDotSegments(t *testing.T) {
	for _, u := range []string{
		"https://github.com/o/r/../other",
		"https://github.com/o/r/../../etc/passwd",
		"https://github.com/o/r/raw/%2e%2e/%2e%2e/etc/passwd",
		"https://raw.githubusercontent.com/o/r/main/../x",
	} {
		if _, err := ParseGitHubURL(u); err == nil {
			t.Errorf("ParseGitHubURL(%q) should reject dot segments", u)
		}
	}
	// Legitimate dotfiles and normal paths still parse.
	for _, u := range []string{
		"https://github.com/o/r/blob/main/.github/workflows/ci.yml",
		"https://github.com/o/r/raw/main/README.md",
	} {
		if _, err := ParseGitHubURL(u); err != nil {
			t.Errorf("ParseGitHubURL(%q) should be accepted, got %v", u, err)
		}
	}
}
