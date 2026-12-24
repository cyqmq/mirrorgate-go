package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mirrorgate/core"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIBasics(t *testing.T) {
	code, out, _ := runCLI(t, "version")
	if code != 0 || strings.TrimSpace(out) != "mirrorgate "+core.Version {
		t.Errorf("version: code=%d out=%q", code, out)
	}
	if code, _, errOut := runCLI(t); code != 2 || !strings.Contains(errOut, "用法") {
		t.Errorf("no args: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := runCLI(t, "bogus"); code != 2 || !strings.Contains(errOut, "未知命令") {
		t.Errorf("unknown command: code=%d err=%q", code, errOut)
	}
}

func TestCLIResolveRouteAndStatusOffline(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := `{"disableBuiltin":true,"enableDirect":false,"probe":{"autoProbe":false},"mirrors":[
		{"id":"low","priority":1,"routes":[{"template":"https://low.example/{url}"}]},
		{"id":"high","priority":9,"routes":[{"template":"https://high.example/{url}"}]}
	]}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/o/r/releases/download/v1/a.zip"

	code, out, errOut := runCLI(t, "--config", cfgPath, "--no-state", "--strategy", "priority", "resolve", url)
	if code != 0 || strings.TrimSpace(out) != "https://high.example/"+url {
		t.Fatalf("resolve: code=%d out=%q err=%q", code, out, errOut)
	}

	// A command-level --strategy overrides the global --strategy.
	code, out, errOut = runCLI(t, "--config", cfgPath, "--no-state", "--strategy", "latency", "resolve", "--strategy", "priority", url)
	if code != 0 || strings.TrimSpace(out) != "https://high.example/"+url {
		t.Fatalf("resolve override: code=%d out=%q err=%q", code, out, errOut)
	}
	// An invalid global strategy is rejected before any routing happens.
	if code, _, errOut = runCLI(t, "--config", cfgPath, "--no-state", "--strategy", "nope", "resolve", url); code == 0 || !strings.Contains(errOut, "unknown strategy") {
		t.Errorf("invalid global strategy: code=%d err=%q", code, errOut)
	}

	code, out, errOut = runCLI(t, "--config", cfgPath, "--no-state", "route", "--json", "--strategy", "priority", url)
	if code != 0 {
		t.Fatalf("route --json: code=%d err=%q", code, errOut)
	}
	var decision core.RouteDecision
	if err := json.Unmarshal([]byte(out), &decision); err != nil {
		t.Fatalf("route JSON: %v\n%s", err, out)
	}
	if decision.Selected == nil || decision.Selected.MirrorID != "high" || decision.Kind != core.KindRelease {
		t.Errorf("unexpected decision: %+v", decision)
	}

	// Sensitive routing with direct disabled has no eligible route.
	code, _, errOut = runCLI(t, "--config", cfgPath, "--no-state", "resolve", "--sensitive", "--strategy", "priority", url)
	if code == 0 || !strings.Contains(errOut, "no eligible route") {
		t.Errorf("sensitive resolve should fail: code=%d err=%q", code, errOut)
	}

	code, out, errOut = runCLI(t, "--config", cfgPath, "--no-state", "status", "--json")
	if code != 0 {
		t.Fatalf("status: code=%d err=%q", code, errOut)
	}
	var snap core.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if snap.MirrorCount != 2 || snap.EnabledCount != 2 || snap.DirectEnabled {
		t.Errorf("unexpected snapshot: %+v", snap)
	}
}

func TestCLIMirrorsImportSaveHonorsExistingConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	// Include a UTF-8 BOM like PowerShell 5.1 / Notepad may produce.
	cfg := "\ufeff" + `{"probe":{"autoProbe":false},"mirrors":[
		{"id":"existing","priority":5,"routes":[{"template":"https://existing.example/{url}"}]}
	]}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	importPath := filepath.Join(dir, "mirrors.txt")
	importSpec := "\ufeff" + strings.Join([]string{
		"existing | https://dup.example/{url}",
		"my-mirror | https://mirror.example.com/{url}",
		"https://custom.example.org/",
		"bad line",
	}, "\n")
	if err := os.WriteFile(importPath, []byte(importSpec), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "--config", cfgPath, "--no-state", "mirrors", "import", "--format", "text", "--save", cfgPath, importPath)
	if code != 0 {
		t.Fatalf("import: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, want := range []string{"新增 2 个", "已存在 1 个", "无效 1 个", "已写入配置"} {
		if !strings.Contains(out, want) {
			t.Errorf("import output missing %q:\n%s", want, out)
		}
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved core.Config
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("saved config is not valid JSON: %v\n%s", err, raw)
	}
	if len(saved.Mirrors) != 3 {
		t.Fatalf("saved mirrors = %d, want 3: %+v", len(saved.Mirrors), saved.Mirrors)
	}
	// The existing config entry must remain untouched; the duplicate import is skipped.
	if got := saved.Mirrors[0].Routes[0].Template; got != "https://existing.example/{url}" {
		t.Errorf("existing mirror was overwritten: template=%q", got)
	}
	if saved.Mirrors[1].ID != "my-mirror" || saved.Mirrors[1].Routes[0].Template != "https://mirror.example.com/{url}" {
		t.Errorf("my-mirror not saved correctly: %+v", saved.Mirrors[1])
	}
	if saved.Mirrors[2].ID != "custom.example.org" || saved.Mirrors[2].Routes[0].Template != "https://custom.example.org/{url}" {
		t.Errorf("bare prefix not normalized: %+v", saved.Mirrors[2])
	}
	if saved.Probe.AutoProbe == nil || !*saved.Probe.AutoProbe {
		t.Errorf("unrelated config fields were not preserved: autoProbe=%v", saved.Probe.AutoProbe)
	}

	// The saved config must be usable as-is (new mirror participates in routing).
	code, out, errOut = runCLI(t, "--config", cfgPath, "--no-state", "mirrors", "list", "--json")
	if code != 0 {
		t.Fatalf("list after save: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(out, "my-mirror") || !strings.Contains(out, "custom.example.org") {
		t.Errorf("saved mirrors missing from list output:\n%s", out)
	}
}

func TestCLIBadConfigAndBadDestination(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"unknownField":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCLI(t, "--config", bad, "--no-state", "status"); code == 0 || !strings.Contains(errOut, "unknownField") {
		t.Errorf("unknown config field: code=%d err=%q", code, errOut)
	}

	// Downloading a non-GitHub URL to a directory must fail without network access.
	if code, _, _ := runCLI(t, "--no-state", "download", "-o", dir, "https://example.com/x"); code == 0 {
		t.Errorf("download to a directory should fail")
	}
}
