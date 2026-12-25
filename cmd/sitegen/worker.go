package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// workerRegion is the per-region routing score embedded into the edge Worker
// (must stay in sync with scripts/globalping-baseline.mjs rankForWorker).
type workerRegion struct {
	LatencyMS float64 `json:"latencyMs"`
	LatencyOK bool    `json:"latencyOk"`
	SpeedBps  float64 `json:"speedBps"`
	SpeedOK   bool    `json:"speedOk"`
	Score     float64 `json:"score"`
}

// workerMirror is the compact mirror shape embedded into the edge Worker.
// The Worker only knows how to turn a GitHub URL into a mirror URL and how to
// fall back; all probing/ranking happens at build time in sitegen.
type workerMirror struct {
	ID         string                  `json:"id"`
	Name       string                  `json:"name"`
	Host       string                  `json:"host"`
	Style      string                  `json:"style"`
	Base       string                  `json:"base,omitempty"`
	Template   string                  `json:"template,omitempty"`
	Kinds      []string                `json:"kinds"`
	Status     string                  `json:"status,omitempty"`
	Priority   int                     `json:"priority"`
	KindStatus map[string]string       `json:"kindStatus"`
	Score      float64                 `json:"score"`
	LatencyMS  float64                 `json:"latencyMs,omitempty"`
	SpeedBps   float64                 `json:"speedBps,omitempty"`
	Regions    map[string]workerRegion `json:"regions,omitempty"`
}

// workerRegionOrder mirrors edge/src/regions.js REGION_ORDER.
var workerRegionOrder = []string{"华北", "东北", "华东", "华中", "华南", "西南", "西北"}

// workerUsableStatus mirrors the Worker's usable() verdict list.
func workerUsableStatus(st string) bool {
	switch st {
	case "ok", "degraded", "unknown", "unprobed", "":
		return true
	}
	return false
}

func workerSpeedOf(b *baseline, regions map[string]regionStats, region string) float64 {
	if region != "全国" {
		if rg, ok := regions[region]; ok && rg.SpeedOK && rg.SpeedBps > 0 {
			return rg.SpeedBps
		}
	}
	if b != nil && b.SpeedOK && b.SpeedBps > 0 {
		return b.SpeedBps
	}
	return 0
}

