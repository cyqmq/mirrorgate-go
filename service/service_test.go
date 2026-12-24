package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"mirrorgate/core"
)

const testConfig = `{
  "disableBuiltin": true,
  "enableDirect": false,
  "probe": {"autoProbe": false},
  "mirrors": [
    {"id": "m1", "priority": 5, "routes": [{"template": "https://m1.example/{url}"}]},
    {"id": "m2", "priority": 1, "routes": [{"template": "https://m2.example/{url}"}]}
  ]
}`

func TestServiceLifecycleAndJSON(t *testing.T) {
	svc, err := New(testConfig)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()
	if Version() != core.Version || svc.Engine() == nil {
		t.Fatalf("unexpected version/engine")
	}

	status, err := svc.Status()
	if err != nil {
		t.Fatal(err)
	}
	var snap core.Snapshot
	if err := json.Unmarshal([]byte(status), &snap); err != nil {
		t.Fatalf("status JSON: %v (%s)", err, status)
	}
	if snap.MirrorCount != 2 || snap.EnabledCount != 2 || snap.DirectEnabled {
		t.Errorf("unexpected snapshot: %+v", snap)
	}

	url := "https://github.com/o/r/releases/download/v1/a.zip"
	routeJSON, err := svc.Route(context.Background(), url, `{"strategy":"priority"}`)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	var decision core.RouteDecision
	if err := json.Unmarshal([]byte(routeJSON), &decision); err != nil {
		t.Fatalf("route JSON: %v", err)
	}
	if decision.Selected == nil || decision.Selected.MirrorID != "m1" || len(decision.Candidates) != 2 {
		t.Errorf("unexpected decision: %+v", decision)
	}

	resolved, err := svc.Resolve(context.Background(), url, "")
	if err != nil || resolved != "https://m1.example/"+url {
		t.Errorf("Resolve = %q, %v", resolved, err)
	}

	// Sensitive request with direct disabled yields ErrNoRoute.
	if _, err := svc.Resolve(context.Background(), url, `{"sensitive":true}`); !errors.Is(err, core.ErrNoRoute) {
		t.Errorf("sensitive Resolve err = %v, want ErrNoRoute", err)
	}
	if _, err := svc.Route(context.Background(), url, `{"sensitive":true}`); !errors.Is(err, core.ErrNoRoute) {
		t.Errorf("sensitive Route err = %v, want ErrNoRoute", err)
	}

	// Unknown JSON fields are rejected rather than silently ignored.
	badOpts := []struct {
		name string
		call func() error
	}{
		{"route unknown field", func() error {
			_, err := svc.Route(context.Background(), url, `{"stratgy":"speed"}`)
			return err
		}},
		{"route trailing data", func() error {
			_, err := svc.Route(context.Background(), url, `{"strategy":"speed"} {}`)
			return err
		}},
		{"probe unknown field", func() error {
			_, err := svc.Probe(context.Background(), `{"mode":"latency","bogus":1}`)
			return err
		}},
		{"download unknown field", func() error {
			_, err := svc.Download(context.Background(), url, "dest.bin", `{"output":"x"}`)
			return err
		}},
	}
	for _, tc := range badOpts {
		if err := tc.call(); !errors.Is(err, core.ErrInvalidConfig) {
			t.Errorf("%s: err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// Import text definitions; duplicates are reported as skipped.
	imp, err := svc.ImportMirrors("m3 | https://m3.example/{url}\n# comment\nbad line without url\n\nm1 | https://dup.example/{url}", "text")
	if err != nil {
		t.Fatalf("ImportMirrors: %v", err)
	}
	var res core.ImportResult
	if err := json.Unmarshal([]byte(imp), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1 || res.Added[0] != "m3" || len(res.Invalid) != 1 || res.Invalid[0].Entry != "bad line without url" {
		t.Errorf("unexpected import result: %+v", res)
	}
	// m1 already exists as a config mirror and is skipped (not overwritten).
	if len(res.Skipped) != 1 || res.Skipped[0] != "m1" {
		t.Errorf("expected duplicate m1 skipped: %+v", res)
	}
	if _, err := svc.ImportMirrors("{not valid", "json"); !errors.Is(err, core.ErrInvalidMirror) {
		t.Errorf("bad JSON import err = %v, want ErrInvalidMirror", err)
	}

	// Download option validation happens before any network access.
	if _, err := svc.Download(context.Background(), url, "", ""); !errors.Is(err, core.ErrInvalidConfig) {
		t.Errorf("empty dest download err = %v", err)
	}
}

func TestServiceNewRejectsBadConfig(t *testing.T) {
	if _, err := New(`{"unknownTopLevel":true}`); !errors.Is(err, core.ErrInvalidConfig) {
		t.Errorf("unknown config field: %v", err)
	}
	if _, err := New(`{broken`); !errors.Is(err, core.ErrInvalidConfig) {
		t.Errorf("broken JSON: %v", err)
	}
	if _, err := New(`{"defaultStrategy":"nope"}`); !errors.Is(err, core.ErrUnknownStrategy) {
		t.Errorf("bad strategy: %v", err)
	}
	if _, err := New(`{"mirrors":[{"id":"x","routes":[{"template":"ftp://x/{url}"}]}]}`); !errors.Is(err, core.ErrInvalidMirror) {
		t.Errorf("bad mirror: %v", err)
	}
	svc, err := New("")
	if err != nil {
		t.Fatalf("default config should work: %v", err)
	}
	defer svc.Close()
	if s, err := svc.Status(); err != nil || !strings.Contains(s, `"mirrorCount"`) {
		t.Errorf("default status: err=%v len=%d", err, len(s))
	}
}

func TestErrorCodeMapping(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{fmt.Errorf("wrapped: %w", context.Canceled), "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("%w: detail", core.ErrInvalidURL), "invalid_argument"},
		{core.ErrNoRoute, "no_route"},
		{fmt.Errorf("x: %w", core.ErrNotFound), "not_found"},
		{core.ErrUnauthorized, "unauthorized"},
		{core.ErrChecksumMismatch, "checksum_mismatch"},
		{ErrClosed, "closed"},
		{errors.New("random"), "internal"},
	}
	for _, tc := range cases {
		if got := ErrorCode(tc.err); got != tc.want {
			t.Errorf("ErrorCode(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
