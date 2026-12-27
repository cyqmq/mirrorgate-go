package core

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var restrictedHeaders = map[string]bool{
	"Host": true, "Connection": true, "Keep-Alive": true, "Proxy-Connection": true,
	"Transfer-Encoding": true, "Upgrade": true, "Te": true, "Trailer": true,
	"Content-Length": true, "Range": true, "Accept-Encoding": true,
}

var sensitiveHeaders = map[string]bool{
	"Authorization": true, "Cookie": true, "Proxy-Authorization": true,
}

// Download downloads rawURL to dest with ranked failover, optional resume via
// a ".part" file, and optional SHA-256 verification. Progress may be nil.
func (e *Engine) Download(ctx context.Context, rawURL, dest string, opts DownloadOptions, progress func(Progress)) (*DownloadResult, error) {
	started := e.now()
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return nil, fmt.Errorf("%w: destination path is required", ErrInvalidConfig)
	}
	dest = filepath.Clean(dest)
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		return nil, fmt.Errorf("%w: destination is a directory", ErrInvalidConfig)
	}

	headers := make(http.Header, len(opts.Headers)+2)
	sensitive := opts.Sensitive
	for k, v := range opts.Headers {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if name == "" || strings.ContainsAny(k, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: invalid header %q", ErrInvalidConfig, k)
		}
		if restrictedHeaders[name] {
			return nil, fmt.Errorf("%w: header %q is managed by MirrorGate", ErrInvalidConfig, name)
		}
		if sensitiveHeaders[name] {
			sensitive = true
		}
		headers.Set(name, v)
	}
	if headers.Get("User-Agent") == "" {
		headers.Set("User-Agent", e.cfg.UserAgent)
	}
	// Identity encoding keeps byte offsets and Content-Length consistent for resume.
	headers.Set("Accept-Encoding", "identity")

	decision, err := e.Route(ctx, rawURL, RouteOptions{Strategy: opts.Strategy, Fresh: opts.Fresh, Sensitive: sensitive})
	if err != nil {
		if decision == nil {
			return nil, err
		}
		if decision.Selected == nil {
			return nil, err
		}
	}
	// Keep only eligible candidates, preserving their order.
	var cands []Candidate
	for _, c := range decision.Candidates {
		if c.Eligible {
			cands = append(cands, c)
		}
	}
	if opts.MaxCandidates > 0 && len(cands) > opts.MaxCandidates {
		cands = cands[:opts.MaxCandidates]
	}
	if len(cands) == 0 {
		return nil, ErrNoRoute
	}

	res := &DownloadResult{Input: decision.Input, Dest: dest, Attempts: []DownloadAttempt{}}
	if dir := filepath.Dir(dest); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return res, fmt.Errorf("create destination directory: %w", err)
		}
	}
	partPath := dest + ".part"
	expectedSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if expectedSHA != "" && len(expectedSHA) != 64 {
		return res, fmt.Errorf("%w: expectedSha256 must be 64 hex characters", ErrInvalidConfig)
	}

	fileOffset := func() int64 {
		if opts.NoResume {
			return 0
		}
		st, err := os.Stat(partPath)
		if err != nil || !st.Mode().IsRegular() || st.Size() < 0 {
			return 0
		}
		return st.Size()
	}
	if off := fileOffset(); off > 0 {
		res.ResumedFrom = off
	}

	attemptSeq := 0
	var lastErr error
	for ci := range cands {
		c := &cands[ci]
		candFailed := false
		// forceRestart disables Range resume for this candidate after a
		// Content-Encoding-compressed response made byte offsets meaningless.
		forceRestart := false
		for try := 1; try <= 2; try++ {
			if ctx.Err() != nil {
				res.ElapsedMS = round(float64(e.now().Sub(started).Microseconds())/1000, 2)
				return res, ctx.Err()
			}
			attemptSeq++
			offset := fileOffset()
			if forceRestart {
				offset = 0
			}
			att := DownloadAttempt{Attempt: attemptSeq, MirrorID: c.MirrorID, MirrorName: c.MirrorName, Direct: c.Direct, URL: c.URL}
			attStart := e.now()

			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
			if rerr != nil {
				att.Error = rerr.Error()
				att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
				res.Attempts = append(res.Attempts, att)
				lastErr = rerr
				candFailed = true
				break
			}
			for k, vals := range headers {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			if offset > 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			}

			// Open the part file in append or truncate mode.
			var f *os.File
			var ferr error
			if offset > 0 {
				f, ferr = os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0o644)
			} else {
				f, ferr = os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			}
			if ferr != nil {
				return res, fmt.Errorf("open partial file: %w", ferr)
			}
			if offset > 0 {
				if _, ferr = f.Seek(0, io.SeekEnd); ferr != nil {
					_ = f.Close()
					return res, fmt.Errorf("seek partial file: %w", ferr)
				}
			}

			resp, derr := e.client.Do(req)
			if derr != nil {
				_ = f.Close()
				att.Error = derr.Error()
				att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
				res.Attempts = append(res.Attempts, att)
				lastErr = derr
				if ctx.Err() != nil {
					res.ElapsedMS = round(float64(e.now().Sub(started).Microseconds())/1000, 2)
					return res, ctx.Err()
				}
				if try == 2 {
					e.ReportFailure(c.MirrorID, 0, 0, derr.Error())
					candFailed = true
					break
				}
				continue
			}
			status := resp.StatusCode

			// Already-complete partial file.
			if status == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
				_, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				_ = resp.Body.Close()
				_ = f.Close()
				if ok && total == offset {
					att.StatusCode = status
					att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
					res.Attempts = append(res.Attempts, att)
					if ferr := e.finalizeDownload(res, partPath, dest, c, expectedSHA, started, progress, attemptSeq); ferr != nil {
						return res, ferr
					}
					return res, nil
				}
				// Offset is stale: truncate and retry once from zero.
				_ = os.Remove(partPath)
				att.Error = "http 416 for stale partial file; restarting"
				att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
				res.Attempts = append(res.Attempts, att)
				if try == 2 {
					candFailed = true
				}
				continue
			}

			if status != http.StatusOK && status != http.StatusPartialContent {
				msg := readErrorSnippet(resp.Body)
				retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), e.now())
				_ = resp.Body.Close()
				_ = f.Close()
				att.StatusCode = status
				att.Error = strings.TrimSpace(fmt.Sprintf("http %d %s %s", status, http.StatusText(status), msg))
				att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
				res.Attempts = append(res.Attempts, att)
				lastErr = fmt.Errorf("mirror %s: %s", c.MirrorName, att.Error)
				switch {
				case status == http.StatusUnauthorized:
					return res, fmt.Errorf("%w: %s", ErrUnauthorized, att.Error)
				case status == http.StatusNotFound || status == http.StatusGone:
					return res, fmt.Errorf("%w: %s", ErrNotFound, att.Error)
				default:
					if IsMirrorFailureStatus(status) || status == 0 {
						e.ReportFailure(c.MirrorID, status, retryAfter, att.Error)
					}
					candFailed = true
				}
				break
			}

			// Decode transfer encodings that a mirror forced on us despite the
			// identity request. Range offsets refer to the compressed stream, so
			// compressed attempts always restart from byte zero.
			bodyReader, decoder, decErr := decodeDownloadBody(resp)
			if decErr != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				_ = resp.Body.Close()
				_ = f.Close()
				att.StatusCode = status
				att.Error = decErr.Error()
				att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
				res.Attempts = append(res.Attempts, att)
				lastErr = decErr
				if offset > 0 {
					// Likely a partial compressed stream from Range: retry from zero.
					forceRestart = true
					continue
				}
				e.ReportFailure(c.MirrorID, status, 0, decErr.Error())
				candFailed = true
				break
			}

			// Handle resume semantics.
			total := int64(0)
			baseOffset := offset
			compressed := decoder != nil
			if compressed {
				forceRestart = true
				res.ResumedFrom = 0
				if offset > 0 {
					if err := f.Truncate(0); err != nil {
						_ = resp.Body.Close()
						_ = f.Close()
						return res, fmt.Errorf("truncate partial file: %w", err)
					}
					if _, err := f.Seek(0, io.SeekStart); err != nil {
						_ = resp.Body.Close()
						_ = f.Close()
						return res, fmt.Errorf("seek partial file: %w", err)
					}
				}
				baseOffset = 0
			} else if offset > 0 {
				if status == http.StatusPartialContent {
					start, _, tot, ok := parseContentRange(resp.Header.Get("Content-Range"))
					if !ok || start != offset {
						_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
						_ = resp.Body.Close()
						_ = f.Close()
						att.StatusCode = status
						att.Error = "mirror returned an invalid Content-Range for resume"
						att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)
						res.Attempts = append(res.Attempts, att)
						lastErr = errors.New(att.Error)
						e.ReportFailure(c.MirrorID, status, 0, att.Error)
						candFailed = true
						break
					}
					if tot >= 0 {
						total = tot
					}
				} else {
					// Range was ignored: restart from byte zero.
					if err := f.Truncate(0); err != nil {
						_ = resp.Body.Close()
						_ = f.Close()
						return res, fmt.Errorf("truncate partial file: %w", err)
					}
					if _, err := f.Seek(0, io.SeekStart); err != nil {
						_ = resp.Body.Close()
						_ = f.Close()
						return res, fmt.Errorf("seek partial file: %w", err)
					}
					baseOffset = 0
					res.ResumedFrom = 0
				}
			} else if status == http.StatusPartialContent {
				_, _, tot, ok := parseContentRange(resp.Header.Get("Content-Range"))
				if ok && tot >= 0 {
					total = tot
				}
			}
			if total == 0 && !compressed && resp.ContentLength > 0 {
				total = baseOffset + resp.ContentLength
			}

			contentType := resp.Header.Get("Content-Type")
			written, readErr := e.streamToFile(bodyReader, f, baseOffset, total, c, partPath, dest, attemptSeq, progress)
			// A clean EOF that stopped short of the declared total (Content-Range
			// or Content-Length) means the mirror truncated the body. Treat it as
			// a failure so we never finalize a silently-corrupt file.
			if readErr == nil && total > 0 && baseOffset+written != total {
				readErr = fmt.Errorf("incomplete download: expected %d bytes, got %d", total, baseOffset+written)
			}
			if decoder != nil {
				if cerr := decoder.Close(); readErr == nil && cerr != nil {
					readErr = fmt.Errorf("decode body: %w", cerr)
				}
			}
			_ = resp.Body.Close()
			closeErr := f.Close()
			att.StatusCode = status
			att.BytesWritten = written
			att.ElapsedMS = round(float64(e.now().Sub(attStart).Microseconds())/1000, 2)

			if readErr == nil && closeErr != nil {
				readErr = closeErr
			}
			if readErr != nil {
				att.Error = readErr.Error()
				res.Attempts = append(res.Attempts, att)
				lastErr = readErr
				if ctx.Err() != nil {
					res.ElapsedMS = round(float64(e.now().Sub(started).Microseconds())/1000, 2)
					return res, ctx.Err()
				}
				if try == 2 {
					e.ReportFailure(c.MirrorID, status, 0, readErr.Error())
					candFailed = true
					break
				}
				// A compressed stream cannot be resumed by byte offset.
				if compressed {
					forceRestart = true
				}
				continue
			}
			att.OK = true
			res.Attempts = append(res.Attempts, att)
			res.ContentType = contentType
			if ferr := e.finalizeDownload(res, partPath, dest, c, expectedSHA, started, progress, attemptSeq); ferr != nil {
				return res, ferr
			}
			return res, nil
		}
		_ = candFailed
	}

	res.ElapsedMS = round(float64(e.now().Sub(started).Microseconds())/1000, 2)
	if lastErr == nil {
		lastErr = ErrNoRoute
	}
	return res, fmt.Errorf("download failed after %d attempt(s): %w", len(res.Attempts), lastErr)
}

