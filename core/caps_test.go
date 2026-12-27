package core

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCapsDerivedFromKindsAndValidated(t *testing.T) {
	// Legacy mirror without caps: capabilities are derived from its kinds.
	legacy, err := NormalizeMirror(Mirror{
		ID:     "legacy",
		Routes: []MirrorRoute{{Template: "https://legacy.example/{url}"}},
	}, false)
	if err != nil {
		t.Fatalf("legacy normalize: %v", err)
	}
	wantAll := Caps{Raw: true, Downloads: true, Clone: true, API: true, Browse: true}
	if legacy.Caps != wantAll {
		t.Errorf("legacy derived caps = %+v, want %+v", legacy.Caps, wantAll)
	}

	// Explicit caps consistent with explicit kinds.
	ok, err := NormalizeMirror(Mirror{
		ID:   "explicit",
		Caps: Caps{Raw: true, Downloads: true},
		Routes: []MirrorRoute{{Kinds: []string{KindRaw, KindRelease}, Template: "https://x.example/{url}"}},
	}, false)
	if err != nil {
		t.Fatalf("explicit consistent caps: %v", err)
	}
	if !ok.Caps.Raw || !ok.Caps.Downloads || ok.Caps.API {
		t.Errorf("explicit caps = %+v", ok.Caps)
	}

	// kinds containing api but caps.api false -> rejected.
	_, err = NormalizeMirror(Mirror{
		ID:     "bad-api",
		Caps:   Caps{Raw: true},
		Routes: []MirrorRoute{{Kinds: []string{KindRaw, KindAPI}, Template: "https://x.example/{url}"}},
	}, false)
	if err == nil || !strings.Contains(err.Error(), "caps.api") {
		t.Errorf("expected caps.api validation error, got %v", err)
	}

	// kinds containing git / web without their capabilities -> rejected.
	for _, tc := range []struct {
		kind string
		want string
	}{
		{KindGit, "caps.clone"},
		{KindWeb, "caps.browse"},
	} {
		_, err = NormalizeMirror(Mirror{
			ID:     "bad-" + tc.kind,
			Caps:   Caps{Raw: true},
			Routes: []MirrorRoute{{Kinds: []string{KindRaw, tc.kind}, Template: "https://x.example/{url}"}},
		}, false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("kind %s: expected %s validation error, got %v", tc.kind, tc.want, err)
		}
	}

	// Caps-only route (no kinds) takes exactly the kinds its caps imply.
	cloneOnly, err := NormalizeMirror(Mirror{
		ID:     "clone-only",
		Caps:   Caps{Clone: true},
		Routes: []MirrorRoute{{Template: "https://clone.example/{url}"}},
	}, false)
	if err != nil {
		t.Fatalf("caps-only normalize: %v", err)
	}
	if len(cloneOnly.Routes[0].Kinds) != 1 || cloneOnly.Routes[0].Kinds[0] != KindGit {
		t.Errorf("caps-only kinds = %v, want [git]", cloneOnly.Routes[0].Kinds)
	}

	browseOnly, err := NormalizeMirror(Mirror{
		ID:     "browse-only",
		Caps:   Caps{Browse: true},
		Routes: []MirrorRoute{{Template: "https://browse.example/{url}"}},
	}, false)
	if err != nil {
		t.Fatalf("browse-only normalize: %v", err)
	}
	if len(browseOnly.Routes[0].Kinds) != 1 || browseOnly.Routes[0].Kinds[0] != KindWeb {
		t.Errorf("browse-only kinds = %v, want [web]", browseOnly.Routes[0].Kinds)
	}
}

func TestBuiltinCatalogCapsDerived(t *testing.T) {
	ms, err := BuiltinMirrors()
	if err != nil {
		t.Fatalf("BuiltinMirrors: %v", err)
	}
	if len(ms) == 0 {
		t.Fatal("builtin catalog is empty")
	}
	for _, m := range ms {
		nm, err := NormalizeMirror(m, false)
		if err != nil {
			t.Fatalf("builtin mirror %q: %v", m.ID, err)
		}
		if nm.Caps.IsZero() {
			t.Errorf("builtin mirror %q has no derived caps", m.ID)
		}
	}
}

