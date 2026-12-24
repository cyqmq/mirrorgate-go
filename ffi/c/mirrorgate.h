/*
 * MirrorGate C ABI
 * -----------------
 * Link against mirrorgate.dll (Windows), libmirrorgate.so (Linux) or
 * libmirrorgate.dylib (macOS). All functions are cdecl and thread-safe.
 *
 * Every function except mg_version() and mg_free() returns a heap-allocated
 * JSON envelope. Release it with mg_free():
 *
 *   {"ok":true,"data": ...}
 *   {"ok":false,"error":{"code":"invalid_argument|no_route|not_found|...","message":"..."}}
 *
 * Strings passed in are UTF-8 and may be NULL where an empty value is allowed.
 * Handles are uint64 values, not pointers. Do not use a handle after mg_close().
 */
#ifndef MIRRORGATE_H
#define MIRRORGATE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#if defined(_WIN32)
#  if defined(MIRRORGATE_STATIC)
#    define MG_API
#  else
#    define MG_API __declspec(dllimport)
#  endif
#elif defined(__GNUC__) || defined(__clang__)
#  define MG_API __attribute__((visibility("default")))
#else
#  define MG_API
#endif

typedef uint64_t mg_handle;

/* Library version; static string, never free it. */
MG_API const char *mg_version(void);

/* Free a string returned by any other MirrorGate function. NULL is a no-op. */
MG_API void mg_free(char *s);

/* Create a session from a JSON core.Config (empty or NULL = defaults). */
MG_API char *mg_open(const char *config_json);

/* Close a session, flush persisted state, and release its handle. */
MG_API char *mg_close(mg_handle h);

/* Snapshot of the mirror registry and health state. */
MG_API char *mg_status(mg_handle h);

/* Probe mirrors. options_json: core.ProbeOptions, e.g. {"mode":"speed"}. */
MG_API char *mg_probe(mg_handle h, const char *options_json);

/* Route a URL. Returns a core.RouteDecision with selected URL and candidates. */
MG_API char *mg_route(mg_handle h, const char *target_url, const char *options_json);

/* Route a URL and return only the selected target URL as a JSON string. */
MG_API char *mg_resolve(mg_handle h, const char *target_url, const char *options_json);

/* Download target_url to dest. options_json: core.DownloadOptions. Blocking. */
MG_API char *mg_download(mg_handle h, const char *target_url, const char *dest, const char *options_json);

/* Merge mirrors from spec (text lines or JSON). format: auto|text|json. */
MG_API char *mg_import_mirrors(mg_handle h, const char *spec, const char *format);

#ifdef __cplusplus
}
#endif

#endif /* MIRRORGATE_H */
