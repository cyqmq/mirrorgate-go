package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mirrorgate/core"
)

func TestMergeProbeSeparatesRawAndArchive(t *testing.T) {
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	lat := core.ProbeResult{MirrorID: "m1", OK: true, LatencyMS: 120, ProbedAt: now.Add(-time.Minute)}
	speed := core.ProbeResult{MirrorID: "m1", OK: true, LatencyMS: 180, SpeedBps: 2 * 1024 * 1024, ProbedAt: now}

	b := mergeProbe(nil, lat, true, speed, true, now)
	if b.Status != "ok" || !b.OK || b.Partial {
		t.Fatalf("both ok: got status=%q ok=%v partial=%v", b.Status, b.OK, b.Partial)
	}
	if b.Verification != "single" {
		t.Fatalf("single-point probe must not claim multi verification: %q", b.Verification)
	}
	if b.KindResults["raw"] == nil || b.KindResults["archive"] == nil {
		t.Fatalf("raw and archive must be recorded separately: %+v", b.KindResults)
	}
	if !b.CheckedAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("checkedAt should use probe time: %v", b.CheckedAt)
	}

	// raw failed (403 throttled), archive ok -> partial availability.
	rawFail := core.ProbeResult{MirrorID: "m1", StatusCode: 403, Error: "HTTP 403（被拒绝）"}
	b = mergeProbe(nil, rawFail, true, speed, true, now)
	if b.Status != "degraded" || b.OK || !b.Partial {
		t.Fatalf("raw throttled + archive ok: got status=%q ok=%v partial=%v", b.Status, b.OK, b.Partial)
	}
	if b.KindResults["raw"].Status != "throttled" || !b.KindResults["archive"].OK {
		t.Fatalf("unexpected kinds: raw=%+v archive=%+v", b.KindResults["raw"], b.KindResults["archive"])
	}
	if !strings.Contains(b.Note, "部分可用") || !strings.Contains(b.Note, "raw") {
		t.Fatalf("partial note missing: %q", b.Note)
	}
	if b.ErrorKind != "throttled" {
		t.Fatalf("errorKind should follow the failed kind: %q", b.ErrorKind)
	}
	if b.LatencyMS != 180 && b.LatencyMS != 120 {
		t.Fatalf("unexpected latency: %v", b.LatencyMS)
	}
	if b.SpeedBps <= 0 || !b.SpeedOK {
		t.Fatalf("archive speed should be kept: ok=%v bps=%v", b.SpeedOK, b.SpeedBps)
	}

	// raw timeout, archive ok -> partial with timeout errorKind.
	rawTimeout := core.ProbeResult{MirrorID: "m1", Error: "request timeout"}
	b = mergeProbe(nil, rawTimeout, true, speed, true, now)
	if b.Status != "degraded" || !b.Partial || b.ErrorKind != "timeout" {
		t.Fatalf("raw timeout + archive ok: got status=%q partial=%v errorKind=%q", b.Status, b.Partial, b.ErrorKind)
	}

	// both failed: DNS/blocked text stays in note and errorKind.
	dns1 := core.ProbeResult{MirrorID: "m1", Error: "DNS 污染/被阻断（多视点解析不一致，疑似 DNS 污染）"}
	dns2 := core.ProbeResult{MirrorID: "m1", Error: "DNS 污染/被阻断（多视点解析不一致，疑似 DNS 污染）"}
	b = mergeProbe(nil, dns1, true, dns2, true, now)
	if b.Status != "failed" || b.OK || b.Partial {
		t.Fatalf("both blocked: got status=%q ok=%v partial=%v", b.Status, b.OK, b.Partial)
	}
	if !strings.Contains(b.Note, "DNS 污染/被阻断") {
		t.Fatalf("blocked note lost: %q", b.Note)
	}
}

func TestMergeProbeFallbackDoesNotInventArchive(t *testing.T) {
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	lat := core.ProbeResult{MirrorID: "m1", OK: true, LatencyMS: 100}
	speed := core.ProbeResult{MirrorID: "m1", OK: true, Fallback: true, LatencyMS: 140}
	b := mergeProbe(nil, lat, true, speed, true, now)
	if !b.SpeedFallback {
		t.Fatalf("fallback flag lost")
	}
	if _, ok := b.KindResults["archive"]; ok {
		t.Fatalf("fallback must not fabricate an archive kind result: %+v", b.KindResults["archive"])
	}
	if b.KindResults["raw"] == nil || !b.KindResults["raw"].OK {
		t.Fatalf("raw kind missing: %+v", b.KindResults["raw"])
	}
	if b.Status != "ok" || b.Verification != "single" {
		t.Fatalf("unexpected status=%q verification=%q", b.Status, b.Verification)
	}
}

