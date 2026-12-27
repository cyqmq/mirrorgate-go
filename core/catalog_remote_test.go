package core

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testCatalogKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv, "test-key"
}

func testMirror(id, tpl string) Mirror {
	return Mirror{ID: id, Priority: 80, Routes: []MirrorRoute{{Template: tpl}}}
}

func signedTestCatalog(t *testing.T, meta CatalogMeta, mirrors []Mirror, keyID string, priv ed25519.PrivateKey) []byte {
	t.Helper()
	data, err := SignCatalog(meta, mirrors, keyID, priv)
	if err != nil {
		t.Fatalf("SignCatalog: %v", err)
	}
	return data
}

// engineWithRemoteKey builds an engine with the builtin catalog, then overrides
// the verification key so tests can sign catalogs with their own keypair.
func engineWithRemoteKey(t *testing.T, pub ed25519.PublicKey, keyID string, cfg Config) *Engine {
	t.Helper()
	disabled := false
	cfg.AllowInsecure = true
	cfg.EnableDirect = &disabled
	// Keep remote disabled during New so each test controls its own refreshes.
	wantAllow := cfg.AllowRemoteCatalog
	wantURLs := cfg.CatalogURLs
	cfg.AllowRemoteCatalog = false
	cfg.CatalogURLs = nil
	e := mustEngine(t, cfg)
	e.catalogKeyOverride = pub
	e.catalogKeyIDOverride = keyID
	e.cfg.AllowRemoteCatalog = wantAllow
	e.cfg.CatalogURLs = wantURLs
	return e
}

func TestSignAndVerifyCatalog(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	meta := CatalogMeta{
		Version:   7,
		UpdatedAt: now.Format(time.RFC3339),
		Channel:   "stable",
		ExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
	}
	mirrors := []Mirror{testMirror("m1", "https://m1.example/{url}")}
	data := signedTestCatalog(t, meta, mirrors, keyID, priv)

	env, err := verifyCatalogBytes(data, pub, keyID, "stable", now)
	if err != nil {
		t.Fatalf("verify valid: %v", err)
	}
	if env.Meta.Version != 7 || len(env.Mirrors) != 1 || env.Meta.Digest == "" {
		t.Fatalf("unexpected verified envelope: %+v", env)
	}

	// Tampered payload -> signature fails.
	tampered := []byte(strings.Replace(string(data), "m1.example", "evil.example", 1))
	if _, err := verifyCatalogBytes(tampered, pub, keyID, "stable", now); err == nil {
		t.Error("tampered catalog must fail verification")
	}
	// Wrong key.
	otherPub, _, _ := testCatalogKey(t)
	if _, err := verifyCatalogBytes(data, otherPub, keyID, "stable", now); err == nil {
		t.Error("wrong public key must fail verification")
	}
	// Unknown signing key id.
	if _, err := verifyCatalogBytes(data, pub, "other-key", "stable", now); err == nil {
		t.Error("unknown keyId must fail verification")
	}
	// Channel mismatch.
	if _, err := verifyCatalogBytes(data, pub, keyID, "beta", now); err == nil {
		t.Error("channel mismatch must fail verification")
	}
	// Expired.
	expired := signedTestCatalog(t, CatalogMeta{Version: 8, Channel: "stable", ExpiresAt: now.Add(-time.Minute).Format(time.RFC3339)}, mirrors, keyID, priv)
	if _, err := verifyCatalogBytes(expired, pub, keyID, "stable", now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired catalog must fail with expired, got %v", err)
	}
	// Corrupt JSON.
	if _, err := verifyCatalogBytes([]byte("{not json"), pub, keyID, "stable", now); err == nil {
		t.Error("corrupt JSON must fail verification")
	}
	// Bad digest (signature still recomputed over modified payload, so build it manually).
	env2, _ := verifyCatalogBytes(data, pub, keyID, "stable", now)
	env2.Meta.Digest = "sha256:deadbeef"
	env2.Signature.Sig = ""
	rawBad, _ := json.Marshal(env2)
	if _, err := verifyCatalogBytes(rawBad, pub, keyID, "stable", now); err == nil {
		t.Error("bad signature/digest must fail verification")
	}
}

type catalogServer struct {
	mu      sync.Mutex
	body    []byte
	etag    string
	status  int
	hits    int
	lastINM string
}

func (s *catalogServer) set(body []byte, etag string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body, s.etag, s.status = body, etag, status
}

