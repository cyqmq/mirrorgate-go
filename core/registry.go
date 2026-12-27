package core

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

//go:embed catalog/mirrors.json
var catalogFS embed.FS

type builtinCatalog struct {
	Version   int      `json:"version"`
	UpdatedAt string   `json:"updatedAt"`
	Note      string   `json:"note,omitempty"`
	Mirrors   []Mirror `json:"mirrors"`
}

var (
	builtinOnce    sync.Once
	builtinData    builtinCatalog
	builtinLoadErr error
)

// CatalogInfo returns the embedded catalog version and update date.
func CatalogInfo() (version int, updatedAt string) {
	loadBuiltin()
	return builtinData.Version, builtinData.UpdatedAt
}

func loadBuiltin() {
	builtinOnce.Do(func() {
		raw, err := catalogFS.ReadFile("catalog/mirrors.json")
		if err != nil {
			builtinLoadErr = err
			return
		}
		if err := json.Unmarshal(raw, &builtinData); err != nil {
			builtinLoadErr = fmt.Errorf("parse embedded catalog: %w", err)
		}
	})
}

// BuiltinMirrors returns copies of the embedded mirror definitions.
func BuiltinMirrors() ([]Mirror, error) {
	loadBuiltin()
	if builtinLoadErr != nil {
		return nil, builtinLoadErr
	}
	return cloneMirrors(builtinData.Mirrors), nil
}

// DefaultMirrorKinds are the kinds supported by a generic prefix mirror.
// api was added in Phase 1: generic mirrors may proxy api.github.com too;
// mirrors that cannot are filtered out by the caps.api pool filter, and
// sensitive api requests (Authorization header) still only use AllowSensitive
// mirrors or direct.
func DefaultMirrorKinds() []string {
	return []string{KindRelease, KindArchive, KindRaw, KindGit, KindWeb, KindGist, KindCodeload, KindAPI}
}

// capForKind returns the capability a URL kind requires, or "" when the kind
// needs no capability beyond the route itself.
func capForKind(kind string) string {
	switch kind {
	case KindRaw, KindGist:
		return "raw"
	case KindRelease, KindArchive, KindCodeload:
		return "downloads"
	case KindGit:
		return "clone"
	case KindAPI:
		return "api"
	case KindWeb:
		return "browse"
	}
	return ""
}

func capsHas(c Caps, name string) bool {
	switch name {
	case "raw":
		return c.Raw
	case "downloads":
		return c.Downloads
	case "clone":
		return c.Clone
	case "api":
		return c.API
	case "browse":
		return c.Browse
	}
	return false
}

func capsFromKind(c *Caps, kind string) {
	switch kind {
	case KindRaw, KindGist:
		c.Raw = true
	case KindRelease, KindArchive, KindCodeload:
		c.Downloads = true
	case KindGit:
		c.Clone = true
	case KindAPI:
		c.API = true
	case KindWeb:
		c.Browse = true
	}
}

// kindsForCaps expands an explicit capability set into its implied URL kinds.
func kindsForCaps(c Caps) []string {
	var out []string
	if c.Raw {
		out = append(out, KindRaw, KindGist)
	}
	if c.Downloads {
		out = append(out, KindRelease, KindArchive, KindCodeload)
	}
	if c.Clone {
		out = append(out, KindGit)
	}
	if c.Browse {
		out = append(out, KindWeb)
	}
	if c.API {
		out = append(out, KindAPI)
	}
	if len(out) == 0 {
		return DefaultMirrorKinds()
	}
	return out
}

// maxMirrors bounds registry growth when importing untrusted lists.
const maxMirrors = 200

var mirrorIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Registry is a concurrency-safe collection of mirror definitions.
type Registry struct {
	mu            sync.RWMutex
	mirrors       []Mirror
	index         map[string]int
	allowInsecure bool
}