func TestMonitorOverlayPreservesGlobalpingMultiEvidence(t *testing.T) {
	entry := monitorBaselineEntry{
		Source: "monitor", CheckedAt: 1798176000000,
		Status: "ok",
		KindResults: map[string]rawKindResult{
			"raw":     {Status: json.RawMessage("200"), OK: boolRef(true), LatencyMS: 90, SpeedBps: 1000},
			"archive": {Status: json.RawMessage("200"), OK: boolRef(true), LatencyMS: 80, SpeedBps: 2000},
		},
	}
	prev := &baseline{
		Source: "globalping", Status: "ok", Verification: "multi",
		Regions:    map[string]regionStats{"全国": {Probes: 17, OK: 15, Failed: 2, LatencyMS: 88}},
		Globalping: map[string]interface{}{"total": 17},
		KindResults: map[string]*kindResult{
			"raw": {
				Kind: "raw", Status: "failed", OK: false, Reachable: false, ErrorKind: "dns",
				Error: "DNS 污染/被阻断", Source: "globalping", Verification: "multi",
			},
			"archive": {
				Kind: "archive", Status: "ok", OK: true, Reachable: true, LatencyMS: 85, SpeedBps: 3000,
				Source: "globalping", Verification: "multi",
			},
		},
	}
	b := monitorBaselineFor(entry, prev)
	if b.Status != "degraded" || !b.Partial {
		t.Fatalf("one multi kind failed: got status=%q partial=%v", b.Status, b.Partial)
	}
	if b.Verification != "multi" {
		t.Fatalf("multi evidence must stay multi, got %q", b.Verification)
	}
	if b.Source != "globalping" {
		t.Fatalf("all kind evidence from globalping should keep source globalping, got %q", b.Source)
	}
	if b.KindResults["raw"].Status != "failed" || b.KindResults["raw"].ErrorKind != "dns" {
		t.Fatalf("fresh monitor ok must not overwrite authoritative multi raw failure: %+v", b.KindResults["raw"])
	}
	if b.KindResults["raw"].Monitor == nil || !b.KindResults["raw"].Monitor.OK {
		t.Fatalf("fresh monitor observation should be kept alongside multi verdict: %+v", b.KindResults["raw"].Monitor)
	}
	if b.ErrorKind != "dns" {
		t.Fatalf("errorKind should come from failed multi kind: %q", b.ErrorKind)
	}
	if !strings.Contains(b.Note, "部分可用") || !strings.Contains(b.Note, "raw") {
		t.Fatalf("partial note missing: %q", b.Note)
	}
	if len(b.Regions) != 1 || b.RegionsKind != "archive" {
		t.Fatalf("Globalping regions must be preserved: %+v kind=%q", b.Regions, b.RegionsKind)
	}
	if got, _ := b.Globalping["kind"].(string); got != "archive" {
		t.Fatalf("globalping metadata should be marked archive: %+v", b.Globalping)
	}

	// A single-point kind is replaced by the latest monitor observation.
	singlePrev := &baseline{
		Source: "monitor", Status: "degraded", Verification: "single",
		KindResults: map[string]*kindResult{
			"raw":     {Kind: "raw", Status: "failed", ErrorKind: "timeout", Source: "monitor", Verification: "single"},
			"archive": {Kind: "archive", Status: "ok", OK: true, Source: "monitor", Verification: "single"},
		},
	}
	b = monitorBaselineFor(entry, singlePrev)
	if b.Status != "ok" || b.Partial || b.Verification != "single" || b.Source != "monitor" {
		t.Fatalf("single monitor overlay: got status=%q partial=%v verification=%q source=%q", b.Status, b.Partial, b.Verification, b.Source)
	}
	if !b.KindResults["raw"].OK || b.KindResults["raw"].Verification != "single" {
		t.Fatalf("latest monitor raw ok should replace old single failure: %+v", b.KindResults["raw"])
	}
	if b.KindResults["raw"].Monitor != nil {
		t.Fatalf("single-point overlay should not attach a multi monitor sidecar: %+v", b.KindResults["raw"].Monitor)
	}
}

func TestMonitorOverlayBlockedAllKinds(t *testing.T) {
	entry := monitorBaselineEntry{
		Source: "monitor", CheckedAt: 1798176000000, Status: "failed",
		KindResults: map[string]rawKindResult{
			"raw":     {Status: json.RawMessage("0"), OK: boolRef(false), Error: "DNS 污染/被阻断（NXDOMAIN）", ErrorKind: "dns"},
			"archive": {Status: json.RawMessage("0"), OK: boolRef(false), Error: "DNS 污染/被阻断（NXDOMAIN）", ErrorKind: "dns"},
		},
	}
	b := monitorBaselineFor(entry, nil)
	if b.Status != "failed" || b.Partial || b.Verification != "single" {
		t.Fatalf("blocked: got status=%q partial=%v verification=%q", b.Status, b.Partial, b.Verification)
	}
	if b.ErrorKind != "dns" || !strings.Contains(b.Note, "DNS 污染/被阻断") {
		t.Fatalf("blocked classification lost: errorKind=%q note=%q", b.ErrorKind, b.Note)
	}
}

