// Package mirrorgate is the gomobile binding surface for Android and iOS.
//
// This directory is its own Go module (it needs golang.org/x/mobile, which
// gomobile adds when binding) so the root module stays dependency-free.
//
// Build with the helper script from the repository root and an Android NDK
// installed:
//
//	scripts/build-mobile.ps1 -AndroidSdk C:\Android\sdk
//	# or: scripts/build-mobile.sh
//
// Equivalent manual invocation:
//
//	cd ffi/mobile && gomobile bind -target=android -androidapi 24 \
//	    -javapkg=com -o ../../dist/android/mirrorgate.aar .
//
// gomobile prefixes the Go package name, so -javapkg=com yields the Java
// package com.mirrorgate with the class com.mirrorgate.Mirrorgate (static
// open/version) and the interface com.mirrorgate.Session. All payloads are
// JSON strings mirroring the Go API (core.Config, core.RouteOptions, ...).
// Keeping the boundary JSON-based makes cross-language upgrades additive and
// avoids gomobile type limitations.
package mirrorgate

import (
	"context"
	"strings"
	"sync"

	"mirrorgate/service"
)

// Session is a live MirrorGate engine bound to a native handle. It is safe for
// concurrent use from multiple threads. Call Close when done to release
// resources and flush persisted state.
type Session interface {
	// Status returns a JSON snapshot of mirrors and health.
	Status() (string, error)
	// Probe runs probes. optionsJSON is core.ProbeOptions, e.g. {"mode":"speed"}.
	Probe(optionsJSON string) (string, error)
	// Route routes targetURL and returns a JSON core.RouteDecision.
	Route(targetURL, optionsJSON string) (string, error)
	// Resolve routes targetURL and returns only the selected URL.
	Resolve(targetURL, optionsJSON string) (string, error)
	// Download downloads targetURL to dest. optionsJSON is core.DownloadOptions.
	// This call blocks for the duration of the transfer; run it off the UI thread.
	Download(targetURL, dest, optionsJSON string) (string, error)
	// ImportMirrors merges mirror definitions. format is "auto", "text" or "json".
	ImportMirrors(spec, format string) (string, error)
	// Close releases the session. The session must not be used afterwards.
	Close() error
}

// Version returns the MirrorGate library version.
func Version() string { return service.Version() }

// Open creates a session from a JSON core.Config. An empty string uses the
// built-in catalog and defaults. Network calls made by the session use Go's
// default HTTP transport, which respects the platform proxy settings.
func Open(configJSON string) (Session, error) {
	svc, err := service.New(configJSON)
	if err != nil {
		return nil, err
	}
	return &session{svc: svc}, nil
}

type session struct {
	mu     sync.Mutex
	svc    *service.Service
	closed bool
}

func (s *session) with(fn func(svc *service.Service) (string, error)) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.svc == nil {
		return "", service.ErrClosed
	}
	return fn(s.svc)
}

func (s *session) Status() (string, error) {
	return s.with(func(svc *service.Service) (string, error) { return svc.Status() })
}

func (s *session) Probe(optionsJSON string) (string, error) {
	return s.with(func(svc *service.Service) (string, error) {
		return svc.Probe(context.Background(), optionsJSON)
	})
}

func (s *session) Route(targetURL, optionsJSON string) (string, error) {
	return s.with(func(svc *service.Service) (string, error) {
		return svc.Route(context.Background(), targetURL, optionsJSON)
	})
}

func (s *session) Resolve(targetURL, optionsJSON string) (string, error) {
	return s.with(func(svc *service.Service) (string, error) {
		return svc.Resolve(context.Background(), targetURL, optionsJSON)
	})
}

func (s *session) Download(targetURL, dest, optionsJSON string) (string, error) {
	return s.with(func(svc *service.Service) (string, error) {
		return svc.Download(context.Background(), targetURL, dest, optionsJSON)
	})
}

func (s *session) ImportMirrors(spec, format string) (string, error) {
	return s.with(func(svc *service.Service) (string, error) {
		return svc.ImportMirrors(spec, strings.TrimSpace(format))
	})
}

func (s *session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.svc == nil {
		return nil
	}
	err := s.svc.Close()
	s.svc = nil
	return err
}
