package core

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// URLInfo is the normalized description of a target URL used for rewriting.
type URLInfo struct {
	Original   string `json:"original"` // normalized URL without fragment
	Host       string `json:"host"`
	Kind       string `json:"kind"`
	GitHub     bool   `json:"github"`
	DirectOnly bool   `json:"directOnly,omitempty"` // CDN objects and unknown hosts
	Owner      string `json:"owner,omitempty"`
	Repo       string `json:"repo,omitempty"`
	Ref        string `json:"ref,omitempty"`
	Path       string `json:"path,omitempty"` // escaped, slash-separated
	Tag        string `json:"tag,omitempty"`
	File       string `json:"file,omitempty"`
	Query      string `json:"query,omitempty"`
	Fragment   string `json:"fragment,omitempty"` // escaped
	// Sensitive is set when the URL embeds a credential-like query/fragment
	// parameter. Such requests must never be routed through a third-party
	// mirror that is not explicitly AllowSensitive.
	Sensitive bool `json:"sensitive,omitempty"`

	// allowAny is set for operator-supplied probe URLs, which may live on
	// non-GitHub hosts and still be rewritten by {url} mirror templates.
	allowAny bool
}

// FullURL returns Original with its fragment re-attached.
func (u URLInfo) FullURL() string {
	if u.Fragment != "" {
		return u.Original + "#" + u.Fragment
	}
	return u.Original
}

// sensitiveParamKeys lists query/fragment parameter names that commonly carry
// credentials or signatures. A URL containing any of them is treated as a
// sensitive request and only ever routed to AllowSensitive mirrors or direct.
var sensitiveParamKeys = map[string]bool{
	"token": true, "access_token": true, "private_token": true, "id_token": true,
	"auth": true, "authorization": true, "apikey": true, "api_key": true,
	"password": true, "passwd": true, "pwd": true, "secret": true,
	"signature": true, "sig": true, "key": true, "credential": true,
	"session": true, "sessionid": true, "sid": true,
}

// URLHasSensitiveParams reports whether a raw query or escaped fragment string
// contains a parameter whose name looks like a credential/token/signature.
func URLHasSensitiveParams(query, fragment string) bool {
	check := func(raw string) bool {
		if raw == "" {
			return false
		}
		for _, pair := range strings.Split(raw, "&") {
			k := pair
			if i := strings.IndexByte(pair, '='); i >= 0 {
				k = pair[:i]
			}
			k = strings.ToLower(strings.TrimSpace(k))
			if k == "" {
				continue
			}
			if sensitiveParamKeys[k] {
				return true
			}
			// AWS presigned URLs and Google signed URLs.
			if strings.HasPrefix(k, "x-amz-") || strings.HasPrefix(k, "googleaccess") {
				return true
			}
		}
		return false
	}
	return check(query) || check(fragment)
}

var githubHosts = map[string]string{
	"github.com":                            "github.com",
	"www.github.com":                        "github.com",
	"raw.githubusercontent.com":             "raw.githubusercontent.com",
	"codeload.github.com":                   "codeload.github.com",
	"gist.github.com":                       "gist.github.com",
	"gist.githubusercontent.com":            "gist.githubusercontent.com",
	"api.github.com":                        "api.github.com",
	"objects.githubusercontent.com":         "objects.githubusercontent.com",
	"release-assets.githubusercontent.com":  "release-assets.githubusercontent.com",
	"github-releases.githubusercontent.com": "github-releases.githubusercontent.com",
}

// IsGitHubHost reports whether host is one of the GitHub hosts MirrorGate understands.
func IsGitHubHost(host string) bool {
	_, ok := githubHosts[strings.ToLower(strings.TrimSuffix(host, "."))]
	return ok
}

// ParseGitHubURL parses and normalizes a URL without allowing rewrites of
// arbitrary hosts. Non-GitHub URLs are returned as passthrough (DirectOnly).
func ParseGitHubURL(raw string) (URLInfo, error) {
	return parseURL(raw, false)
}

