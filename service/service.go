// Package service is the JSON-in/JSON-out facade used by language bindings
// (C ABI, gomobile, etc.). It keeps FFI surfaces small and stable while the
// Go core remains directly importable.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"mirrorgate/core"
)

// Version returns the MirrorGate core version.
func Version() string { return core.Version }

// ErrClosed is returned by operations on a closed Service.
var ErrClosed = errors.New("service is closed")

// Service wraps a core.Engine with JSON request/response helpers.
type Service struct {
	engine *core.Engine
}

// New creates a Service from a JSON core.Config. An empty string uses defaults.
func New(configJSON string) (*Service, error) {
	var cfg core.Config
	configJSON = strings.TrimPrefix(configJSON, "\ufeff")
	if strings.TrimSpace(configJSON) != "" {
		if err := decodeStrict([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("%w: config: %v", core.ErrInvalidConfig, err)
		}
	}
	eng, err := core.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Service{engine: eng}, nil
}

// Close flushes state and releases resources.
func (s *Service) Close() error {
	if s == nil || s.engine == nil {
		return nil
	}
	return s.engine.Close()
}

// Engine exposes the underlying engine for in-process Go callers.
func (s *Service) Engine() *core.Engine { return s.engine }

// Status returns a JSON snapshot of mirrors and health.
func (s *Service) Status() (string, error) {
	return marshalJSON(s.engine.Snapshot())
}

// Probe runs probes and returns a JSON core.ProbeReport.
func (s *Service) Probe(ctx context.Context, optionsJSON string) (string, error) {
	var opts core.ProbeOptions
	if err := decodeOptions(optionsJSON, &opts); err != nil {
		return "", fmt.Errorf("%w: probe options: %v", core.ErrInvalidConfig, err)
	}
	report, err := s.engine.Probe(ctx, opts)
	if err != nil {
		return "", err
	}
	return marshalJSON(report)
}

// Route returns a JSON core.RouteDecision.
func (s *Service) Route(ctx context.Context, targetURL, optionsJSON string) (string, error) {
	var opts core.RouteOptions
	if err := decodeOptions(optionsJSON, &opts); err != nil {
		return "", fmt.Errorf("%w: route options: %v", core.ErrInvalidConfig, err)
	}
	decision, err := s.engine.Route(ctx, targetURL, opts)
	if decision == nil {
		return "", err
	}
	if err != nil {
		return "", err
	}
	return marshalJSON(decision)
}

// Resolve returns only the selected target URL as a plain string.
func (s *Service) Resolve(ctx context.Context, targetURL, optionsJSON string) (string, error) {
	var opts core.RouteOptions
	if err := decodeOptions(optionsJSON, &opts); err != nil {
		return "", fmt.Errorf("%w: route options: %v", core.ErrInvalidConfig, err)
	}
	return s.engine.ResolvedURL(ctx, targetURL, opts)
}

// Download downloads targetURL to dest and returns a JSON core.DownloadResult.
func (s *Service) Download(ctx context.Context, targetURL, dest, optionsJSON string) (string, error) {
	var opts core.DownloadOptions
	if err := decodeOptions(optionsJSON, &opts); err != nil {
		return "", fmt.Errorf("%w: download options: %v", core.ErrInvalidConfig, err)
	}
	result, err := s.engine.Download(ctx, targetURL, dest, opts, nil)
	if result == nil {
		return "", err
	}
	out, merr := marshalJSON(result)
	if merr != nil {
		return "", merr
	}
	if err != nil {
		return out, err
	}
	return out, nil
}

// ImportMirrors merges mirrors from a text/JSON spec. format may be "auto",
// "text" or "json". The returned JSON is a core.ImportResult.
func (s *Service) ImportMirrors(spec, format string) (string, error) {
	res, err := s.engine.ImportMirrors([]byte(spec), format)
	if err != nil {
		return "", err
	}
	return marshalJSON(res)
}

func decodeOptions(data string, dst any) error {
	if strings.TrimSpace(data) == "" || strings.TrimSpace(data) == "null" {
		return nil
	}
	return decodeStrict([]byte(data), dst)
}

func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("unexpected trailing data")
	}
	return nil
}

func marshalJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// ErrorCode maps core errors to stable machine-readable codes for FFI clients.
func ErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, core.ErrInvalidURL), errors.Is(err, core.ErrInvalidConfig),
		errors.Is(err, core.ErrUnknownStrategy), errors.Is(err, core.ErrInvalidMirror),
		errors.Is(err, core.ErrMirrorNotFound):
		return "invalid_argument"
	case errors.Is(err, core.ErrNoRoute):
		return "no_route"
	case errors.Is(err, core.ErrNotFound):
		return "not_found"
	case errors.Is(err, core.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, core.ErrChecksumMismatch):
		return "checksum_mismatch"
	case errors.Is(err, core.ErrConflict):
		return "conflict"
	case errors.Is(err, ErrClosed):
		return "closed"
	default:
		return "internal"
	}
}