func TestAPIRoutingAndSensitiveSkip(t *testing.T) {
	apiPlain := Mirror{
		ID:     "api-plain",
		Caps:   Caps{API: true},
		Routes: []MirrorRoute{{Template: "https://api-plain.example/{url}"}},
	}
	apiSens := Mirror{
		ID:             "api-sens",
		AllowSensitive: true,
		Priority:       -1, // plain should win when non-sensitive
		Caps:           Caps{API: true},
		Routes:         []MirrorRoute{{Template: "https://api-sens.example/{url}"}},
	}
	e := mustEngine(t, baseTestConfig(apiPlain, apiSens))
	ctx := context.Background()

	d, err := e.Route(ctx, "https://api.github.com/repos/owner/repo", RouteOptions{Strategy: StrategyPriority})
	if err != nil {
		t.Fatalf("api route: %v", err)
	}
	if d.Kind != KindAPI || d.Selected == nil || d.Selected.MirrorID != "api-plain" {
		t.Fatalf("api route selected = %+v", d.Selected)
	}
	if !strings.HasPrefix(d.Selected.URL, "https://api-plain.example/") {
		t.Errorf("api target = %q", d.Selected.URL)
	}

	// A sensitive (Authorization) api request must not use the plain mirror;
	// only AllowSensitive mirrors (or direct) are eligible.
	d, err = e.Route(ctx, "https://api.github.com/user/repos", RouteOptions{Strategy: StrategyPriority, Sensitive: true})
	if err != nil {
		t.Fatalf("sensitive api route: %v", err)
	}
	if d.Selected == nil || d.Selected.MirrorID != "api-sens" {
		t.Fatalf("sensitive api selected = %+v", d.Selected)
	}
	for _, c := range d.Candidates {
		if c.MirrorID == "api-plain" && c.Eligible {
			t.Errorf("non-AllowSensitive mirror must be ineligible for sensitive api: %+v", c)
		}
	}

	// Direct disabled + no AllowSensitive mirror => ErrNoRoute (never leaks).
	e2 := mustEngine(t, baseTestConfig(apiPlain))
	if _, err := e2.Route(ctx, "https://api.github.com/user/repos", RouteOptions{Strategy: StrategyPriority, Sensitive: true}); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("expected ErrNoRoute for sensitive api without sensitive mirror, got %v", err)
	}

	// A generic prefix mirror (default kinds now include api) is api-eligible.
	generic := Mirror{ID: "generic", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://generic.example/{url}"}}}
	e3 := mustEngine(t, baseTestConfig(generic))
	d, err = e3.Route(ctx, "https://api.github.com/repos/o/r", RouteOptions{Strategy: StrategyPriority})
	if err != nil || d.Selected == nil || d.Selected.MirrorID != "generic" {
		t.Fatalf("generic mirror should serve api: err=%v selected=%+v", err, d.Selected)
	}
}

func TestPoolFilteringAndPresets(t *testing.T) {
	mk := func(id string, caps Caps) Mirror {
		return Mirror{ID: id, Caps: caps, Routes: []MirrorRoute{{Template: "https://" + id + ".example/{url}"}}}
	}
	rawOnly := mk("raw-only", Caps{Raw: true})
	dlOnly := mk("dl-only", Caps{Downloads: true})
	cloneOnly := mk("clone-only", Caps{Clone: true})
	browseOnly := mk("browse-only", Caps{Browse: true})
	apiOnly := mk("api-only", Caps{API: true})
	e := mustEngine(t, baseTestConfig(rawOnly, dlOnly, cloneOnly, browseOnly, apiOnly))
	ctx := context.Background()

	type routeCase struct {
		url      string
		wantID   string
		wantKind string
	}
	cases := []routeCase{
		{"https://github.com/o/r.git", "clone-only", KindGit},
		{"https://github.com/o/r", "browse-only", KindWeb},
		{"https://api.github.com/repos/o/r", "api-only", KindAPI},
		{"https://github.com/o/r/releases/download/v1/app.zip", "dl-only", KindRelease},
		{"https://raw.githubusercontent.com/o/r/main/x.txt", "raw-only", KindRaw},
		{"https://gist.githubusercontent.com/o/abc/raw/x", "raw-only", KindGist},
	}
	for _, tc := range cases {
		d, err := e.Route(ctx, tc.url, RouteOptions{Strategy: StrategyPriority})
		if err != nil {
			t.Errorf("%s: route error %v", tc.url, err)
			continue
		}
		if d.Kind != tc.wantKind {
			t.Errorf("%s: kind = %q, want %q", tc.url, d.Kind, tc.wantKind)
		}
		if d.Selected == nil || d.Selected.MirrorID != tc.wantID {
			t.Errorf("%s: selected = %+v, want %s", tc.url, d.Selected, tc.wantID)
		}
		// Exactly one mirror should be eligible for each capability-isolated kind.
		eligible := 0
		for _, c := range d.Candidates {
			if c.Eligible {
				eligible++
			}
		}
		if eligible != 1 {
			t.Errorf("%s: eligible count = %d, want 1", tc.url, eligible)
		}
	}

	// Auto presets: downloads -> speed, everything else -> latency.
	for _, kind := range []string{KindRelease, KindArchive, KindCodeload} {
		if _, mode := e.chooseEffective(StrategyAuto, kind); mode != ProbeModeSpeed {
			t.Errorf("%s: auto probe mode = %q, want speed", kind, mode)
		}
		if kindPool(kind) != poolSpeed {
			t.Errorf("%s: pool = %q, want speed", kind, kindPool(kind))
		}
	}
	for _, kind := range []string{KindRaw, KindGist, KindGit, KindWeb, KindAPI} {
		if _, mode := e.chooseEffective(StrategyAuto, kind); mode != ProbeModeLatency {
			t.Errorf("%s: auto probe mode = %q, want latency", kind, mode)
		}
	}
	if kindPool(KindGit) != poolClone || kindPool(KindWeb) != poolBrowse || kindPool(KindAPI) != poolAPI {
		t.Errorf("unexpected pool mapping: git=%s web=%s api=%s", kindPool(KindGit), kindPool(KindWeb), kindPool(KindAPI))
	}
}
