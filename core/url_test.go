package core

import (
	"errors"
	"strings"
	"testing"
)

func TestParseGitHubURLKinds(t *testing.T) {
	cases := []struct {
		raw        string
		kind       string
		github     bool
		directOnly bool
		owner      string
		repo       string
		ref        string
		path       string
		tag        string
		file       string
	}{
		{"https://github.com/owner/repo/releases/download/v1.2.3/app.zip", KindRelease, true, false, "owner", "repo", "", "v1.2.3/app.zip", "v1.2.3", "app.zip"},
		{"https://github.com/owner/repo/releases/latest/download/app.zip", KindRelease, true, false, "owner", "repo", "", "app.zip", "latest", "app.zip"},
		{"https://github.com/owner/repo/releases/download/v2/app.zip?download=1", KindRelease, true, false, "owner", "repo", "", "v2/app.zip", "v2", "app.zip"},
		{"github.com/owner/repo/archive/refs/tags/v1.tar.gz", KindArchive, true, false, "owner", "repo", "", "refs/tags/v1.tar.gz", "", ""},
		{"https://github.com/owner/repo/raw/main/docs/read me.md", KindRaw, true, false, "owner", "repo", "main", "docs/read%20me.md", "", ""},
		{"https://raw.githubusercontent.com/owner/repo/main/a/b.txt", KindRaw, true, false, "owner", "repo", "main", "a/b.txt", "", ""},
		{"https://github.com/owner/repo.git", KindGit, true, false, "owner", "repo", "", "", "", ""},
		{"https://github.com/owner/repo.git/info/refs?service=git-upload-pack", KindGit, true, false, "owner", "repo", "", "", "", ""},
		{"https://github.com/owner/repo/info/refs?service=git-upload-pack", KindGit, true, false, "owner", "repo", "", "", "", ""},
		{"https://github.com/owner/repo", KindWeb, true, false, "owner", "repo", "", "", "", ""},
		{"https://github.com/owner/repo/issues/1", KindWeb, true, false, "owner", "repo", "", "", "", ""},
		{"https://gist.github.com/user/abc123", KindGist, true, false, "user", "abc123", "", "", "", ""},
		{"https://codeload.github.com/owner/repo/zip/refs/heads/main", KindCodeload, true, false, "owner", "repo", "", "", "", ""},
		{"https://api.github.com/repos/owner/repo", KindAPI, true, false, "", "", "", "", "", ""},
		{"https://objects.githubusercontent.com/github-production-release-asset/123", KindOther, true, true, "", "", "", "", "", ""},
		{"https://example.com/file.zip", KindOther, false, true, "", "", "", "", "", ""},
	}
	for _, tc := range cases {
		info, err := ParseGitHubURL(tc.raw)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.raw, err)
		}
		if info.Kind != tc.kind || info.GitHub != tc.github || info.DirectOnly != tc.directOnly {
			t.Errorf("%s: got kind=%s github=%v directOnly=%v, want kind=%s github=%v directOnly=%v",
				tc.raw, info.Kind, info.GitHub, info.DirectOnly, tc.kind, tc.github, tc.directOnly)
		}
		if info.Owner != tc.owner || info.Repo != tc.repo || info.Ref != tc.ref || info.Path != tc.path || info.Tag != tc.tag || info.File != tc.file {
			t.Errorf("%s: fields = owner=%q repo=%q ref=%q path=%q tag=%q file=%q", tc.raw, info.Owner, info.Repo, info.Ref, info.Path, info.Tag, info.File)
		}
	}
}

func TestParseGitHubURLNormalization(t *testing.T) {
	info, err := ParseGitHubURL("  http://www.github.com:80/owner/repo?x=1#readme  ")
	if err == nil {
		t.Fatalf("port 80 should be rejected, got %+v", info)
	}
	info, err = ParseGitHubURL("  http://www.github.com/owner/repo?x=1#readme  ")
	if err != nil {
		t.Fatal(err)
	}
	if info.Original != "https://github.com/owner/repo?x=1" {
		t.Errorf("normalized URL = %q", info.Original)
	}
	if info.Fragment != "readme" || info.Query != "x=1" {
		t.Errorf("query/fragment = %q/%q", info.Query, info.Fragment)
	}
	if got := info.FullURL(); got != "https://github.com/owner/repo?x=1#readme" {
		t.Errorf("FullURL = %q", got)
	}
}

func TestParseGitHubURLErrors(t *testing.T) {
	bad := []string{"", "ftp://github.com/a/b", "https://user:pass@github.com/a/b", "not a url", "https://github.com:8443/a/b"}
	for _, raw := range bad {
		if _, err := ParseGitHubURL(raw); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("%q: expected ErrInvalidURL, got %v", raw, err)
		}
	}
}

