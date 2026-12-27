package core

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Phase 2: signed remote mirror catalog.
//
// Format (mirrors.catalog.json):
//
//   {
//     "meta": { "version": 3, "updatedAt": "...", "digest": "sha256:<hex>",
//               "channel": "stable", "expiresAt": "..." },
//     "mirrors": [ ... ],
//     "signature": { "alg": "ed25519", "keyId": "mg-catalog-2026-12", "sig": "<base64>" }
//   }
//
// The signature is a minisign-like stdlib-only construction: ed25519 over the
// canonical JSON of {meta, mirrors}; digest is sha256 of the same payload with
// meta.digest cleared. The public key + keyId are embedded via go:embed in the
// same way as the builtin catalog. A remote catalog is adopted ONLY when the
// signature, digest, channel and expiry all verify; otherwise the last trusted
// catalog (cache or builtin) is kept and LastCatalogError() explains why.

//go:embed catalog/pubkey.txt
var catalogPubKeyFS embed.FS

const (
	// CatalogSignatureAlg is the only accepted catalog signature algorithm.
	CatalogSignatureAlg = "ed25519"
	// DefaultCatalogChannel is the catalog channel used when none is set.
	DefaultCatalogChannel = "stable"
	// MaxCatalogBytes bounds a downloaded catalog document.
	MaxCatalogBytes = 4 * 1024 * 1024
	catalogFetchTimeout = 8 * time.Second
)

// ErrInvalidCatalog is returned when a remote catalog fails verification.
var ErrInvalidCatalog = errors.New("invalid catalog")