func (s *catalogServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits++
	s.lastINM = r.Header.Get("If-None-Match")
	if s.status != 0 && s.status != http.StatusOK {
		w.WriteHeader(s.status)
		return
	}
	if s.etag != "" {
		w.Header().Set("ETag", s.etag)
		if r.Header.Get("If-None-Match") == s.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(s.body)
}

func TestRemoteCatalogMergeAndOverridePrecedence(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Now().UTC()
	remoteMirrors := []Mirror{
		testMirror("remote-new", "https://remote-new.example/{url}"),
		testMirror("gh-proxy-org", "https://remote-gh-proxy.example/{url}"),
	}
	data := signedTestCatalog(t, CatalogMeta{Version: 3, Channel: "stable", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}, remoteMirrors, keyID, priv)
	srv := httptest.NewServer(&catalogServer{body: data})
	defer srv.Close()

	// Config override for remote-new must win over the remote catalog entry.
	cfg := Config{
		AllowRemoteCatalog: true,
		CatalogURLs:        []string{srv.URL},
		CatalogChannel:     "stable",
		Mirrors:            []Mirror{testMirror("remote-new", "https://config-new.example/{url}")},
	}
	e := engineWithRemoteKey(t, pub, keyID, cfg)
	if err := e.RefreshCatalog(context.Background()); err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	byID := map[string]Mirror{}
	for _, m := range e.Mirrors() {
		byID[m.ID] = m
	}
	if m, ok := byID["remote-new"]; !ok || m.Routes[0].Template != "https://config-new.example/{url}" {
		t.Errorf("config override must win for remote-new: %+v", m)
	}
	// Builtin gh-proxy-org is replaced by the remote catalog entry.
	if m, ok := byID["gh-proxy-org"]; !ok || m.Routes[0].Template != "https://remote-gh-proxy.example/{url}" {
		t.Errorf("remote catalog must replace builtin gh-proxy-org: %+v", m)
	}
	// Other builtin entries survive.
	if _, ok := byID["gh-proxy"]; !ok {
		t.Error("unrelated builtin mirror must survive remote merge")
	}
	st := e.CatalogState()
	if st.Source != srv.URL || st.Version != 3 || st.Mirrors != 2 {
		t.Errorf("catalog state = %+v", st)
	}
	if e.LastCatalogError() != "" {
		t.Errorf("unexpected last error %q", e.LastCatalogError())
	}
}

func TestRemoteCatalogKeepsLastTrustedOnFailure(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Now().UTC()
	good := signedTestCatalog(t, CatalogMeta{Version: 1, Channel: "stable", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)},
		[]Mirror{testMirror("remote-a", "https://remote-a.example/{url}")}, keyID, priv)
	srvState := &catalogServer{body: good}
	srv := httptest.NewServer(srvState)
	defer srv.Close()

	cfg := Config{AllowRemoteCatalog: true, CatalogURLs: []string{srv.URL}, CatalogChannel: "stable"}
	e := engineWithRemoteKey(t, pub, keyID, cfg)
	if err := e.RefreshCatalog(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}

	hasRemote := func() bool {
		for _, m := range e.Mirrors() {
			if m.ID == "remote-a" {
				return true
			}
		}
		return false
	}
	if !hasRemote() {
		t.Fatal("remote-a missing after initial refresh")
	}

	// Corrupt the served catalog: refresh fails, previous trusted catalog stays.
	tampered := []byte(strings.Replace(string(good), "remote-a.example", "evil.example", 1))
	srvState.set(tampered, "", 200)
	if err := e.RefreshCatalog(context.Background()); err == nil {
		t.Fatal("corrupt catalog must fail refresh")
	}
	if e.LastCatalogError() == "" {
		t.Error("LastCatalogError must be set after corrupt catalog")
	}
	if !hasRemote() {
		t.Error("previous trusted remote catalog must be kept after corrupt refresh")
	}
	if st := e.CatalogState(); st.Version != 1 {
		t.Errorf("trusted version changed: %+v", st)
	}

	// Network failure: still kept.
	srvState.set(nil, "", 500)
	if err := e.RefreshCatalog(context.Background()); err == nil {
		t.Fatal("HTTP 500 must fail refresh")
	}
	if !hasRemote() {
		t.Error("previous trusted remote catalog must be kept after HTTP failure")
	}

	// Fresh engine with only a corrupt catalog: New succeeds, falls back to
	// builtin and records the error.
	badSrv := httptest.NewServer(&catalogServer{body: tampered})
	defer badSrv.Close()
	disabled := false
	e2, err := New(Config{
		AllowInsecure: true, EnableDirect: &disabled,
		AllowRemoteCatalog: true, CatalogURLs: []string{badSrv.URL}, CatalogChannel: "stable",
		Probe: ProbeConfig{AutoProbe: boolPtr(false)},
	})
	if err != nil {
		t.Fatalf("New with corrupt catalog must not fail: %v", err)
	}
	t.Cleanup(func() { _ = e2.Close() })
	if e2.LastCatalogError() == "" {
		t.Error("corrupt catalog at startup must be recorded in LastCatalogError")
	}
	foundBuiltin := false
	for _, m := range e2.Mirrors() {
		if m.ID == "gh-proxy-org" {
			foundBuiltin = true
		}
		if m.ID == "remote-a" || m.ID == "remote-new" {
			t.Errorf("untrusted remote mirror %q must not be adopted", m.ID)
		}
	}
	if !foundBuiltin {
		t.Error("builtin catalog must be active when remote catalog is rejected")
	}
}

