// Command catalogsign signs the MirrorGate mirror catalog for remote delivery.
//
// Usage:
//
//	# create a signing keypair (private key stays out of the repo)
//	go run ./cmd/catalogsign -gen-key -key /secure/catalog-signing.key \
//	   -pub-out core/catalog/pubkey.txt -key-id mg-catalog-2026-12
//
//	# sign the current embedded catalog -> dist/mirrors.catalog.json
//	go run ./cmd/catalogsign -key /secure/catalog-signing.key \
//	   -in core/catalog/mirrors.json -out dist/mirrors.catalog.json \
//	   -channel stable -expires 720h
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mirrorgate/core"
)

type catalogInput struct {
	Version   int           `json:"version"`
	UpdatedAt string        `json:"updatedAt"`
	Mirrors   []core.Mirror `json:"mirrors"`
}

func main() {
	var (
		genKey   = flag.Bool("gen-key", false, "generate a new ed25519 signing keypair")
		keyPath  = flag.String("key", "catalog-signing.key", "path to the base64 private key (never commit)")
		keyID    = flag.String("key-id", envOr("CATALOG_KEY_ID", "mg-catalog-2026-12"), "catalog signing key id")
		pubOut   = flag.String("pub-out", "core/catalog/pubkey.txt", "where -gen-key writes the embedded public key")
		in       = flag.String("in", "core/catalog/mirrors.json", "input mirrors catalog JSON")
		out      = flag.String("out", "dist/mirrors.catalog.json", "output signed catalog JSON")
		channel  = flag.String("channel", "stable", "catalog channel")
		expires  = flag.String("expires", "720h", "expiry duration (e.g. 720h) or RFC3339 timestamp; empty disables")
		version  = flag.Int("version", 0, "override catalog version (default: input version)")
		updated  = flag.String("updated-at", "", "override updatedAt (default: input updatedAt)")
	)
	flag.Parse()

	if *genKey {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			fail(err)
		}
		if err := os.MkdirAll(filepath.Dir(*keyPath), 0o700); err != nil {
			fail(err)
		}
		if err := os.WriteFile(*keyPath, []byte(base64.StdEncoding.EncodeToString(priv)+"\n"), 0o600); err != nil {
			fail(err)
		}
		pubText := "# MirrorGate catalog signing public key (ed25519).\n" +
			"# keyId\n" + *keyID + "\n" +
			"# base64 raw ed25519 public key\n" + base64.StdEncoding.EncodeToString(pub) + "\n"
		if err := os.MkdirAll(filepath.Dir(*pubOut), 0o700); err != nil {
			fail(err)
		}
		if err := os.WriteFile(*pubOut, []byte(pubText), 0o644); err != nil {
			fail(err)
		}
		fmt.Printf("wrote private key: %s (keep secret, never commit)\n", *keyPath)
		fmt.Printf("wrote public key:  %s\n", *pubOut)
		fmt.Printf("keyId=%s fingerprint=%s\n", *keyID, core.CatalogFingerprint(pub))
		return
	}

	priv, err := loadPrivateKey(*keyPath)
	if err != nil {
		fail(err)
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		fail(err)
	}
	var cat catalogInput
	if err := json.Unmarshal(raw, &cat); err != nil {
		fail(fmt.Errorf("parse %s: %w", *in, err))
	}
	if len(cat.Mirrors) == 0 {
		fail(fmt.Errorf("%s has no mirrors", *in))
	}
	meta := core.CatalogMeta{
		Version:   cat.Version,
		UpdatedAt: cat.UpdatedAt,
		Channel:   *channel,
	}
	if *version > 0 {
		meta.Version = *version
	}
	if *updated != "" {
		meta.UpdatedAt = *updated
	}
	if strings.TrimSpace(*expires) != "" {
		if d, err := time.ParseDuration(*expires); err == nil {
			meta.ExpiresAt = time.Now().UTC().Add(d).Format(time.RFC3339)
		} else if t, err := time.Parse(time.RFC3339, *expires); err == nil {
			meta.ExpiresAt = t.UTC().Format(time.RFC3339)
		} else {
			fail(fmt.Errorf("invalid -expires %q: use a duration like 720h or RFC3339", *expires))
		}
	}
	signed, err := core.SignCatalog(meta, cat.Mirrors, *keyID, priv)
	if err != nil {
		fail(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
		fail(err)
	}
	if err := os.WriteFile(*out, append(signed, '\n'), 0o644); err != nil {
		fail(err)
	}
	fmt.Printf("signed catalog -> %s (mirrors=%d version=%d channel=%s expiresAt=%s keyId=%s)\n",
		*out, len(cat.Mirrors), meta.Version, meta.Channel, meta.ExpiresAt, *keyID)
}

func loadPrivateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("private key %s is not base64: %w", path, err)
	}
	switch len(b) {
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	default:
		return nil, fmt.Errorf("private key %s has unexpected size %d", path, len(b))
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "catalogsign:", err)
	os.Exit(1)
}