func parseURL(raw string, allowAny bool) (URLInfo, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return URLInfo{}, fmt.Errorf("%w: empty url", ErrInvalidURL)
	}
	// Be forgiving about missing schemes for GitHub URLs.
	if !strings.Contains(s, "://") {
		lower := strings.ToLower(s)
		for h := range githubHosts {
			if strings.HasPrefix(lower, h+"/") || lower == h {
				s = "https://" + s
				break
			}
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return URLInfo{}, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return URLInfo{}, fmt.Errorf("%w: only http and https URLs are supported", ErrInvalidURL)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return URLInfo{}, fmt.Errorf("%w: missing host", ErrInvalidURL)
	}
	if u.User != nil {
		return URLInfo{}, fmt.Errorf("%w: credentials in URLs are not allowed", ErrInvalidURL)
	}

	info := URLInfo{
		Host:     host,
		Kind:     KindOther,
		Query:    u.RawQuery,
		Fragment: u.EscapedFragment(),
	}

	canonical, isGH := githubHosts[host]
	if !isGH {
		u.Fragment = ""
		info.Original = u.String()
		info.DirectOnly = !allowAny
		info.allowAny = allowAny
		return info, nil
	}

	// GitHub hosts are always accessed over HTTPS on the default port.
	if u.Port() != "" && u.Port() != "443" {
		return URLInfo{}, fmt.Errorf("%w: unsupported port %q for GitHub host", ErrInvalidURL, u.Port())
	}
	info.GitHub = true
	info.Host = canonical
	u.Scheme = "https"
	u.Host = canonical
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		u.Path = ""
	}
	info.Original = u.String()

	segs, err := splitPathSegments(u.EscapedPath())
	if err != nil {
		return URLInfo{}, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	info.Query = u.RawQuery
	info.Sensitive = URLHasSensitiveParams(info.Query, info.Fragment)

	switch canonical {
	case "github.com":
		classifyGitHubCom(&info, segs)
	case "raw.githubusercontent.com":
		classifyRawHost(&info, segs)
	case "codeload.github.com":
		info.Kind = KindCodeload
		if len(segs) >= 1 {
			info.Owner = segs[0]
		}
		if len(segs) >= 2 {
			info.Repo = strings.TrimSuffix(segs[1], ".git")
		}
	case "gist.github.com", "gist.githubusercontent.com":
		info.Kind = KindGist
		if len(segs) >= 1 {
			info.Owner = segs[0]
		}
		if len(segs) >= 2 {
			info.Repo = segs[1]
		}
	case "api.github.com":
		info.Kind = KindAPI
	default:
		// objects.githubusercontent.com and friends: CDN URLs are never
		// rewritten through third-party mirrors.
		info.Kind = KindOther
		info.DirectOnly = true
	}
	return info, nil
}

func classifyGitHubCom(info *URLInfo, segs []string) {
	info.Kind = KindWeb
	if len(segs) == 0 {
		return
	}
	info.Owner = segs[0]
	if len(segs) >= 2 {
		info.Repo = strings.TrimSuffix(segs[1], ".git")
		// A ".git" repository suffix marks clone URLs even without a sub-path.
		if strings.HasSuffix(segs[1], ".git") {
			info.Kind = KindGit
			return
		}
	}
	if len(segs) < 3 {
		return
	}
	third := segs[2]

	// Git smart-HTTP endpoints.
	if third == "info" && len(segs) >= 4 && segs[3] == "refs" {
		info.Kind = KindGit
		return
	}
	if third == "git-upload-pack" || third == "git-receive-pack" {
		info.Kind = KindGit
		return
	}

	switch third {
	case "releases":
		if len(segs) >= 5 && segs[3] == "download" {
			info.Kind = KindRelease
			info.Tag = strings.Join(segs[4:len(segs)-1], "/")
			info.File = segs[len(segs)-1]
			info.Path = escapeJoin(segs[4:])
			return
		}
		if len(segs) >= 6 && segs[3] == "latest" && segs[4] == "download" {
			info.Kind = KindRelease
			info.Tag = "latest"
			info.File = segs[len(segs)-1]
			info.Path = escapeJoin(segs[5:])
			return
		}
	case "archive":
		info.Kind = KindArchive
		info.Path = escapeJoin(segs[3:])
		return
	case "tarball", "zipball":
		info.Kind = KindArchive
		if len(segs) >= 4 {
			info.Ref = segs[3]
			info.Path = escapeJoin(segs[4:])
		}
		return
	case "raw":
		if len(segs) >= 5 {
			info.Kind = KindRaw
			info.Ref = segs[3]
			info.Path = escapeJoin(segs[4:])
			return
		}
	}
}