// streamToFile copies body to f, reporting throttled progress. It returns the
// number of bytes appended in this attempt.
func (e *Engine) streamToFile(body io.Reader, f *os.File, baseOffset, total int64, c *Candidate, partPath, dest string, attempt int, progress func(Progress)) (int64, error) {
	buf := make([]byte, 64*1024)
	var written int64
	lastReport := time.Time{}
	streamStart := time.Now()
	for {
		nr, er := body.Read(buf)
		if nr > 0 {
			nw, ew := f.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if ew != nil {
				return written, fmt.Errorf("write partial file: %w", ew)
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
			if progress != nil {
				now := time.Now()
				if lastReport.IsZero() || now.Sub(lastReport) >= 150*time.Millisecond {
					lastReport = now
					reportProgress(progress, dest, partPath, c, baseOffset+written, total, written, streamStart, attempt, false)
				}
			}
		}
		if er != nil {
			if er == io.EOF {
				break
			}
			return written, fmt.Errorf("read body: %w", er)
		}
	}
	return written, nil
}

func reportProgress(cb func(Progress), dest, partPath string, c *Candidate, downloaded, total, sessionBytes int64, streamStart time.Time, attempt int, done bool) {
	p := Progress{
		Dest: dest, MirrorID: c.MirrorID, MirrorName: c.MirrorName, TargetURL: c.URL,
		Downloaded: downloaded, Total: total, Attempt: attempt, Done: done,
	}
	_ = partPath
	if total > 0 {
		p.Percent = clamp(float64(downloaded)/float64(total)*100, 0, 100)
	}
	if elapsed := time.Since(streamStart).Seconds(); elapsed > 0 {
		p.SpeedBps = float64(sessionBytes) / elapsed
	}
	cb(p)
}

func (e *Engine) finalizeDownload(res *DownloadResult, partPath, dest string, c *Candidate, expectedSHA string, started time.Time, progress func(Progress), attempt int) error {
	sum, size, err := sha256File(partPath)
	if err != nil {
		return fmt.Errorf("hash partial file: %w", err)
	}
	if expectedSHA != "" && !strings.EqualFold(sum, expectedSHA) {
		_ = os.Remove(partPath)
		return fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expectedSHA, sum)
	}
	if err := os.Rename(partPath, dest); err != nil {
		return fmt.Errorf("move partial file into place: %w", err)
	}
	res.MirrorID = c.MirrorID
	res.MirrorName = c.MirrorName
	res.Direct = c.Direct
	res.TargetURL = c.URL
	res.Bytes = size
	res.SHA256 = sum
	res.ElapsedMS = round(float64(e.now().Sub(started).Microseconds())/1000, 2)
	if progress != nil {
		reportProgress(progress, dest, partPath, c, size, size, 0, time.Now(), attempt, true)
	}
	// Passive throughput feedback: fold the bytes/second of this real download
	// into the mirror's speed baseline (not just the reliability EWMA).
	speedBps := 0.0
	if res.ElapsedMS > 0 {
		speedBps = float64(size) / (res.ElapsedMS / 1000.0)
	}
	e.ReportSuccessWithSpeed(c.MirrorID, speedBps)
	return nil
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// decodeDownloadBody transparently decodes gzip/deflate responses that a
// mirror forced on the client. The returned closer is non-nil only when a
// decoder was wrapped, which tells the caller to ignore byte-range offsets.
func decodeDownloadBody(resp *http.Response) (io.Reader, io.Closer, error) {
	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch ce {
	case "", "identity":
		return resp.Body, nil, nil
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("decode gzip response: %w", err)
		}
		return gz, gz, nil
	case "deflate":
		fr := flate.NewReader(resp.Body)
		return fr, fr, nil
	default:
		return nil, nil, fmt.Errorf("unsupported Content-Encoding %q from mirror", ce)
	}
}

func readErrorSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 512))
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

// parseContentRange parses "bytes start-end/total", "bytes start-end/*", or
// "bytes */total". total is -1 when unknown.
func parseContentRange(v string) (start, end, total int64, ok bool) {
	v = strings.TrimSpace(strings.ToLower(v))
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, -1, false
	}
	v = strings.TrimSpace(strings.TrimPrefix(v, "bytes "))
	slash := strings.IndexByte(v, '/')
	if slash < 0 {
		return 0, 0, -1, false
	}
	rangePart, totalPart := v[:slash], v[slash+1:]
	total = -1
	if totalPart != "*" {
		t, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || t < 0 {
			return 0, 0, -1, false
		}
		total = t
	}
	if rangePart == "*" {
		return -1, -1, total, true
	}
	dash := strings.IndexByte(rangePart, '-')
	if dash < 0 {
		return 0, 0, -1, false
	}
	s, err1 := strconv.ParseInt(rangePart[:dash], 10, 64)
	e, err2 := strconv.ParseInt(rangePart[dash+1:], 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, -1, false
	}
	return s, e, total, true
}