func rankMirrorsForWorker(mirrors []*siteMirror) []workerMirror {
	type metrics struct {
		entry  *siteMirror
		b      *baseline
		regs   map[string]regionStats
		usable bool
	}
	all := make([]metrics, 0, len(mirrors))
	maxPriority := 0
	for _, m := range mirrors {
		if isMirrorOffline(m) {
			continue
		}
		if m.Priority > maxPriority {
			maxPriority = m.Priority
		}
		regs := map[string]regionStats{}
		if m.Baseline != nil && m.Baseline.Regions != nil {
			regs = m.Baseline.Regions
		}
		status := ""
		if m.Baseline != nil {
			status = m.Baseline.Status
		}
		all = append(all, metrics{entry: m, b: m.Baseline, regs: regs, usable: workerUsableStatus(status)})
	}
	if len(all) == 0 {
		return nil
	}

	regionMinLat := map[string]float64{}
	regionMaxSpeed := map[string]float64{}
	allRegions := append(append([]string(nil), workerRegionOrder...), "全国")
	for _, e := range all {
		b := e.b
		if b != nil && b.LatencyOK && b.LatencyMS > 0 {
			if regionMinLat["全国"] == 0 || b.LatencyMS < regionMinLat["全国"] {
				regionMinLat["全国"] = b.LatencyMS
			}
		}
		for _, r := range workerRegionOrder {
			rg, ok := e.regs[r]
			if ok && rg.LatencyOK && rg.LatencyMS > 0 {
				if regionMinLat[r] == 0 || rg.LatencyMS < regionMinLat[r] {
					regionMinLat[r] = rg.LatencyMS
				}
			}
			spd := workerSpeedOf(b, e.regs, r)
			if spd > 0 && regionMaxSpeed[r] < spd {
				regionMaxSpeed[r] = spd
			}
		}
		natSpd := workerSpeedOf(b, e.regs, "全国")
		if natSpd > 0 && regionMaxSpeed["全国"] < natSpd {
			regionMaxSpeed["全国"] = natSpd
		}
	}

	out := make([]workerMirror, 0, len(all))
	for _, e := range all {
		b := e.b
		m := e.entry
		natRel := 0.3
		if b != nil {
			natRel = b.Reliability
		}
		prioScore := 0.0
		if maxPriority > 0 {
			prioScore = float64(m.Priority) / float64(maxPriority)
			if prioScore > 1 {
				prioScore = 1
			}
		}
		regions := map[string]workerRegion{}
		for _, r := range allRegions {
			var latOK bool
			var latMs, rel, spd float64
			if r == "全国" {
				latOK = b != nil && b.LatencyOK && b.LatencyMS > 0
				if b != nil {
					latMs = b.LatencyMS
				}
				rel = natRel
				spd = workerSpeedOf(b, e.regs, "全国")
			} else {
				if rg, ok := e.regs[r]; ok {
					latOK = rg.LatencyOK && rg.LatencyMS > 0
					latMs = rg.LatencyMS
					rel = rg.Reliability
				}
				spd = workerSpeedOf(b, e.regs, r)
			}
			minLat := regionMinLat["全国"]
			if v, ok := regionMinLat[r]; ok && v > 0 {
				minLat = v
			}
			maxSpd := regionMaxSpeed["全国"]
			if v, ok := regionMaxSpeed[r]; ok && v > 0 {
				maxSpd = v
			}
			latScore := 0.0
			if latOK && latMs > 0 && minLat > 0 {
				latScore = minLat / latMs
				if latScore > 1 {
					latScore = 1
				}
			}
			speedScore := 0.0
			if spd > 0 && maxSpd > 0 {
				speedScore = spd / maxSpd
				if speedScore > 1 {
					speedScore = 1
				}
			}
			s := 0.35*latScore + 0.40*speedScore + 0.20*rel + 0.05*prioScore
			if !e.usable {
				s *= 0.05
			}
			regions[r] = workerRegion{
				LatencyMS: round2(latMs), LatencyOK: latOK,
				SpeedBps: round2(spd), SpeedOK: spd > 0,
				Score: round4(s),
			}
		}
		kindStatus := map[string]string{}
		if b != nil {
			for k, kr := range b.KindResults {
				if kr != nil && kr.Status != "" {
					kindStatus[k] = kr.Status
				}
			}
		}
		status := ""
		if b != nil {
			status = b.Status
		}
		nat := regions["全国"]
		out = append(out, workerMirror{
			ID: m.ID, Name: m.Name, Host: m.Host, Style: m.Style,
			Base: m.Base, Template: m.Template, Kinds: append([]string(nil), m.Kinds...),
			Status: status, Priority: m.Priority, KindStatus: kindStatus,
			Score: nat.Score, LatencyMS: nat.LatencyMS, SpeedBps: nat.SpeedBps,
			Regions: regions,
		})
	}

	idx := make([]int, len(out))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ia, ib := idx[a], idx[b]
		ua, ub := all[ia].usable, all[ib].usable
		if ua != ub {
			return ua
		}
		if out[ia].Score != out[ib].Score {
			return out[ia].Score > out[ib].Score
		}
		if all[ia].entry.Priority != all[ib].entry.Priority {
			return all[ia].entry.Priority > all[ib].entry.Priority
		}
		return all[ia].entry.ID < all[ib].entry.ID
	})
	ranked := make([]workerMirror, len(out))
	for i, at := range idx {
		ranked[i] = out[at]
	}
	return ranked
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func round4(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}

func writeWorkerModule(path string, data *siteData) error {
	ranked := rankMirrorsForWorker(data.Mirrors)
	payload := struct {
		GeneratedAt    string         `json:"generatedAt"`
		CatalogVersion int            `json:"catalogVersion"`
		CatalogUpdated string         `json:"catalogUpdatedAt"`
		GeneratedBy    string         `json:"generatedBy"`
		DefaultDirect  string         `json:"defaultDirect"`
		MirrorCount    int            `json:"mirrorCount"`
		Mirrors        []workerMirror `json:"mirrors"`
	}{
		GeneratedAt:    data.GeneratedAt.UTC().Format("2006-01-02T15:04:05Z"),
		CatalogVersion: data.CatalogVersion,
		CatalogUpdated: data.CatalogUpdatedAt,
		GeneratedBy:    "mirrorgate-sitegen + globalping",
		DefaultDirect:  "https://github.com",
		MirrorCount:    len(ranked),
		Mirrors:        ranked,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("// Code generated by cmd/sitegen + scripts/globalping-baseline.mjs; DO NOT EDIT.\n")
	b.WriteString("// Source: site/data/mirrors.json (curated MirrorGate catalog + hiwiki seed + build-time probes).\n")
	b.WriteString("// Regenerate with: go run ./cmd/sitegen\n\n")
	b.WriteString("export const MIRROR_DATA = ")
	b.Write(raw)
	b.WriteString(";\n\n")
	b.WriteString("export const MIRRORS = MIRROR_DATA.mirrors;\n")
	b.WriteString("export const GENERATED_AT = MIRROR_DATA.generatedAt;\n")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
