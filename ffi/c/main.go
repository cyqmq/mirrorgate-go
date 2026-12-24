// Command c builds the C ABI shared library of MirrorGate:
//
//	go build -buildmode=c-shared -o mirrorgate.dll ./ffi/c        (Windows)
//	go build -buildmode=c-shared -o libmirrorgate.so ./ffi/c      (Linux)
//	go build -buildmode=c-shared -o libmirrorgate.dylib ./ffi/c   (macOS)
//
// Every function returns a malloc'ed JSON envelope:
//
//	{"ok":true,"data": ...}  or  {"ok":false,"error":{"code":"...","message":"..."}}
//
// The caller must release returned strings with mg_free(), except mg_version().
package main

/*
#include <stdlib.h>
#include <stdint.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"mirrorgate/core"
	"mirrorgate/service"
)

func main() {}

type session struct {
	mu     sync.Mutex
	svc    *service.Service
	closed bool
}

var (
	sessions    sync.Map // uint64 -> *session
	nextHandle  atomic.Uint64
	versionCStr = C.CString(core.Version)
)

type envelope struct {
	OK    bool       `json:"ok"`
	Data  any        `json:"data,omitempty"`
	Error *envelopeE `json:"error,omitempty"`
}

type envelopeE struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func errEnvelope(code, message string) *C.char {
	b, _ := json.Marshal(envelope{OK: false, Error: &envelopeE{Code: code, Message: message}})
	return C.CString(string(b))
}

func okEnvelope(data any) *C.char {
	b, err := json.Marshal(envelope{OK: true, Data: data})
	if err != nil {
		return errEnvelope("internal", err.Error())
	}
	return C.CString(string(b))
}

func okRaw(raw string) *C.char {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "null"
	}
	return C.CString(`{"ok":true,"data":` + raw + `}`)
}

func recoverEnvelope(res **C.char) {
	if r := recover(); r != nil {
		*res = errEnvelope("panic", fmt.Sprintf("panic in native call: %v", r))
	}
}

func goString(p *C.char) string {
	if p == nil {
		return ""
	}
	return C.GoString(p)
}

func lookup(h C.uint64_t) (*session, error) {
	v, ok := sessions.Load(uint64(h))
	if !ok {
		return nil, fmt.Errorf("unknown or closed handle %d", uint64(h))
	}
	return v.(*session), nil
}

func withSession(h C.uint64_t, fn func(svc *service.Service) *C.char) (res *C.char) {
	defer recoverEnvelope(&res)
	s, err := lookup(h)
	if err != nil {
		return errEnvelope("invalid_handle", err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.svc == nil {
		return errEnvelope("invalid_handle", "handle is closed")
	}
	return fn(s.svc)
}

func svcError(err error) *C.char {
	return errEnvelope(service.ErrorCode(err), err.Error())
}

//export mg_version
func mg_version() *C.char {
	return versionCStr
}

//export mg_free
func mg_free(s *C.char) {
	if s != nil {
		C.free(unsafe.Pointer(s))
	}
}

//export mg_open
func mg_open(configJSON *C.char) (res *C.char) {
	defer recoverEnvelope(&res)
	svc, err := service.New(goString(configJSON))
	if err != nil {
		return svcError(err)
	}
	id := nextHandle.Add(1)
	sessions.Store(id, &session{svc: svc})
	return okEnvelope(map[string]any{"handle": id, "version": core.Version})
}

//export mg_close
func mg_close(h C.uint64_t) (res *C.char) {
	defer recoverEnvelope(&res)
	v, ok := sessions.LoadAndDelete(uint64(h))
	if !ok {
		return errEnvelope("invalid_handle", fmt.Sprintf("unknown or closed handle %d", uint64(h)))
	}
	s := v.(*session)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errEnvelope("invalid_handle", "handle is closed")
	}
	s.closed = true
	err := s.svc.Close()
	if err != nil {
		return svcError(err)
	}
	return okEnvelope(map[string]any{"closed": true})
}

//export mg_status
func mg_status(h C.uint64_t) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		raw, err := svc.Status()
		if err != nil {
			return svcError(err)
		}
		return okRaw(raw)
	})
}

//export mg_probe
func mg_probe(h C.uint64_t, optionsJSON *C.char) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		raw, err := svc.Probe(context.Background(), goString(optionsJSON))
		if err != nil {
			return svcError(err)
		}
		return okRaw(raw)
	})
}

//export mg_route
func mg_route(h C.uint64_t, targetURL, optionsJSON *C.char) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		raw, err := svc.Route(context.Background(), goString(targetURL), goString(optionsJSON))
		if err != nil {
			return svcError(err)
		}
		return okRaw(raw)
	})
}

//export mg_resolve
func mg_resolve(h C.uint64_t, targetURL, optionsJSON *C.char) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		out, err := svc.Resolve(context.Background(), goString(targetURL), goString(optionsJSON))
		if err != nil {
			return svcError(err)
		}
		return okEnvelope(out)
	})
}

//export mg_download
func mg_download(h C.uint64_t, targetURL, dest, optionsJSON *C.char) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		raw, err := svc.Download(context.Background(), goString(targetURL), goString(dest), goString(optionsJSON))
		if err != nil {
			return svcError(err)
		}
		return okRaw(raw)
	})
}

//export mg_import_mirrors
func mg_import_mirrors(h C.uint64_t, spec, format *C.char) (res *C.char) {
	return withSession(h, func(svc *service.Service) *C.char {
		raw, err := svc.ImportMirrors(goString(spec), goString(format))
		if err != nil {
			return svcError(err)
		}
		return okRaw(raw)
	})
}