func classifyRawHost(info *URLInfo, segs []string) {
	info.Kind = KindWeb
	if len(segs) == 0 {
		return
	}
	info.Owner = segs[0]
	if len(segs) >= 2 {
		info.Repo = segs[1]
	}
	if len(segs) >= 3 {
		info.Kind = KindRaw
		info.Ref = segs[2]
		info.Path = escapeJoin(segs[3:])
	}
}

// splitPathSegments splits an escaped URL path into decoded segments.
func splitPathSegments(escaped string) ([]string, error) {
	trimmed := strings.Trim(escaped, "/")
	if trimmed == "" {
		return nil, nil
	}
	raw := strings.Split(trimmed, "/")
	out := make([]string, len(raw))
	for i, s := range raw {
		dec, err := url.PathUnescape(s)
		if err != nil {
			return nil, fmt.Errorf("invalid path escape: %w", err)
		}
		// Reject dot segments (also when percent-encoded) exactly like the /gh/
		// gateway does, so Route/CLI and the gateway agree and a literal ".."
		// is never forwarded to a mirror where it could normalize elsewhere.
		if dec == "." || dec == ".." {
			return nil, fmt.Errorf("dot segment %q is not allowed in a GitHub path", dec)
		}
		out[i] = dec
	}
	return out, nil
}