func TestOfflineOverridesAndWorkerExclusion(t *testing.T) {
	dir := t.TempDir()
	overridePath := filepath.Join(dir, "offline.json")
	raw := `{"a":1798176000000,"b":null,"missing":1798176000000}`
	if err := os.WriteFile(overridePath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	data := &siteData{Mirrors: []*siteMirror{
		{ID: "a", Name: "A", Host: "a.example", Style: "url", Base: "https://a.example/", Kinds: []string{"raw"}, Priority: 1},
		{ID: "b", Name: "B", Host: "b.example", Style: "url", Base: "https://b.example/", Kinds: []string{"raw"}, Priority: 1},
		{ID: "c", Name: "C", Host: "c.example", Style: "url", Base: "https://c.example/", Kinds: []string{"raw"}, Priority: 1, OfflineSince: "2026-12-01T00:00:00Z"},
		{ID: "d", Name: "D", Host: "d.example", Style: "url", Base: "https://d.example/", Kinds: []string{"raw"}, Priority: 1},
	}}
	applyOfflineOverrides(data, overridePath)
	if !isMirrorOffline(data.Mirrors[0]) {
		t.Fatalf("override for a not applied")
	}
	if isMirrorOffline(data.Mirrors[1]) {
		t.Fatalf("null override must not mark b offline")
	}
	if !isMirrorOffline(data.Mirrors[2]) {
		t.Fatalf("existing offline marker for c lost")
	}
	if isMirrorOffline(data.Mirrors[3]) {
		t.Fatalf("d must stay online")
	}
	// Numeric overrides stay JSON numbers in the published snapshot.
	encoded, err := json.Marshal(data.Mirrors[0].OfflineSince)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(encoded)) != "1798176000000" {
		t.Fatalf("offlineSince must remain a number, got %s", encoded)
	}

	ranked := rankMirrorsForWorker(data.Mirrors)
	if len(ranked) != 2 {
		t.Fatalf("worker should exclude offline mirrors, got %d: %+v", len(ranked), ranked)
	}
	for _, wm := range ranked {
		if wm.ID == "a" || wm.ID == "c" {
			t.Fatalf("offline mirror leaked into worker ranking: %s", wm.ID)
		}
	}
	// Failed mirrors are ranked below usable ones.
	data.Mirrors[1].Baseline = &baseline{Status: "failed", Reliability: 0}
	data.Mirrors[3].Baseline = &baseline{Status: "ok", Reliability: 1, LatencyOK: true, LatencyMS: 50, SpeedOK: true, SpeedBps: 1000}
	ranked = rankMirrorsForWorker(data.Mirrors)
	if len(ranked) != 2 || ranked[0].ID != "d" || ranked[1].ID != "b" {
		t.Fatalf("failed mirror b must rank after ok mirror d: %+v", ranked)
	}

	outPath := filepath.Join(dir, "mirrors.generated.js")
	data.GeneratedAt = time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	if err := writeWorkerModule(outPath, data); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(content)
	if !strings.Contains(s, `"d"`) || !strings.Contains(s, `"b"`) {
		t.Fatalf("worker module missing online mirrors: %s", s)
	}
	if strings.Contains(s, `"a"`) || strings.Contains(s, `"c"`) {
		t.Fatalf("worker module leaked offline mirror ids: %s", s)
	}
}

func TestSoftKindWebDoesNotDegradeDownloads(t *testing.T) {
	entry := monitorBaselineEntry{
		Source: "monitor", CheckedAt: 1798176000000,
		Status: "ok",
		KindResults: map[string]rawKindResult{
			"raw":     {Status: json.RawMessage("200"), OK: boolRef(true), LatencyMS: 90, Cors: "yes"},
			"archive": {Status: json.RawMessage("200"), OK: boolRef(true), LatencyMS: 80, Cors: "yes"},
			"web":     {Status: json.RawMessage("404"), OK: boolRef(false), Error: "HTTP 404", Cors: "yes"},
		},
	}
	b := monitorBaselineFor(entry, nil)
	// Downloads (raw+archive) are fine: a web 404 must not degrade the overall
	// status (soft kind), but stays recorded per-kind for web routing.
	if b.Status != "ok" || !b.OK || b.Partial {
		t.Fatalf("soft web failure must not degrade downloads: got status=%q ok=%v partial=%v", b.Status, b.OK, b.Partial)
	}
	if b.KindResults["web"] == nil || b.KindResults["web"].Status != "failed" {
		t.Fatalf("web kind must stay recorded per-kind: %+v", b.KindResults["web"])
	}
	if b.Cors != "yes" {
		t.Fatalf("cors should propagate from kinds, got %q", b.Cors)
	}
	if b.KindResults["raw"].Cors != "yes" {
		t.Fatalf("per-kind cors not carried: %+v", b.KindResults["raw"])
	}
}