// NewRegistry builds a registry from the built-in catalog and overrides.
// Overrides replace entries with the same ID and append new ones.
func NewRegistry(allowInsecure, disableBuiltin bool, overrides []Mirror) (*Registry, error) {
	r := &Registry{index: map[string]int{}, allowInsecure: allowInsecure}
	var base []Mirror
	if !disableBuiltin {
		b, err := BuiltinMirrors()
		if err != nil {
			return nil, err
		}
		base = b
	}
	for _, m := range base {
		nm, err := NormalizeMirror(m, allowInsecure)
		if err != nil {
			return nil, fmt.Errorf("builtin mirror %q: %w", m.ID, err)
		}
		if err := r.appendLocked(nm, true); err != nil {
			return nil, err
		}
	}
	for i, m := range overrides {
		nm, err := NormalizeMirror(m, allowInsecure)
		if err != nil {
			return nil, fmt.Errorf("config mirror #%d (%q): %w", i, m.ID, err)
		}
		if idx, ok := r.index[nm.ID]; ok {
			r.mirrors[idx] = nm
		} else {
			if err := r.appendLocked(nm, false); err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func (r *Registry) appendLocked(m Mirror, builtin bool) error {
	if len(r.mirrors) >= maxMirrors {
		return fmt.Errorf("%w: registry limit of %d mirrors reached", ErrInvalidConfig, maxMirrors)
	}
	_ = builtin
	r.index[m.ID] = len(r.mirrors)
	r.mirrors = append(r.mirrors, m)
	return nil
}

// NormalizeMirror validates and canonicalizes a mirror definition.
func NormalizeMirror(m Mirror, allowInsecure bool) (Mirror, error) {
	out := m
	out.ID = strings.ToLower(strings.TrimSpace(m.ID))
	if out.ID == DirectID {
		return out, fmt.Errorf("%w: id %q is reserved", ErrInvalidMirror, DirectID)
	}
	if !mirrorIDRe.MatchString(out.ID) {
		return out, fmt.Errorf("%w: id must match [a-z0-9][a-z0-9._-]{0,63}", ErrInvalidMirror)
	}
	out.Name = strings.TrimSpace(m.Name)
	if out.Name == "" {
		out.Name = out.ID
	}
	out.Homepage = strings.TrimSpace(m.Homepage)
	if out.Homepage != "" {
		u, err := url.Parse(out.Homepage)
		if err != nil || u.Host == "" || (u.Scheme != "https" && !(allowInsecure && u.Scheme == "http")) {
			return out, fmt.Errorf("%w: homepage must be an absolute https URL", ErrInvalidMirror)
		}
	}
	if out.Weight == 0 {
		out.Weight = 1
	}
	if !(out.Weight >= 0.01 && out.Weight <= 100) {
		return out, fmt.Errorf("%w: weight must be within [0.01, 100]", ErrInvalidMirror)
	}
	if len(m.Routes) == 0 {
		return out, fmt.Errorf("%w: at least one route is required", ErrInvalidMirror)
	}
	if len(m.Routes) > 32 {
		return out, fmt.Errorf("%w: too many routes", ErrInvalidMirror)
	}
	// Capabilities: declared on the mirror and/or individual routes. When none
	// are given they are derived from the declared kinds (legacy catalogs keep
	// working unchanged). When caps ARE declared, every route kind must be
	// backed by its capability (e.g. kinds contain "api" => caps.api).
	declared := m.Caps
	for _, rt := range m.Routes {
		declared = declared.Or(rt.Caps)
	}
	out.Routes = make([]MirrorRoute, 0, len(m.Routes))
	for i, rt := range m.Routes {
		tpl := strings.TrimSpace(rt.Template)
		if err := ValidateTemplate(tpl, allowInsecure); err != nil {
			return out, fmt.Errorf("%w: route #%d: %v", ErrInvalidMirror, i, err)
		}
		var kinds []string
		if len(rt.Kinds) == 0 && !declared.IsZero() {
			// A caps-only route takes exactly the kinds its caps imply.
			routeCaps := rt.Caps
			if routeCaps.IsZero() {
				routeCaps = m.Caps
			}
			if routeCaps.IsZero() {
				routeCaps = declared
			}
			kinds = kindsForCaps(routeCaps)
		} else {
			var err error
			kinds, err = normalizeKinds(rt.Kinds)
			if err != nil {
				return out, fmt.Errorf("%w: route #%d: %v", ErrInvalidMirror, i, err)
			}
		}
		out.Routes = append(out.Routes, MirrorRoute{Kinds: kinds, Template: tpl, Caps: rt.Caps})
	}
	if declared.IsZero() {
		var derived Caps
		for _, rt := range out.Routes {
			for _, k := range rt.Kinds {
				capsFromKind(&derived, k)
			}
		}
		out.Caps = derived
	} else {
		for i, rt := range out.Routes {
			for _, k := range rt.Kinds {
				if name := capForKind(k); name != "" && !capsHas(declared, name) {
					return out, fmt.Errorf("%w: route #%d kind %q requires caps.%s", ErrInvalidMirror, i, k, name)
				}
			}
		}
		out.Caps = declared
	}
	out.Tags = normalizeTags(m.Tags)
	return out, nil
}

func normalizeKinds(kinds []string) ([]string, error) {
	if len(kinds) == 0 {
		return DefaultMirrorKinds(), nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range kinds {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "*" || k == "all" {
			return append([]string(nil), KnownKinds...), nil
		}
		if !isValidKind(k) {
			return nil, fmt.Errorf("unknown kind %q", raw)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return DefaultMirrorKinds(), nil
	}
	return out, nil
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// List returns copies of every mirror in registration order.
func (r *Registry) List() []Mirror {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneMirrors(r.mirrors)
}

// Enabled returns copies of every enabled mirror.
func (r *Registry) Enabled() []Mirror {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Mirror
	for _, m := range r.mirrors {
		if !m.Disabled {
			out = append(out, cloneMirror(m))
		}
	}
	return out
}

// Get returns a copy of the mirror with the given ID.
func (r *Registry) Get(id string) (Mirror, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	idx, ok := r.index[strings.ToLower(strings.TrimSpace(id))]
	if !ok {
		return Mirror{}, false
	}
	return cloneMirror(r.mirrors[idx]), true
}

// Count returns the number of registered mirrors (excluding the direct virtual mirror).
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.mirrors)
}

func cloneMirror(m Mirror) Mirror {
	out := m
	if m.Tags != nil {
		out.Tags = append([]string(nil), m.Tags...)
	}
	if m.Routes != nil {
		out.Routes = make([]MirrorRoute, len(m.Routes))
		for i, rt := range m.Routes {
			out.Routes[i] = MirrorRoute{Kinds: append([]string(nil), rt.Kinds...), Template: rt.Template, Caps: rt.Caps}
		}
	}
	return out
}

func cloneMirrors(in []Mirror) []Mirror {
	out := make([]Mirror, len(in))
	for i, m := range in {
		out[i] = cloneMirror(m)
	}
	return out
}

// Import parses a mirror list spec ("text", "json" or "auto"), validates each
// entry, and adds mirrors whose IDs are not already registered. Existing IDs
// are skipped rather than overwritten, so built-in, curated entries stay stable.
func (r *Registry) Import(spec []byte, format string) (ImportResult, error) {
	res := ImportResult{Added: []string{}, Skipped: []string{}, Invalid: []ImportIssue{}}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "auto"
	}
	if format != "auto" && format != "text" && format != "json" {
		return res, fmt.Errorf("%w: format must be auto, text or json", ErrInvalidConfig)
	}
	if len(spec) == 0 {
		return res, fmt.Errorf("%w: empty import spec", ErrInvalidConfig)
	}
	if len(spec) > 2*1024*1024 {
		return res, fmt.Errorf("%w: import spec exceeds 2 MiB", ErrInvalidConfig)
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(spec), "\ufeff"))
	if format == "auto" {
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			format = "json"
		} else {
			format = "text"
		}
	}

	type entry struct {
		index int
		text  string
		m     Mirror
		id    string
		raw   bool
	}
	clean := []byte(trimmed)
	var entries []entry
	if format == "json" {
		var raws []json.RawMessage
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal(clean, &raws); err != nil {
				return res, fmt.Errorf("%w: invalid JSON mirror list: %v", ErrInvalidMirror, err)
			}
		} else {
			var cat struct {
				Mirrors []json.RawMessage `json:"mirrors"`
			}
			if err := json.Unmarshal(clean, &cat); err != nil {
				return res, fmt.Errorf("%w: invalid JSON mirror catalog: %v", ErrInvalidMirror, err)
			}
			if cat.Mirrors == nil {
				return res, fmt.Errorf("%w: JSON object must contain a mirrors array", ErrInvalidMirror)
			}
			raws = cat.Mirrors
		}
		for i, raw := range raws {
			e := entry{index: i, text: truncateForIssue(string(raw)), raw: true}
			if err := json.Unmarshal(raw, &e.m); err != nil {
				res.Invalid = append(res.Invalid, ImportIssue{Index: i, Entry: e.text, Reason: "invalid JSON: " + err.Error()})
				continue
			}
			entries = append(entries, e)
		}
	} else {
		lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
		for i, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			m, id, err := parseTextMirrorLine(line)
			if err != nil {
				res.Invalid = append(res.Invalid, ImportIssue{Index: i, Entry: truncateForIssue(line), Reason: err.Error()})
				continue
			}
			entries = append(entries, entry{index: i, text: line, m: m, id: id})
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range entries {
		m := e.m
		if m.ID == "" && e.id != "" {
			m.ID = e.id
		}
		nm, err := NormalizeMirror(m, r.allowInsecure)
		if err != nil {
			res.Invalid = append(res.Invalid, ImportIssue{Index: e.index, Entry: e.text, Reason: err.Error()})
			continue
		}
		if _, exists := r.index[nm.ID]; exists {
			res.Skipped = append(res.Skipped, nm.ID)
			continue
		}
		if len(r.mirrors) >= maxMirrors {
			res.Invalid = append(res.Invalid, ImportIssue{Index: e.index, Entry: e.text, Reason: fmt.Sprintf("registry limit of %d mirrors reached", maxMirrors)})
			continue
		}
		r.index[nm.ID] = len(r.mirrors)
		r.mirrors = append(r.mirrors, nm)
		res.Added = append(res.Added, nm.ID)
	}
	res.Total = len(r.mirrors)
	return res, nil
}

func parseTextMirrorLine(line string) (Mirror, string, error) {
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	var id, kindsPart, tpl string
	switch len(parts) {
	case 1:
		tpl = parts[0]
	case 2:
		if isHTTPURLStart(parts[1]) {
			id, tpl = parts[0], parts[1]
		} else {
			kindsPart, tpl = parts[0], parts[1]
		}
	case 3:
		id, kindsPart, tpl = parts[0], parts[1], parts[2]
	default:
		return Mirror{}, "", fmt.Errorf("expected [id|][kinds|]template")
	}
	if tpl == "" || !isHTTPURLStart(tpl) {
		return Mirror{}, "", fmt.Errorf("template must start with http:// or https://")
	}
	if !strings.Contains(tpl, "{") {
		// Bare prefix: normalize to base/ + {url}.
		if !strings.HasSuffix(tpl, "/") {
			tpl += "/"
		}
		tpl += "{url}"
	}
	if id == "" {
		id = deriveMirrorID(tpl)
	}
	if id == "" {
		return Mirror{}, "", fmt.Errorf("cannot derive a mirror id from template; use id|template")
	}
	var kinds []string
	if kindsPart != "" {
		for _, k := range strings.Split(kindsPart, ",") {
			if k = strings.TrimSpace(strings.ToLower(k)); k != "" {
				kinds = append(kinds, k)
			}
		}
	}
	m := Mirror{ID: id, Routes: []MirrorRoute{{Kinds: kinds, Template: tpl}}}
	if m.ID == DirectID {
		m.ID = "m-direct"
	}
	return m, "", nil
}

func isHTTPURLStart(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")
}

func deriveMirrorID(tpl string) string {
	sample := tpl
	for _, ph := range []string{"{url}", "{owner}", "{repo}", "{ref}", "{path}", "{tag}", "{file}", "{query}", "{host}", "{scheme}"} {
		sample = strings.ReplaceAll(sample, ph, "x")
	}
	u, err := url.Parse(sample)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	var b strings.Builder
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	id := strings.Trim(b.String(), "-._")
	if len(id) > 60 {
		id = id[:60]
	}
	return id
}

func truncateForIssue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

// sortMirrorsStatic sorts by priority desc, weight desc, non-direct first, then ID.
func sortMirrorsStatic(cands []*Candidate) {
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.priority != b.priority {
			return a.priority > b.priority
		}
		if a.weight != b.weight {
			return a.weight > b.weight
		}
		if a.Direct != b.Direct {
			return !a.Direct
		}
		return a.MirrorID < b.MirrorID
	})
}