func escapeJoin(segs []string) string {
	if len(segs) == 0 {
		return ""
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// KnownKinds lists every URL kind accepted in mirror routes.
var KnownKinds = []string{KindRelease, KindArchive, KindRaw, KindGit, KindWeb, KindGist, KindCodeload, KindAPI, KindOther}

func isValidKind(k string) bool {
	for _, x := range KnownKinds {
		if k == x {
			return true
		}
	}
	return false
}

var templatePlaceholderRe = regexp.MustCompile(`\{([^{}]*)\}`)

var knownPlaceholders = map[string]bool{
	"url": true, "owner": true, "repo": true, "ref": true, "path": true,
	"tag": true, "file": true, "query": true, "scheme": true, "host": true,
}

// ValidateTemplate checks a mirror URL template for syntax, allowed
// placeholders, absolute http(s) scheme, and the presence of a usable target.
func ValidateTemplate(tpl string, allowInsecure bool) error {
	tpl = strings.TrimSpace(tpl)
	if tpl == "" {
		return fmt.Errorf("empty template")
	}
	if strings.IndexFunc(tpl, unicode.IsSpace) >= 0 {
		return fmt.Errorf("template must not contain whitespace")
	}
	placeholders := templatePlaceholderRe.FindAllStringSubmatch(tpl, -1)
	hasURL, hasOwner, hasRepo := false, false, false
	for _, m := range placeholders {
		name := m[1]
		if !knownPlaceholders[name] {
			return fmt.Errorf("unknown placeholder {%s}", name)
		}
		switch name {
		case "url":
			hasURL = true
		case "owner":
			hasOwner = true
		case "repo":
			hasRepo = true
		}
	}
	if !hasURL && !(hasOwner && hasRepo) {
		return fmt.Errorf("template must contain {url} or both {owner} and {repo}")
	}
	rest := templatePlaceholderRe.ReplaceAllString(tpl, "x")
	if strings.ContainsAny(rest, "{}") {
		return fmt.Errorf("unbalanced braces in template")
	}
	// Validate the static prefix scheme.
	lower := strings.ToLower(tpl)
	switch {
	case strings.HasPrefix(lower, "https://"):
	case strings.HasPrefix(lower, "http://"):
		if !allowInsecure {
			return fmt.Errorf("plain http:// templates require allowInsecure")
		}
	default:
		return fmt.Errorf("template must start with https://")
	}
	sample := tpl
	for name := range knownPlaceholders {
		val := "x"
		switch name {
		case "url":
			val = "https://github.com/octocat/Hello-World/raw/master/README"
		case "host":
			val = "github.com"
		case "scheme":
			val = "https"
		case "query":
			val = "a=1"
		case "path":
			val = "README.md"
		}
		sample = strings.ReplaceAll(sample, "{"+name+"}", val)
	}
	u, err := url.Parse(sample)
	if err != nil || u.Host == "" {
		return fmt.Errorf("template does not produce a valid absolute URL")
	}
	if u.User != nil {
		return fmt.Errorf("template must not contain credentials")
	}
	if u.Scheme != "https" && !(allowInsecure && u.Scheme == "http") {
		return fmt.Errorf("template must use https://")
	}
	return nil
}

// MatchRoute returns the first route of m that can serve info and renders its
// target URL. ok is false when the mirror does not support this URL.
func MatchRoute(m Mirror, info URLInfo, forProbe bool) (target string, ok bool, reason string) {
	if info.DirectOnly {
		return "", false, "URL is fetched directly (CDN/object or non-GitHub host)"
	}
	lastReason := "mirror has no route for kind " + info.Kind
	for _, route := range m.Routes {
		kindOK := routeKindsMatch(route.Kinds, info.Kind)
		if !kindOK && forProbe && info.allowAny && strings.Contains(route.Template, "{url}") {
			kindOK = true
		}
		if !kindOK {
			continue
		}
		out, err := renderTemplate(route.Template, info)
		if err != nil {
			lastReason = err.Error()
			continue
		}
		return out, true, ""
	}
	return "", false, lastReason
}

func routeKindsMatch(kinds []string, kind string) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, k := range kinds {
		if k == "*" || k == "all" || k == kind {
			return true
		}
	}
	return false
}

func renderTemplate(tpl string, info URLInfo) (string, error) {
	usesURL := strings.Contains(tpl, "{url}")
	hasQueryPH := strings.Contains(tpl, "{query}")
	values := map[string]string{
		"url":    info.Original,
		"owner":  info.Owner,
		"repo":   info.Repo,
		"ref":    info.Ref,
		"path":   info.Path,
		"tag":    info.Tag,
		"file":   info.File,
		"query":  info.Query,
		"scheme": "https",
		"host":   info.Host,
	}
	// Placeholders that are required for this template must be non-empty.
	needed := map[string]bool{}
	for _, m := range templatePlaceholderRe.FindAllStringSubmatch(tpl, -1) {
		needed[m[1]] = true
	}
	rawFields := map[string]bool{"owner": true, "repo": true, "ref": true, "tag": true, "file": true}
	for name := range needed {
		if rawFields[name] && values[name] == "" {
			return "", fmt.Errorf("URL has no {%s} component for this mirror template", name)
		}
	}
	out := templatePlaceholderRe.ReplaceAllStringFunc(tpl, func(match string) string {
		name := match[1 : len(match)-1]
		v := values[name]
		if rawFields[name] || name == "query" {
			return url.PathEscape(v)
		}
		return v
	})
	if usesURL {
		// Original already contains the query string.
		if info.Query != "" && !strings.Contains(info.Original, "?") {
			out += "?" + info.Query
		}
	} else if info.Query != "" && !hasQueryPH {
		if strings.Contains(out, "?") {
			out += "&" + info.Query
		} else {
			out += "?" + info.Query
		}
	}
	if info.Fragment != "" {
		out += "#" + info.Fragment
	}
	u, err := url.Parse(out)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("template produced an invalid URL")
	}
	return out, nil
}

// DirectTarget returns the direct URL for info (official GitHub or passthrough).
func DirectTarget(info URLInfo) string {
	return info.FullURL()
}