func TestRemoteCatalogETag304(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Now().UTC()
	body := signedTestCatalog(t, CatalogMeta{Version: 5, Channel: "stable", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)},
		[]Mirror{testMirror("remote-etag", "https://remote-etag.example/{url}")}, keyID, priv)
	st := &catalogServer{body: body, etag: `"catalog-v5"`}
	srv := httptest.NewServer(st)
	defer srv.Close()

	cfg := Config{AllowRemoteCatalog: true, CatalogURLs: []string{srv.URL}, CatalogChannel: "stable"}
	e := engineWithRemoteKey(t, pub, keyID, cfg)
	if err := e.RefreshCatalog(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if err := e.RefreshCatalog(context.Background()); err != nil {
		t.Fatalf("second refresh (304): %v", err)
	}
	st.mu.Lock()
	hits, inm := st.hits, st.lastINM
	st.mu.Unlock()
	if hits != 2 {
		t.Errorf("server hits = %d, want 2 (200 then 304)", hits)
	}
	if inm != `"catalog-v5"` {
		t.Errorf("If-None-Match = %q, want %q", inm, `"catalog-v5"`)
	}
	if e.CatalogState().Version != 5 {
		t.Errorf("version after 304 = %d", e.CatalogState().Version)
	}
}

func TestRemoteCatalogMultiSourceAndCache(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Now().UTC()
	body := signedTestCatalog(t, CatalogMeta{Version: 9, Channel: "stable", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)},
		[]Mirror{testMirror("remote-src2", "https://remote-src2.example/{url}")}, keyID, priv)
	bad := httptest.NewServer(&catalogServer{status: 500})
	defer bad.Close()
	good := httptest.NewServer(&catalogServer{body: body})
	defer good.Close()

	dir := t.TempDir()
	cachePath := filepath.Join(dir, "state.json.catalog.json")
	cfg := Config{
		AllowRemoteCatalog: true,
		CatalogURLs:        []string{bad.URL, good.URL},
		CatalogChannel:     "stable",
		CatalogCacheFile:   cachePath,
	}
	e := engineWithRemoteKey(t, pub, keyID, cfg)
	if err := e.RefreshCatalog(context.Background()); err != nil {
		t.Fatalf("multi-source refresh: %v", err)
	}
	if st := e.CatalogState(); st.Source != good.URL || st.Version != 9 {
		t.Errorf("expected second source adopted, state=%+v", st)
	}
	for _, m := range e.Mirrors() {
		if m.ID == "remote-src2" {
			goto found
		}
	}
	t.Fatal("remote-src2 not merged from second source")
found:

	// Cache round-trip: a fresh engine verifies the on-disk catalog with the
	// pinned key and can adopt it without any network access.
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("catalog cache not written: %v", err)
	}
	e2 := engineWithRemoteKey(t, pub, keyID, Config{AllowRemoteCatalog: true, CatalogURLs: []string{bad.URL}, CatalogChannel: "stable", CatalogCacheFile: cachePath})
	env, ok := e2.loadCatalogCache()
	if !ok {
		t.Fatal("cache must verify with the pinned key")
	}
	if env.Meta.Version != 9 || len(env.Mirrors) != 1 {
		t.Errorf("cached env = %+v", env.Meta)
	}
	// A corrupted cache file is ignored (no adoption).
	if err := os.WriteFile(cachePath, []byte(`{"meta":{},"mirrors":[],"signature":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := e2.loadCatalogCache(); ok {
		t.Error("corrupt cache must not verify")
	}
}

func TestRemoteCatalogDisabledByDefault(t *testing.T) {
	pub, priv, keyID := testCatalogKey(t)
	now := time.Now().UTC()
	body := signedTestCatalog(t, CatalogMeta{Version: 1, Channel: "stable", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)},
		[]Mirror{testMirror("remote-should-not-load", "https://remote-x.example/{url}")}, keyID, priv)
	st := &catalogServer{body: body, etag: `"x"`}
	srv := httptest.NewServer(st)
	defer srv.Close()

	cfg := Config{AllowRemoteCatalog: false, CatalogURLs: []string{srv.URL}}
	e := engineWithRemoteKey(t, pub, keyID, cfg)
	if err := e.RefreshCatalog(context.Background()); err == nil {
		t.Error("RefreshCatalog must refuse when allowRemoteCatalog is false")
	}
	st.mu.Lock()
	hits := st.hits
	st.mu.Unlock()
	if hits != 0 {
		t.Errorf("server was contacted %d times with remote catalog disabled", hits)
	}
	// Config validation: allowRemoteCatalog without URLs is rejected.
	if _, err := resolveConfig(Config{AllowRemoteCatalog: true}); err == nil {
		t.Error("allowRemoteCatalog without catalogUrls must fail config validation")
	}
}