func TestValidateTemplate(t *testing.T) {
	good := []string{
		"https://gh.example/{url}",
		"https://raw.example/{owner}/{repo}/{ref}/{path}",
		"https://gh.example/go/{url}?mirror=1",
		"https://gh.example/{host}/{owner}/{repo}",
	}
	for _, tpl := range good {
		if err := ValidateTemplate(tpl, false); err != nil {
			t.Errorf("%q: unexpected error: %v", tpl, err)
		}
	}
	bad := []string{
		"", "http://gh.example/{url}", "ftp://gh.example/{url}", "https://gh.example/static",
		"https://gh.example/{owner}", "https://gh.example/{unknown}", "https://gh.example/{url",
		"https://gh.example/{url} extra", "https://user:pass@gh.example/{url}", "https://gh.example/{owner}/{repo}/{bad}",
	}
	for _, tpl := range bad {
		if err := ValidateTemplate(tpl, false); err == nil {
			t.Errorf("%q: expected error", tpl)
		}
	}
	if err := ValidateTemplate("http://127.0.0.1:1234/{url}", true); err != nil {
		t.Errorf("http template with allowInsecure: %v", err)
	}
}

func TestMatchRoute(t *testing.T) {
	prefix := Mirror{ID: "prefix", Routes: []MirrorRoute{{Kinds: DefaultMirrorKinds(), Template: "https://gh.example/{url}"}}}
	rawNative := Mirror{ID: "raw-native", Routes: []MirrorRoute{{Kinds: []string{KindRaw}, Template: "https://raw.example/{owner}/{repo}/{ref}/{path}"}}}
	restricted := Mirror{ID: "release-only", Routes: []MirrorRoute{{Kinds: []string{KindRelease}, Template: "https://rel.example/{url}"}}}

	info, _ := ParseGitHubURL("https://github.com/o/r/releases/download/v1/a%20b.zip?token=abc#frag")
	got, ok, _ := MatchRoute(prefix, info, false)
	if !ok || got != "https://gh.example/https://github.com/o/r/releases/download/v1/a%20b.zip?token=abc#frag" {
		t.Errorf("prefix release: ok=%v got=%q", ok, got)
	}
	if _, ok, _ := MatchRoute(rawNative, info, false); ok {
		t.Errorf("raw-native should not handle releases")
	}
	got, ok, _ = MatchRoute(restricted, info, false)
	if !ok || !strings.HasPrefix(got, "https://rel.example/") {
		t.Errorf("release-only: ok=%v got=%q", ok, got)
	}

	rawInfo, _ := ParseGitHubURL("https://raw.githubusercontent.com/o/r/main/dir/readme.md?plain=1")
	got, ok, reason := MatchRoute(rawNative, rawInfo, false)
	if !ok || got != "https://raw.example/o/r/main/dir/readme.md?plain=1" {
		t.Errorf("raw-native: ok=%v got=%q reason=%q", ok, got, reason)
	}
	got, ok, _ = MatchRoute(prefix, rawInfo, false)
	if !ok || got != "https://gh.example/https://raw.githubusercontent.com/o/r/main/dir/readme.md?plain=1" {
		t.Errorf("prefix raw: ok=%v got=%q", ok, got)
	}

	archiveInfo, _ := ParseGitHubURL("https://github.com/o/r/archive/refs/heads/main.zip")
	if _, ok, _ := MatchRoute(rawNative, archiveInfo, false); ok {
		t.Errorf("raw-native should not handle archives")
	}

	webInfo, _ := ParseGitHubURL("https://github.com/o/r")
	got, ok, _ = MatchRoute(prefix, webInfo, false)
	if !ok || got != "https://gh.example/https://github.com/o/r" {
		t.Errorf("prefix web: ok=%v got=%q", ok, got)
	}

	// Native raw template with a web URL must fail cleanly, not emit a bogus URL.
	badMirror := Mirror{ID: "bad", Routes: []MirrorRoute{{Kinds: []string{KindWeb}, Template: "https://raw.example/{owner}/{repo}/{ref}/{path}"}}}
	if _, ok, reason := MatchRoute(badMirror, webInfo, false); ok || reason == "" {
		t.Errorf("expected missing-field failure, got ok=%v reason=%q", ok, reason)
	}

	// Non-GitHub URLs must never be rewritten unless it is an operator probe.
	other, _ := ParseGitHubURL("https://example.com/a.zip")
	if _, ok, _ := MatchRoute(prefix, other, false); ok {
		t.Errorf("non-GitHub URL was rewritten by a mirror")
	}
	probeOther, _ := parseURL("https://example.com/probe.bin", true)
	if _, ok, _ := MatchRoute(prefix, probeOther, true); !ok {
		t.Errorf("operator probe URL should be rewriteable")
	}
}

func TestMatchRouteRawTemplateEscaping(t *testing.T) {
	m := Mirror{ID: "raw", Routes: []MirrorRoute{{Kinds: []string{KindRaw}, Template: "https://raw.example/{owner}/{repo}/{ref}/{path}"}}}
	info, err := ParseGitHubURL("https://github.com/o/r/raw/main/a%20b/c%23.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, ok, _ := MatchRoute(m, info, false)
	want := "https://raw.example/o/r/main/a%20b/c%23.txt"
	if !ok || got != want {
		t.Errorf("got %q, want %q (ok=%v)", got, want, ok)
	}
}
