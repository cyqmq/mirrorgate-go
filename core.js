/*
 * MirrorGate routing core (browser + Node).
 *
 * Pure URL parsing, mirror URL rendering and candidate scoring. It mirrors the
 * behaviour of core/url.go and core/routing.go closely enough that a link built
 * here is the same link the Go engine and the edge Worker would build.
 */
(function (root, factory) {
  const api = factory();
  if (typeof module === "object" && module.exports) module.exports = api;
  root.MirrorGateCore = api;
})(typeof globalThis !== "undefined" ? globalThis : this, function () {
  "use strict";

  const DIRECT_ID = "direct";
  const LOCAL_BACKOFF_MS = 10 * 60 * 1000;

  const GITHUB_HOSTS = {
    "github.com": "github.com",
    "www.github.com": "github.com",
    "raw.githubusercontent.com": "raw.githubusercontent.com",
    "codeload.github.com": "codeload.github.com",
    "gist.github.com": "gist.github.com",
    "gist.githubusercontent.com": "gist.githubusercontent.com",
    "api.github.com": "api.github.com",
    "objects.githubusercontent.com": "objects.githubusercontent.com",
    "release-assets.githubusercontent.com": "release-assets.githubusercontent.com",
    "github-releases.githubusercontent.com": "github-releases.githubusercontent.com",
  };

  const CDN_ONLY_HOSTS = new Set([
    "objects.githubusercontent.com",
    "release-assets.githubusercontent.com",
    "github-releases.githubusercontent.com",
  ]);

  const KIND_LABELS = {
    release: "Release 附件",
    archive: "源码归档",
    raw: "原始文件",
    git: "Git 仓库",
    web: "仓库/网页",
    gist: "Gist",
    codeload: "Codeload 归档",
    api: "API",
    other: "其他链接",
  };

  const STATUS_LABELS = {
    ok: "可用",
    degraded: "时好时坏",
    unverified: "盲测可达",
    throttled: "暂时限流",
    failed: "不可用",
    unknown: "未探测",
    unprobed: "未探测",
  };

  const STYLE_LABELS = {
    url: "URL 前缀",
    host: "路径前缀",
    template: "原生模板",
  };

  const STRATEGIES = {
    auto: { label: "自动", hint: "下载类重速度，其余重延迟" },
    balanced: { label: "均衡", hint: "延迟、速度与稳定性折中" },
    latency: { label: "低延迟", hint: "优先响应快的镜像" },
    speed: { label: "高速度", hint: "优先下载速度快的镜像" },
    reliability: { label: "稳定优先", hint: "优先历史可用率高的镜像" },
  };

  const WEIGHTS = {
    balanced: { lat: 0.37, speed: 0.42, rel: 0.21 },
    latency: { lat: 0.68, speed: 0.11, rel: 0.21 },
    speed: { lat: 0.16, speed: 0.63, rel: 0.21 },
    reliability: { lat: 0.16, speed: 0.16, rel: 0.68 },
  };

  // Size-aware weighting: a large download is dominated by throughput, while a
  // tiny file is dominated by latency (a high-throughput mirror is useless for
  // a 100 KB raw file if it stalls on TTFB). Bands are deliberately coarse;
  // callers pass a known size (e.g. Content-Length from a HEAD/Range probe).
  // Unknown sizes (0/undefined/NaN) keep the strategy weights unchanged.
  const SIZE_BANDS = [
    { max: 256 * 1024, speedScale: 0.25, name: "tiny" },
    { max: 1024 * 1024, speedScale: 0.6, name: "small" },
    { max: 8 * 1024 * 1024, speedScale: 1, name: "medium" },
    { max: Infinity, speedScale: 1.5, name: "large" },
  ];

  function sizeBand(sizeBytes) {
    const n = Number(sizeBytes);
    if (!isFinite(n) || n <= 0) return null;
    for (let i = 0; i < SIZE_BANDS.length; i++) {
      if (n < SIZE_BANDS[i].max) return SIZE_BANDS[i];
    }
    return SIZE_BANDS[SIZE_BANDS.length - 1];
  }

  function sizeAdjustedWeights(strategy, sizeBytes) {
    const base = WEIGHTS[strategy] || WEIGHTS.balanced;
    const band = sizeBand(sizeBytes);
    if (!band || band.speedScale === 1) return base;
    const speed = base.speed * band.speedScale;
    const restBase = base.lat + base.rel;
    const scale = restBase > 0 ? (1 - speed) / restBase : 1;
    return { lat: base.lat * scale, speed: speed, rel: (base.rel || 0) * scale };
  }

  const TEMPLATE_RE = /\{([^{}]*)\}/g;
  const KNOWN_PLACEHOLDERS = new Set([
    "url", "owner", "repo", "ref", "path", "tag", "file", "query", "scheme", "host",
  ]);
  const RAW_FIELDS = new Set(["owner", "repo", "ref", "tag", "file"]);

  function isGitHubHost(host) {
    return Object.prototype.hasOwnProperty.call(GITHUB_HOSTS, String(host || "").toLowerCase().replace(/\.$/, ""));
  }

  function escapeSegment(seg) {
    return goPathEscape(seg);
  }

  function escapeJoin(segs) {
    return segs.map(escapeSegment).join("/");
  }

  function stripTrailingSlashes(p) {
    return p.replace(/\/+$/, "");
  }

  function classifyGitHubCom(info, segs) {
    info.kind = "web";
    if (segs.length === 0) return;
    info.owner = segs[0];
    if (segs.length >= 2) {
      const repoRaw = segs[1];
      const dotGit = repoRaw.endsWith(".git");
      info.repo = dotGit ? repoRaw.slice(0, -4) : repoRaw;
      if (dotGit) {
        info.kind = "git";
        return;
      }
    }
    if (segs.length < 3) return;
    const third = segs[2];

    if (third === "info" && segs.length >= 4 && segs[3] === "refs") {
      info.kind = "git";
      return;
    }
    if (third === "git-upload-pack" || third === "git-receive-pack") {
      info.kind = "git";
      return;
    }

    if (third === "releases") {
      if (segs.length >= 5 && segs[3] === "download") {
        info.kind = "release";
        info.tag = segs.slice(4, segs.length - 1).join("/");
        info.file = segs[segs.length - 1];
        info.path = escapeJoin(segs.slice(4));
        return;
      }
      if (segs.length >= 6 && segs[3] === "latest" && segs[4] === "download") {
        info.kind = "release";
        info.tag = "latest";
        info.file = segs[segs.length - 1];
        info.path = escapeJoin(segs.slice(5));
        return;
      }
    } else if (third === "archive") {
      info.kind = "archive";
      info.path = escapeJoin(segs.slice(3));
      return;
    } else if (third === "tarball" || third === "zipball") {
      info.kind = "archive";
      if (segs.length >= 4) {
        info.ref = segs[3];
        info.path = escapeJoin(segs.slice(4));
      }
      return;
    } else if (third === "raw") {
      if (segs.length >= 5) {
        info.kind = "raw";
        info.ref = segs[3];
        info.path = escapeJoin(segs.slice(4));
        return;
      }
    }
  }

  function classifyRawHost(info, segs) {
    info.kind = "web";
    if (segs.length === 0) return;
    info.owner = segs[0];
    if (segs.length >= 2) info.repo = segs[1];
    if (segs.length >= 3) {
      info.kind = "raw";
      info.ref = segs[2];
      info.path = escapeJoin(segs.slice(3));
    }
  }

  function directInfo(raw, u, host, error) {
    if (error) {
      return { ok: false, error: error };
    }
    let href = u.href;
    // Fragments are kept for direct links but never sent to a server.
    const hashAt = href.indexOf("#");
    const fragment = hashAt >= 0 ? href.slice(hashAt + 1) : "";
    const withoutHash = hashAt >= 0 ? href.slice(0, hashAt) : href;
    const original = withoutHash;
    return {
      ok: true,
      info: {
        kind: "other",
        host: host,
        github: false,
        directOnly: true,
        original: original,
        full: fragment ? original + "#" + fragment : original,
        fragment: fragment,
        query: u.search ? u.search.slice(1) : "",
        escapedPath: stripTrailingSlashes(u.pathname),
        pathname: stripTrailingSlashes(u.pathname),
        owner: "", repo: "", ref: "", path: "", tag: "", file: "",
      },
    };
  }

  /**
   * Parse user input into a normalized GitHub URL description.
   * Returns {ok:true, info} or {ok:false, error}.
   */
  function parseGitHubInput(raw) {
    let s = String(raw == null ? "" : raw).trim();
    if (!s) return { ok: false, error: "请先粘贴一个 GitHub 链接。" };
    if (s.length > 2048) return { ok: false, error: "链接过长（最多 2048 个字符）。" };

    if (!s.includes("://")) {
      const lower = s.toLowerCase();
      const bare = Object.keys(GITHUB_HOSTS).find(
        (h) => lower === h || lower.startsWith(h + "/") || lower.startsWith(h + "?") || lower.startsWith(h + "#")
      );
      if (!bare) {
        return { ok: false, error: "无法识别这个链接。请粘贴完整的 GitHub URL，例如 https://github.com/owner/repo/releases/download/v1/app.zip。" };
      }
      s = "https://" + s;
    }

    // WHATWG URL drops default ports (http://host:80 -> host), but Go's parser
    // rejects any explicit port other than 443 for GitHub hosts. Detect the
    // explicit port from the raw authority so both sides agree.
    const authority = /^[a-z][a-z0-9+.-]*:\/\/([^/?#]*)/i.exec(s);
    if (authority) {
      const hostport = authority[1].replace(/^.*@/, "");
      const pm = /^(\[[^\]]+\]|[^:]+):(\d*)$/.exec(hostport);
      if (pm) {
        const rawHost = pm[1].toLowerCase().replace(/\.$/, "");
        if (GITHUB_HOSTS[rawHost] && (pm[2] === "" || pm[2] === "80")) {
          return { ok: false, error: pm[2] === "80" ? "GitHub 链接不支持 80 端口，请移除端口或改用 HTTPS。" : "链接格式无效，请检查后重试。" };
        }
      }
    }

    let u;
    try {
      u = new URL(s);
    } catch (e) {
      return { ok: false, error: "链接格式无效，请检查后重试。" };
    }
    const scheme = u.protocol.toLowerCase();
    if (scheme !== "http:" && scheme !== "https:") {
      return { ok: false, error: "仅支持 http/https 链接。" };
    }
    const host = u.hostname.toLowerCase().replace(/\.$/, "");
    if (!host) return { ok: false, error: "链接缺少主机名。" };
    if (u.username || u.password) {
      return { ok: false, error: "链接中包含用户名或凭据，出于安全考虑已拒绝。请移除凭据后再试。" };
    }
    if (!GITHUB_HOSTS[host]) {
      return directInfo(raw, u, host);
    }
    const canonical = GITHUB_HOSTS[host];
    if (u.port && u.port !== "443" && u.port !== "80") {
      return { ok: false, error: "GitHub 链接使用了不支持的端口。" };
    }
    if (u.port === "80") {
      return { ok: false, error: "GitHub 链接必须使用 HTTPS。" };
    }

    if (CDN_ONLY_HOSTS.has(canonical)) {
      return {
        ok: true,
        info: {
          kind: "other", host: canonical, github: true, directOnly: true,
          original: "https://" + canonical + stripTrailingSlashes(u.pathname) + u.search,
          full: "https://" + canonical + stripTrailingSlashes(u.pathname) + u.search,
          fragment: "", query: u.search ? u.search.slice(1) : "",
          escapedPath: stripTrailingSlashes(u.pathname),
          pathname: stripTrailingSlashes(u.pathname),
          owner: "", repo: "", ref: "", path: "", tag: "", file: "",
          directReason: "cdn",
        },
      };
    }

    const pathNoSlash = stripTrailingSlashes(u.pathname);
    let decodedSegs;
    try {
      decodedSegs = pathNoSlash.split("/").filter(Boolean).map((seg) => decodeURIComponent(seg));
    } catch (e) {
      return { ok: false, error: "链接路径包含无效的百分号转义。" };
    }
    if (decodedSegs.some((seg) => seg === "." || seg === "..")) {
      return { ok: false, error: "链接路径不能包含 . 或 .. 路径段。" };
    }

    // Re-encode path segments for classification fields so they are
    // deterministic, but keep the URL's original escaping in `original` just
    // like Go's url.URL.String() does (%2B stays %2B, sub-delims stay bare).
    const canonicalPath = pathNoSlash
      ? "/" + decodedSegs.map(goPathEscape).join("/")
      : "";
    const origPath = stripTrailingSlashes(u.pathname);

    const fragment = u.hash ? u.hash.slice(1) : "";
    const query = u.search ? u.search.slice(1) : "";
    const original = "https://" + canonical + origPath + (query ? "?" + query : "");

    const info = {
      kind: "other",
      host: canonical,
      github: true,
      directOnly: false,
      original: original,
      full: fragment ? original + "#" + fragment : original,
      fragment: fragment,
      query: query,
      escapedPath: canonicalPath,
      pathname: canonicalPath,
      owner: "", repo: "", ref: "", path: "", tag: "", file: "",
    };

    switch (canonical) {
      case "github.com":
        classifyGitHubCom(info, decodedSegs);
        break;
      case "raw.githubusercontent.com":
        classifyRawHost(info, decodedSegs);
        break;
      case "codeload.github.com":
        info.kind = "codeload";
        if (decodedSegs.length >= 1) info.owner = decodedSegs[0];
        if (decodedSegs.length >= 2) info.repo = decodedSegs[1].replace(/\.git$/, "");
        break;
      case "gist.github.com":
      case "gist.githubusercontent.com":
        info.kind = "gist";
        if (decodedSegs.length >= 1) info.owner = decodedSegs[0];
        if (decodedSegs.length >= 2) info.repo = decodedSegs[1];
        break;
      case "api.github.com":
        info.kind = "api";
        break;
      default:
        info.kind = "other";
        info.directOnly = true;
        info.directReason = "cdn";
    }
    return { ok: true, info: info };
  }

  // Matches Go's url.PathEscape for a single path segment: unreserved
  // characters plus the sub-delims $ & + : = @ stay readable; , ; ! ' ( ) *
  // and everything else is percent-encoded with upper-case hex digits.
  function goPathEscape(seg) {
    return encodeURIComponent(seg)
      .replace(/%(24|26|2B|3A|3D|40)/gi, function (_, hex) {
        return String.fromCharCode(parseInt(hex, 16));
      })
      .replace(/[!'()*]/g, function (ch) {
        return "%" + ch.charCodeAt(0).toString(16).toUpperCase();
      });
  }

  function ensureTrailingSlash(s) {
    if (!s) return s;
    return s.endsWith("/") ? s : s + "/";
  }

  function renderTemplate(tpl, info) {
    if (!tpl) return null;
    const needed = [];
    let usesURL = false;
    let hasQueryPH = false;
    let m;
    TEMPLATE_RE.lastIndex = 0;
    while ((m = TEMPLATE_RE.exec(tpl)) !== null) {
      const name = m[1];
      if (!KNOWN_PLACEHOLDERS.has(name)) return null;
      needed.push(name);
      if (name === "url") usesURL = true;
      if (name === "query") hasQueryPH = true;
    }
    const values = {
      url: info.original,
      owner: info.owner || "",
      repo: info.repo || "",
      ref: info.ref || "",
      path: info.path || "",
      tag: info.tag || "",
      file: info.file || "",
      query: info.query || "",
      scheme: "https",
      host: info.host || "github.com",
    };
    for (const name of needed) {
      if (RAW_FIELDS.has(name) && !values[name]) return null;
    }
    let out = tpl.replace(TEMPLATE_RE, function (_, name) {
      const v = values[name];
      if (RAW_FIELDS.has(name) || name === "query") return goPathEscape(v);
      return v;
    });
    if (!usesURL && info.query && !hasQueryPH) {
      out += (out.includes("?") ? "&" : "?") + info.query;
    }
    if (info.fragment) out += "#" + info.fragment;
    return validateBuiltURL(out);
  }

  function supportsKind(mirror, info) {
    if (!mirror || !info || info.directOnly) return false;
    const kinds = mirror.kinds || [];
    if (!kinds.includes(info.kind)) return false;
    if (mirror.style === "template") {
      return renderTemplate(mirror.template, info) !== null;
    }
    return true;
  }

  function appendFragment(url, fragment) {
    return fragment ? url + "#" + fragment : url;
  }

  /** Validate a built mirror URL: absolute, https, real host, no credentials. */
  function validateBuiltURL(out) {
    try {
      const u = new URL(out);
      if (!u.host || u.protocol !== "https:" || u.username || u.password) return null;
      return out;
    } catch (e) {
      return null;
    }
  }

  /** Build the mirror URL for info, or null when this mirror cannot serve it. */
  function mirrorURL(mirror, info) {
    if (!mirror || !info) return null;
    if (info.directOnly) return null;
    if (!supportsKind(mirror, info)) return null;
    if (mirror.style === "url") {
      if (typeof mirror.base !== "string" || !/^https:\/\//.test(mirror.base)) return null;
      return validateBuiltURL(appendFragment(ensureTrailingSlash(mirror.base) + info.original, info.fragment));
    }
    if (mirror.style === "host") {
      if (typeof mirror.base !== "string" || !/^https:\/\//.test(mirror.base)) return null;
      const q = info.query ? "?" + info.query : "";
      // Preserve the original GitHub host (raw.githubusercontent.com, gist..., etc.)
      // instead of collapsing everything to github.com (mirrorURL in the worker
      // does the same). A host-style proxy only serves that host when kept.
      return validateBuiltURL(appendFragment(ensureTrailingSlash(mirror.base) + (info.host || "github.com") + (info.pathname || "") + q, info.fragment));
    }
    if (mirror.style === "template") {
      return renderTemplate(mirror.template, info);
    }
    return null;
  }

  function resolveStrategy(strategy, kind) {
    if (strategy && strategy !== "auto") {
      return WEIGHTS[strategy] ? strategy : "balanced";
    }
    // Mirrors core/engine.go: auto uses speed for downloads, latency otherwise.
    return kind === "release" || kind === "archive" || kind === "codeload" ? "speed" : "latency";
  }

  // Local probes are cached until the mirror's site baseline changes (the app
  // reconciles cache entries against baseline fingerprints on load). There is
  // no time-based expiry; only obviously future/corrupt timestamps are ignored.
  function localProbe(probes, id, now) {
    if (!probes) return null;
    const p = probes[id];
    if (!p) return null;
    const at = typeof p.at === "number" ? p.at : Date.parse(p.at || "");
    if (!isFinite(at)) return null;
    const ref = typeof now === "number" ? now : Date.now();
    if (at - ref > 60 * 1000) return null;
    return p;
  }

  // Health implied by a local probe, matching rankCandidates: a throttled or
  // unreachable probe overrides the baseline; an opaque (no-cors) probe only
  // proves the host answered and cannot verify HTTP status/content, so it is
  // labelled unverified rather than inheriting an "ok" baseline. A readable
  // probe that yielded a speed sample is ok; a latency-only probe keeps ok
  // baselines ok and marks everything else degraded.
  function localHealth(probe, baseStatus) {
    if (!probe) return baseStatus || "unknown";
    if (probe.throttled) return "throttled";
    if (!probe.reachable) return "failed";
    if (probe.canRead === false) return "unverified";
    // A readable probe with a definite non-2xx/3xx status (404/500/530, e.g. the
    // go. Worker /_precheck seeing a Cloudflare 1027-origin error) is a real
    // failure, not a healthy-or-degraded guess.
    if (probe.ok === false) return "failed";
    if (probe.speedBps > 0) return "ok";
    return baseStatus === "ok" ? "ok" : "degraded";
  }

  // The monitor probes two buckets: raw files vs release/archive downloads.
  // release/codeload URLs are archive-kind evidence for this purpose.
  function kindBucket(kind) {
    if (!kind) return "";
    if (kind === "raw") return "raw";
    if (kind === "archive" || kind === "release" || kind === "codeload") return "archive";
    return kind;
  }

  function normalizeMirror(m, region, kind) {
    const b = m.baseline || null;
    // Per-kind verdicts (raw vs release/archive) are authoritative when present:
    // chenc/free.cn serve downloads/archives but not raw, so a raw request must
    // not inherit the archive baseline's "usable" status.
    const bucket = kindBucket(kind);
    // Repository/gist/git pages are not file downloads and the monitor has no
    // per-kind measurement for them yet: proxy them with the archive bucket
    // verdict (the same origin serves both pages and archives) so the link
    // still routes through a mirror instead of bouncing to GitHub direct.
    const pageKind = kind === "web" || kind === "git" || kind === "gist";
    const effBucket = pageKind && !(b && b.kindResults && b.kindResults[kind]) ? "archive" : bucket;
    const kr = b && b.kindResults && effBucket && b.kindResults[effBucket] ? b.kindResults[effBucket] : null;
    const status = kr && kr.status ? kr.status : (b && b.status ? b.status : "unknown");
    // Globalping regions are multi-vantage evidence for the ARCHIVE kind only;
    // never apply them to raw/git/web kinds (the old single-point/multi-point
    // contradiction came from mixing them).
    const archiveLike = !kind || effBucket === "archive";
    let rgLat = 0, rgRel = null, rgSpeed = 0;
    if (archiveLike && region && region !== "全国" && b && b.regions) {
      const rg = b.regions[region];
      if (rg) {
        if (rg.latencyOk && rg.latencyMs > 0) rgLat = rg.latencyMs;
        if (typeof rg.reliability === "number" && rg.reliability > 0) rgRel = rg.reliability;
        if (rg.speedOk && rg.speedBps > 0) rgSpeed = rg.speedBps;
      }
    }
    let natLat, natRel, natSpeed;
    if (kr) {
      natLat = kr.latencyMs > 0 ? kr.latencyMs : 0;
      natRel = kr.ok ? 1 : (kr.status === "degraded" ? 0.55 : 0);
      natSpeed = kr.speedBps > 0 ? kr.speedBps : 0;
    } else {
      natLat = b && b.latencyOk && b.latencyMs > 0 ? b.latencyMs : ((status === "ok" || status === "degraded") && b && b.latencyMs > 0 ? b.latencyMs : 0);
      natRel = b && typeof b.reliability === "number" && b.reliability > 0
        ? b.reliability
        : (status === "ok" ? 1 : status === "degraded" ? 0.55 : status === "unknown" ? 0.3 : 0);
      natSpeed = b && b.speedBps > 0 ? b.speedBps : 0;
    }
    const rgRelActual = archiveLike ? rgRel : null;
    const rgSpeedActual = archiveLike ? rgSpeed : 0;
    const rgLatActual = archiveLike ? rgLat : 0;
    return {
      mirror: m,
      baseline: b,
      baseStatus: status,
      rel: rgRelActual != null ? rgRelActual : natRel,
      lat: rgLatActual > 0 ? rgLatActual : natLat,
      speed: rgSpeedActual > 0 ? rgSpeedActual : natSpeed,
      // Track which baseline was actually used (for the "region" label).
      baselineRegion: rgLatActual > 0 || rgRelActual != null || rgSpeedActual > 0 ? region : (b && b.regions ? "全国" : ""),
    };
  }

  /**
   * Rank every mirror that supports info for the URL kind.
   * Returns ranked items (best first), the recommended item, and direct fallback.
   */
  function rankCandidates(input) {
    const mirrors = input.mirrors || [];
    const info = input.info;
    const probes = input.probes || {};
    const now = typeof input.now === "number" ? input.now : Date.now();
    // Local measurements override the baseline by default; callers/tests may
    // force baseline-only ranking with useLocal:false.
    const useLocal = input.useLocal !== false;
    const effectiveStrategy = resolveStrategy(input.strategy, info.kind);
    const w = sizeAdjustedWeights(effectiveStrategy, input.sizeBytes);

    const rows = [];
    for (const m of mirrors) {
      if (!m || m.offlineSince) continue;
      let url = null;
      try {
        url = mirrorURL(m, info);
      } catch (e) {
        url = null;
      }
      if (!url) continue;

      const n = normalizeMirror(m, input.region, info.kind);
      let { baseStatus, rel, lat, speed } = n;
      let health = baseStatus;
      // Repository/gist/git pages are not file downloads: a mirror that only
      // proxies release/archive/raw (the two monitor buckets) must not be
      // recommended for a page link just because its archive route works.
      // Require an explicit per-kind measurement (kindResults[kind]) before a
      // mirror may serve web/git/gist; otherwise fall back to GitHub direct.
      const pageKind = info.kind === "web" || info.kind === "git" || info.kind === "gist";
      // Page links still route through a mirror: while the monitor has no
      // per-kind web/git/gist measurement, the archive bucket verdict is the
      // proxy (same origin serves both), so we never bounce a user back to
      // GitHub direct (often slower/blocked for the users this station serves).
      // A measured-but-failed/throttled verdict, however, excludes the mirror
      // (e.g. a mirror that 404s repo pages).
      let pageUnverified = false;
      if (pageKind) {
        const kri = n.baseline && n.baseline.kindResults ? n.baseline.kindResults[info.kind] : null;
        if (kri && (kri.status === "failed" || kri.status === "throttled")) {
          health = kri.status === "throttled" ? "throttled" : "failed";
          rel = 0;
        } else if (!kri || kri.status === "unknown") {
          pageUnverified = true;
        }
      }
      let localUsed = false;
      let local = useLocal ? localProbe(probes, m.id, now) : null;
      let latencySource = lat > 0 ? "baseline" : "";
      let speedSource = speed > 0 ? "baseline" : "";

      if (local) {
        localUsed = true;
        health = localHealth(local, baseStatus);
        if (local.throttled) {
          rel = 0.05;
          if (local.reachable && local.latencyMs > 0) {
            lat = local.latencyMs;
            latencySource = "local";
          }
          speed = 0;
          speedSource = "";
        } else if (!local.reachable) {
          rel = 0;
          lat = 0;
          latencySource = "";
          speed = 0;
          speedSource = "";
        } else {
          if (local.latencyMs > 0) {
            lat = local.latencyMs;
            latencySource = "local";
          }
          if (local.speedBps > 0) {
            speed = local.speedBps;
            speedSource = "local";
            rel = 1;
          } else {
            // A reachable latency-only local result (e.g. browser saveData /
            // 2g / 3g skipped speed sampling, or the mirror does not allow
            // CORS reads) must not zero out the speed half of the score:
            // keep the baseline speed as an explicitly labelled reference.
            if (!(speed > 0)) {
              speed = 0;
              speedSource = "";
            } else {
              speedSource = "baseline";
            }
            // A *readable* (cors) latency-only result really confirms the mirror
            // serves content, so keep a stable reliability credit so the missing
            // speed half does not collapse the score. An *opaque* (blind /
            // unverified) result only proves the host answered — it may be a
            // Cloudflare error page (e.g. 1027) or a proxy challenge — so it
            // must not inherit that credit: keep the baseline reliability (0 for
            // a throttled/dead baseline). This demotes blind mirrors below
            // verified ones while leaving them usable as a fallback.
            if (local.canRead !== false) rel = Math.max(rel, 0.75);
          }
        }
      }

      // A blind (unverified) local result only proves the host answered — it may
      // be a Cloudflare error page (1027/403/429) — so it is demoted below every
      // verified result. Verified (canRead) results, including ones whose status
      // came from the go. Worker's server-side precheck, are usable for the
      // recommendation. Unlike failed/throttled, an unverified mirror stays as a
      // last-resort fallback so a session with no readable mirror still yields a
      // recommendation instead of a blank panel.
      const usable = health !== "failed" && health !== "throttled" && health !== "unverified";
      const fallbackUsable = health !== "failed" && health !== "throttled";
      const localSpeedMeasured = !!(local && local.speedBps > 0);
      const latencyOnlyLocal = !!(local && local.reachable && !local.throttled && !localSpeedMeasured);
      rows.push({
        mirror: m,
        url: url,
        kind: info.kind,
        baseline: n.baseline,
        baseStatus: baseStatus,
        local: local,
        localUsed: localUsed,
        health: health,
        usable: usable,
        fallbackUsable: fallbackUsable,
        reliability: rel,
        latencyMs: lat,
        latencySource: latencySource,
        speedBps: speed,
        speedSource: speedSource,
        localSpeedMeasured: localSpeedMeasured,
        latencyOnlyLocal: latencyOnlyLocal,
        pageUnverified: pageUnverified,
      });
    }

    let minLatency = 0;
    let maxSpeed = 0;
    for (const r of rows) {
      if (r.usable) {
        if (r.latencyMs > 0 && (minLatency === 0 || r.latencyMs < minLatency)) minLatency = r.latencyMs;
        if (r.speedBps > maxSpeed) maxSpeed = r.speedBps;
      }
    }
    // If no usable row carries a metric, fall back to all rows so the score
    // still has a stable denominator.
    if (minLatency === 0 || maxSpeed === 0) {
      for (const r of rows) {
        if (r.latencyMs > 0 && (minLatency === 0 || r.latencyMs < minLatency)) minLatency = r.latencyMs;
        if (r.speedBps > maxSpeed) maxSpeed = r.speedBps;
      }
    }

    for (const r of rows) {
      const latScore = r.latencyMs > 0 && minLatency > 0 ? Math.min(1, minLatency / r.latencyMs) : 0;
      const speedScore = r.speedBps > 0 && maxSpeed > 0 ? Math.min(1, r.speedBps / maxSpeed) : 0;
      let score = w.lat * latScore + w.speed * speedScore + w.rel * r.reliability;
      if (!r.usable) score *= 0.05;
      r.score = score;
      r.score100 = Math.round(score * 100);
      r.parts = { lat: latScore, speed: speedScore, rel: r.reliability };
    }

    rows.sort(function (a, b) {
      // verified-usable > blind-fallback > unusable, so an unverified mirror
      // is never recommended while a verified one exists, but still serves as
      // a last-resort recommendation when nothing is readable.
      const ta = a.usable ? 2 : (a.fallbackUsable ? 1 : 0);
      const tb = b.usable ? 2 : (b.fallbackUsable ? 1 : 0);
      if (ta !== tb) return tb - ta;
      if (Math.abs(b.score - a.score) > 1e-9) return b.score - a.score;
      if (b.mirror.priority !== a.mirror.priority) return b.mirror.priority - a.mirror.priority;
      return String(a.mirror.id).localeCompare(String(b.mirror.id));
    });
    rows.forEach(function (r, i) {
      r.rank = i + 1;
    });

    const recommended = rows.find((r) => r.usable) || rows.find((r) => r.fallbackUsable) || null;
    const localUsedCount = rows.filter((r) => r.localUsed).length;
    const direct = input.direct || null;
    return {
      effectiveStrategy: effectiveStrategy,
      strategyLabel: STRATEGIES[effectiveStrategy] ? STRATEGIES[effectiveStrategy].label : effectiveStrategy,
      weights: w,
      items: rows,
      recommended: recommended,
      usableCount: rows.filter((r) => r.usable).length,
      localUsedCount: localUsedCount,
      sourceMode: localUsedCount > 0 ? "local" : "baseline",
      direct: direct ? { id: DIRECT_ID, name: direct.name || "GitHub 直连", url: info.full, baseline: direct.baseline || null } : null,
    };
  }

  function mirrorKindLabel(style) {
    return STYLE_LABELS[style] || style || "镜像";
  }

  /** Link to the go. redirector (or the static go.html preview fallback). */
  function buildGoLink(goBase, info, viaId) {
    const via = encodeURIComponent(viaId || "auto");
    const base = String(goBase || "").trim().replace(/\/+$/, "");
    // Only a real https base may produce a worker link; anything else (http,
    // javascript:, relative, empty) falls back to the static preview.
    if (!/^https:\/\//.test(base + "/")) {
      return {
        kind: "static",
        href: "go.html?url=" + encodeURIComponent(info.full) + "&via=" + via,
      };
    }
    if (info.host === "github.com" && info.escapedPath) {
      return {
        kind: "worker",
        href: base + info.escapedPath + (info.query ? "?" + info.query + "&via=" + via : "?via=" + via),
      };
    }
    return {
      kind: "worker",
      href: base + "/?url=" + encodeURIComponent(info.full) + "&via=" + via,
    };
  }

  function formatLatency(ms) {
    if (ms == null || !isFinite(ms) || ms <= 0) return "—";
    if (ms >= 1000) return (ms / 1000).toFixed(2) + " s";
    return Math.round(ms) + " ms";
  }

  function formatSpeed(bps) {
    if (bps == null || !isFinite(bps) || bps <= 0) return "—";
    if (bps >= 1024 * 1024) return (bps / (1024 * 1024)).toFixed(2) + " MB/s";
    if (bps >= 1024) return Math.round(bps / 1024) + " KB/s";
    return Math.round(bps) + " B/s";
  }

  function formatBytes(n) {
    if (n == null || !isFinite(n) || n < 0) return "—";
    if (n >= 1024 * 1024 * 1024) return (n / (1024 * 1024 * 1024)).toFixed(2) + " GB";
    if (n >= 1024 * 1024) return (n / (1024 * 1024)).toFixed(2) + " MB";
    if (n >= 1024) return Math.round(n / 1024) + " KB";
    return Math.round(n) + " B";
  }

  function toTime(value) {
    if (value == null) return 0;
    if (typeof value === "number") return value;
    const t = Date.parse(value);
    return isFinite(t) ? t : 0;
  }

  function formatRelative(value, now) {
    const t = toTime(value);
    if (!t) return "未知时间";
    const ref = typeof now === "number" ? now : Date.now();
    const diff = Math.max(0, ref - t);
    const min = Math.floor(diff / 60000);
    if (min < 1) return "刚刚";
    if (min < 60) return min + " 分钟前";
    const hours = Math.floor(min / 60);
    if (hours < 24) return hours + " 小时前";
    const days = Math.floor(hours / 24);
    if (days < 30) return days + " 天前";
    const d = new Date(t);
    return d.getFullYear() + "-" + String(d.getMonth() + 1).padStart(2, "0") + "-" + String(d.getDate()).padStart(2, "0");
  }

  function formatDateTime(value) {
    const t = toTime(value);
    if (!t) return "—";
    const d = new Date(t);
    const pad = (n) => String(n).padStart(2, "0");
    return d.getFullYear() + "-" + pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + pad(d.getHours()) + ":" + pad(d.getMinutes());
  }

  function fileFromURL(url) {
    try {
      const u = new URL(url);
      const segs = u.pathname.split("/").filter(Boolean);
      const last = segs.length ? decodeURIComponent(segs[segs.length - 1]) : "download";
      return last || "download";
    } catch (e) {
      return "download";
    }
  }

  /** Escape a value for use inside a double-quoted POSIX shell argument. */
  function shq(value) {
    return String(value).replace(/["`$\\]/g, "\\$&");
  }

  /** Copy-ready shell commands matching the URL kind, one per line. */
  function commandFor(info, targetURL) {
    if (!info || !targetURL) return "";
    const url = shq(targetURL);
    if (info.kind === "git") {
      return "git clone \"" + url + "\"\n" +
             "git clone --depth=1 \"" + url + "\"";
    }
    if (info.kind === "web" || info.kind === "api") {
      return 'curl -L "' + url + '"';
    }
    const name = info.file || fileFromURL(info.original) || info.repo || fileFromURL(targetURL);
    // A local filename must stay a single basename (no path separators, no
    // leading dots) and never inject shell syntax into the -o argument.
    const safe = String(name)
      .replace(/[\\/]/g, "_")
      .replace(/^\.+/, "")
      .replace(/["`$\\]/g, "_") || "download";
    return 'curl -L -C - -o "' + safe + '" "' + url + '"\n' +
           'wget -c -O "' + safe + '" "' + url + '"\n' +
           'aria2c -c -x16 -s16 -o "' + safe + '" "' + url + '"';
  }

  function weightSummary(strategy) {
    const w = WEIGHTS[strategy] || WEIGHTS.balanced;
    return "延迟 " + Math.round(w.lat * 100) + "% · 速度 " + Math.round(w.speed * 100) + "% · 稳定 " + Math.round(w.rel * 100) + "%";
  }

  return {
    DIRECT_ID,
    LOCAL_BACKOFF_MS,
    GITHUB_HOSTS,
    KIND_LABELS,
    STATUS_LABELS,
    STYLE_LABELS,
    STRATEGIES,
    WEIGHTS,
    SIZE_BANDS,
    sizeBand,
    sizeAdjustedWeights,
    isGitHubHost,
    parseGitHubInput,
    renderTemplate,
    supportsKind,
    mirrorURL,
    resolveStrategy,
    localProbe,
    localHealth,
    rankCandidates,
    mirrorKindLabel,
    buildGoLink,
    formatLatency,
    formatSpeed,
    formatBytes,
    formatRelative,
    formatDateTime,
    toTime,
    fileFromURL,
    commandFor,
    weightSummary,
  };
});
