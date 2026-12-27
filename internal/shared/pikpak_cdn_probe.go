package shared

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The readiness check uses only two small samples at most per attempt.
// Never log the signed URL/body.
const pikPakProbeBytes int64 = 32768

type pikPakProbeResult struct {
	outcome                          string
	storageClass, coldDescription    string
	status                           int
	requestedStart, requestedEnd     int64
	contentLength                    int64
	rangeStart, rangeEnd, rangeTotal int64
	bytesRead                        int64
	headerMS, firstByteMS, elapsedMS float64
}

func (p pikPakProbeResult) fields() []any {
	return []any{"result", p.outcome, "http_status", p.status,
		"requested_start", p.requestedStart, "requested_end", p.requestedEnd,
		"content_length", p.contentLength, "range_start", p.rangeStart, "range_end", p.rangeEnd, "range_total", p.rangeTotal,
		"bytes_read", p.bytesRead, "storage_class", p.storageClass, "cold_description", p.coldDescription, "header_ms", p.headerMS, "first_byte_ms", p.firstByteMS, "elapsed_ms", p.elapsedMS}
}

func validPikPakProbeURL(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return strings.HasSuffix(h, ".mypikpak.com") || strings.HasSuffix(h, ".mypikpak.net")
}

var pikPakProbeHTTP = &http.Client{
	Transport: &http.Transport{DisableCompression: true, ForceAttemptHTTP2: true, MaxIdleConns: 4, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second},
	Timeout:   3 * time.Second,
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !validPikPakProbeURL(r.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

// Parse only the numeric single-range start; absent, suffix, malformed and
// multipart requests fall back to a head sample. Never log arbitrary headers.
func pikPakRequestedStart(v string) int64 {
	s, ok := strings.CutPrefix(v, "bytes=")
	if !ok || strings.Contains(s, ",") {
		return 0
	}
	first, _, ok := strings.Cut(s, "-")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(first, 10, 64)
	if err != nil || n < 0 || n > int64(1<<63-1)-pikPakProbeBytes {
		return 0
	}
	return n
}

func parsePikPakRange(v string, reqStart, reqEnd int64) (start, end, total int64, ok bool) {
	start, end, total = -1, -1, -1
	v, ok = strings.CutPrefix(v, "bytes ")
	if !ok {
		return
	}
	a, b, ok := strings.Cut(v, "/")
	if !ok {
		return
	}
	f, l, ok := strings.Cut(a, "-")
	if !ok {
		return
	}
	var err error
	if start, err = strconv.ParseInt(f, 10, 64); err != nil {
		return -1, -1, -1, false
	}
	if end, err = strconv.ParseInt(l, 10, 64); err != nil {
		return -1, -1, -1, false
	}
	if b != "*" {
		if total, err = strconv.ParseInt(b, 10, 64); err != nil || total < 0 {
			return -1, -1, -1, false
		}
	}
	ok = start == reqStart && end >= start && end <= reqEnd && (total == -1 || total > end)
	return
}

func readPikPakCDNRange(ctx context.Context, client *http.Client, link string, reqStart, reqEnd int64, stopOnColdHeader ...bool) (result pikPakProbeResult) {
	result = pikPakProbeResult{outcome: "request_error", requestedStart: reqStart, requestedEnd: reqEnd, contentLength: -1, rangeStart: -1, rangeEnd: -1, rangeTotal: -1, headerMS: -1, firstByteMS: -1}
	start := time.Now()
	ms := func() float64 { return float64(time.Since(start).Microseconds()) / 1000 }
	defer func() { result.elapsedMS = ms() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", reqStart, reqEnd))
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	result.headerMS = ms()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result.outcome = "timeout"
		}
		return
	}
	defer resp.Body.Close()
	result.status = resp.StatusCode
	result.storageClass, result.coldDescription = coldHeaderValues(resp.Header)
	result.contentLength = resp.ContentLength
	if len(stopOnColdHeader) > 0 && stopOnColdHeader[0] && pikPakExplicitCold(result) {
		result.outcome = "cold_header"
		return
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		result.outcome = "http_status"
		return
	}
	var ok bool
	result.rangeStart, result.rangeEnd, result.rangeTotal, ok = parsePikPakRange(resp.Header.Get("Content-Range"), reqStart, reqEnd)
	expected := reqEnd - reqStart + 1
	if resp.StatusCode == http.StatusPartialContent && ok {
		expected = result.rangeEnd - result.rangeStart + 1
	}
	// Read the requested number plus one at most for range responses, but never
	// read extra data when the server ignores Range and starts a full transfer.
	limit := expected
	if resp.StatusCode == http.StatusOK {
		limit = expected - 1
	}
	buf := make([]byte, 1)
	n, err := io.ReadFull(resp.Body, buf)
	result.bytesRead = int64(n)
	if n > 0 {
		result.firstByteMS = ms()
	}
	if err == nil {
		var rest int64
		rest, err = io.Copy(io.Discard, io.LimitReader(resp.Body, limit))
		result.bytesRead += rest
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		result.outcome = "timeout"
		return
	}
	if resp.StatusCode == http.StatusOK {
		result.outcome = "range_ignored"
		return
	}
	if !ok {
		result.outcome = "invalid_content_range"
		return
	}
	if result.contentLength >= 0 && result.contentLength != expected {
		result.outcome = "content_length_mismatch"
		return
	}
	if err != nil || result.bytesRead != expected {
		result.outcome = "body_length_mismatch"
		return
	}
	result.outcome = "ok"
	return
}