// CatalogMeta is the signed metadata block of a remote catalog.
type CatalogMeta struct {
	Version   int    `json:"version"`
	UpdatedAt string `json:"updatedAt"`
	Digest    string `json:"digest"`
	Channel   string `json:"channel"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// CatalogSignature is the detached signature block of a remote catalog.
type CatalogSignature struct {
	Alg   string `json:"alg"`
	KeyID string `json:"keyId"`
	Sig   string `json:"sig"`
}

// CatalogEnvelope is the on-disk / on-wire remote catalog document.
type CatalogEnvelope struct {
	Meta      CatalogMeta      `json:"meta"`
	Mirrors   []Mirror         `json:"mirrors"`
	Signature CatalogSignature `json:"signature"`
}

type catalogPayload struct {
	Meta    CatalogMeta `json:"meta"`
	Mirrors []Mirror    `json:"mirrors"`
}

var (
	catalogKeyOnce sync.Once
	catalogPubKey  ed25519.PublicKey
	catalogKeyID   string
	catalogKeyErr  error
)

func loadEmbeddedCatalogKey() (ed25519.PublicKey, string, error) {
	catalogKeyOnce.Do(func() {
		raw, err := catalogPubKeyFS.ReadFile("catalog/pubkey.txt")
		if err != nil {
			catalogKeyErr = err
			return
		}
		var lines []string
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			lines = append(lines, line)
		}
		if len(lines) < 2 {
			catalogKeyErr = fmt.Errorf("%w: embedded catalog public key file is malformed", ErrInvalidCatalog)
			return
		}
		key, err := base64.StdEncoding.DecodeString(lines[1])
		if err != nil || len(key) != ed25519.PublicKeySize {
			catalogKeyErr = fmt.Errorf("%w: embedded catalog public key is invalid", ErrInvalidCatalog)
			return
		}
		catalogKeyID = lines[0]
		catalogPubKey = ed25519.PublicKey(key)
	})
	return catalogPubKey, catalogKeyID, catalogKeyErr
}

// CatalogFingerprint returns the sha256 fingerprint of an ed25519 public key.
func CatalogFingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EmbeddedCatalogKeyInfo returns the pinned catalog key ID and fingerprint.
func EmbeddedCatalogKeyInfo() (keyID, fingerprint string, err error) {
	pub, id, err := loadEmbeddedCatalogKey()
	if err != nil {
		return "", "", err
	}
	return id, CatalogFingerprint(pub), nil
}

func catalogDigestOf(meta CatalogMeta, mirrors []Mirror) string {
	m := meta
	m.Digest = ""
	raw, _ := json.Marshal(catalogPayload{Meta: m, Mirrors: mirrors})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SignCatalog builds and signs a remote catalog document. It is used by
// cmd/catalogsign and tests; the engine only verifies.
func SignCatalog(meta CatalogMeta, mirrors []Mirror, keyID string, priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: bad ed25519 private key size", ErrInvalidCatalog)
	}
	if meta.Version <= 0 {
		meta.Version = 1
	}
	if meta.Channel == "" {
		meta.Channel = DefaultCatalogChannel
	}
	if meta.UpdatedAt == "" {
		meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if meta.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, meta.ExpiresAt); err != nil {
			return nil, fmt.Errorf("%w: expiresAt must be RFC3339", ErrInvalidCatalog)
		}
	}
	meta.Digest = catalogDigestOf(meta, mirrors)
	signed, err := json.Marshal(catalogPayload{Meta: meta, Mirrors: mirrors})
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, signed)
	env := CatalogEnvelope{
		Meta:      meta,
		Mirrors:   mirrors,
		Signature: CatalogSignature{Alg: CatalogSignatureAlg, KeyID: keyID, Sig: base64.StdEncoding.EncodeToString(sig)},
	}
	return json.MarshalIndent(env, "", "  ")
}

// verifyCatalogBytes checks signature, digest, key ID, channel and expiry.
func verifyCatalogBytes(data []byte, pub ed25519.PublicKey, keyID, wantChannel string, now time.Time) (CatalogEnvelope, error) {
	var env CatalogEnvelope
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if err := dec.Decode(&env); err != nil {
		return env, fmt.Errorf("%w: malformed JSON: %v", ErrInvalidCatalog, err)
	}
	if len(env.Mirrors) == 0 {
		return env, fmt.Errorf("%w: catalog has no mirrors", ErrInvalidCatalog)
	}
	if env.Signature.Alg != CatalogSignatureAlg {
		return env, fmt.Errorf("%w: unsupported signature alg %q", ErrInvalidCatalog, env.Signature.Alg)
	}
	if keyID != "" && env.Signature.KeyID != keyID {
		return env, fmt.Errorf("%w: unknown signing key %q", ErrInvalidCatalog, env.Signature.KeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(env.Signature.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return env, fmt.Errorf("%w: malformed signature", ErrInvalidCatalog)
	}
	signed, err := json.Marshal(catalogPayload{Meta: env.Meta, Mirrors: env.Mirrors})
	if err != nil {
		return env, err
	}
	if !ed25519.Verify(pub, signed, sig) {
		return env, fmt.Errorf("%w: signature verification failed", ErrInvalidCatalog)
	}
	wantDigest := catalogDigestOf(env.Meta, env.Mirrors)
	if env.Meta.Digest == "" || !strings.EqualFold(env.Meta.Digest, wantDigest) {
		return env, fmt.Errorf("%w: digest mismatch", ErrInvalidCatalog)
	}
	if wantChannel != "" && env.Meta.Channel != "" && env.Meta.Channel != wantChannel {
		return env, fmt.Errorf("%w: channel %q does not match %q", ErrInvalidCatalog, env.Meta.Channel, wantChannel)
	}
	if env.Meta.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339, env.Meta.ExpiresAt)
		if err != nil {
			return env, fmt.Errorf("%w: malformed expiresAt", ErrInvalidCatalog)
		}
		if now.After(exp) {
			return env, fmt.Errorf("%w: catalog expired at %s", ErrInvalidCatalog, env.Meta.ExpiresAt)
		}
	}
	return env, nil
}

// CatalogState is an observability snapshot of the remote catalog layer.
type CatalogState struct {
	Source    string      `json:"source"` // "embedded" | "cache" | URL
	Version   int         `json:"version"`
	Digest    string      `json:"digest,omitempty"`
	Channel   string      `json:"channel,omitempty"`
	Mirrors   int         `json:"mirrors"`
	FetchedAt time.Time   `json:"fetchedAt,omitempty"`
	Meta      CatalogMeta `json:"meta"`
}

// LastCatalogError returns the most recent remote-catalog failure ("" if none).
func (e *Engine) LastCatalogError() string {
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()
	return e.catalogErr
}

// CatalogState returns the current remote-catalog provenance.
func (e *Engine) CatalogState() CatalogState {
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()
	src := e.catalogSource
	if src == "" {
		src = "embedded"
	}
	return CatalogState{
		Source:    src,
		Version:   e.catalogMeta.Version,
		Digest:    e.catalogMeta.Digest,
		Channel:   e.catalogMeta.Channel,
		Mirrors:   len(e.catalogRemote),
		FetchedAt: e.catalogFetchedAt,
		Meta:      e.catalogMeta,
	}
}

func (e *Engine) setCatalogError(err error) {
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()
	if err == nil {
		e.catalogErr = ""
	} else {
		e.catalogErr = err.Error()
	}
}

func (e *Engine) catalogPublicKey() (ed25519.PublicKey, string) {
	if len(e.catalogKeyOverride) == ed25519.PublicKeySize {
		return e.catalogKeyOverride, e.catalogKeyIDOverride
	}
	pub, id, _ := loadEmbeddedCatalogKey()
	return pub, id
}

// RefreshCatalog fetches and verifies the signed remote catalog from the
// configured catalogUrls (in order), updating the registry on success. A 304
// Not Modified keeps the current catalog. On any failure the previous trusted
// catalog stays in effect and the error is recorded for LastCatalogError().
func (e *Engine) RefreshCatalog(ctx context.Context) error {
	if !e.cfg.AllowRemoteCatalog || len(e.cfg.CatalogURLs) == 0 {
		return fmt.Errorf("%w: remote catalog is disabled", ErrInvalidConfig)
	}
	pub, keyID := e.catalogPublicKey()
	if len(pub) != ed25519.PublicKeySize {
		err := fmt.Errorf("%w: no catalog public key available", ErrInvalidCatalog)
		e.setCatalogError(err)
		return err
	}
	var lastErr error
	for _, u := range e.cfg.CatalogURLs {
		env, notModified, err := e.fetchCatalogFrom(ctx, u)
		if err != nil {
			lastErr = err
			continue
		}
		if notModified {
			e.setCatalogError(nil)
			return nil
		}
		verified, err := verifyCatalogBytes(env, pub, keyID, e.cfg.CatalogChannel, e.now())
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", u, err)
			continue
		}
		if err := e.applyRemoteEnvelope(verified, u); err != nil {
			lastErr = fmt.Errorf("%s: %w", u, err)
			continue
		}
		_ = e.saveCatalogCache(verified)
		if err := e.rebuildRegistry(); err != nil {
			e.setCatalogError(err)
			return err
		}
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no catalog URL succeeded", ErrInvalidCatalog)
	}
	e.setCatalogError(lastErr)
	return lastErr
}

// applyRemoteEnvelope validates and stores a verified catalog payload as the
// current trusted remote catalog (without touching the registry).
func (e *Engine) applyRemoteEnvelope(env CatalogEnvelope, source string) error {
	normalized := make([]Mirror, 0, len(env.Mirrors))
	for i, m := range env.Mirrors {
		nm, err := NormalizeMirror(m, e.cfg.AllowInsecure)
		if err != nil {
			return fmt.Errorf("mirror #%d (%q): %w", i, m.ID, err)
		}
		normalized = append(normalized, nm)
	}
	if len(normalized) == 0 {
		return fmt.Errorf("%w: catalog has no valid mirrors", ErrInvalidCatalog)
	}
	e.catalogMu.Lock()
	e.catalogRemote = normalized
	e.catalogMeta = env.Meta
	e.catalogSource = source
	e.catalogFetchedAt = e.now()
	e.catalogErr = ""
	e.catalogMu.Unlock()
	return nil
}

// fetchCatalogFrom performs one conditional GET; notModified is true on 304
// (or any 304 handling performed by the engine since the last adoption).
func (e *Engine) fetchCatalogFrom(ctx context.Context, u string) (data []byte, notModified bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fctx, cancel := context.WithTimeout(ctx, catalogFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	if e.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", e.cfg.UserAgent)
	}
	e.catalogMu.Lock()
	etag := e.catalogETags[u]
	hasCurrent := len(e.catalogRemote) > 0
	e.catalogMu.Unlock()
	if etag != "" && hasCurrent {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxCatalogBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > MaxCatalogBytes {
		return nil, false, fmt.Errorf("GET %s: catalog exceeds %d bytes", u, MaxCatalogBytes)
	}
	if et := strings.TrimSpace(resp.Header.Get("ETag")); et != "" {
		e.catalogMu.Lock()
		if e.catalogETags == nil {
			e.catalogETags = map[string]string{}
		}
		e.catalogETags[u] = et
		e.catalogMu.Unlock()
	}
	return body, false, nil
}

// loadCatalogCache reads + verifies the on-disk last-trusted catalog.
func (e *Engine) loadCatalogCache() (CatalogEnvelope, bool) {
	path := e.cfg.CatalogCacheFile
	if path == "" {
		return CatalogEnvelope{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return CatalogEnvelope{}, false
	}
	pub, keyID := e.catalogPublicKey()
	env, err := verifyCatalogBytes(raw, pub, keyID, e.cfg.CatalogChannel, e.now())
	if err != nil {
		return CatalogEnvelope{}, false
	}
	return env, true
}

func (e *Engine) saveCatalogCache(env CatalogEnvelope) error {
	path := e.cfg.CatalogCacheFile
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// newRegistryLayers builds a registry from builtin, then each layer in order.
// Same-ID entries replace earlier ones, so later layers (remote catalog, then
// config overrides) always win.
func newRegistryLayers(allowInsecure, disableBuiltin bool, layers ...[]Mirror) (*Registry, error) {
	r := &Registry{index: map[string]int{}, allowInsecure: allowInsecure}
	if !disableBuiltin {
		b, err := BuiltinMirrors()
		if err != nil {
			return nil, err
		}
		for _, m := range b {
			nm, err := NormalizeMirror(m, allowInsecure)
			if err != nil {
				return nil, fmt.Errorf("builtin mirror %q: %w", m.ID, err)
			}
			if err := r.appendLocked(nm, true); err != nil {
				return nil, err
			}
		}
	}
	for li, layer := range layers {
		for i, m := range layer {
			nm, err := NormalizeMirror(m, allowInsecure)
			if err != nil {
				return nil, fmt.Errorf("layer %d mirror #%d (%q): %w", li, i, m.ID, err)
			}
			if idx, ok := r.index[nm.ID]; ok {
				r.mirrors[idx] = nm
			} else if err := r.appendLocked(nm, false); err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}
