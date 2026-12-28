package shared

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
)

// Authenticated account identity (canonical for JSON and legacy credentials)
// and actual file ID, not the expiring signed CDN URL or containing folder.
func pikPakColdIdentity(account, lockedLink string) (accountKey, fileKey string, ok bool) {
	encoded, found := strings.CutPrefix(lockedLink, "stremthru://store/pikpak/")
	if !found || account == "" {
		return "", "", false
	}
	raw, err := util.Base64Decode(encoded)
	if err != nil {
		return "", "", false
	}
	root, file, found := strings.Cut(raw, ":")
	if !found || root == "" || file == "" {
		return "", "", false
	}
	acct := pikpak.Ctx{Ctx: store.Ctx{APIKey: account}}
	accountKey = acct.GetDeviceId()
	fileKey = fmt.Sprintf("%x", sha256.Sum256([]byte(accountKey+"\x00"+file)))
	return accountKey, fileKey, true
}

func coldHeaderValues(h http.Header) (storageClass, description string) {
	if strings.EqualFold(strings.TrimSpace(h.Get("X-Xos-Storage-Class")), "archive") {
		storageClass = "archive"
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("X-Xos-Err-Desc"))) {
	case "5":
		description = "5"
	case "netdiscfilearchived":
		description = "netdiscfilearchived"
	case "netdiscfilethawtime":
		description = "netdiscfilethawtime"
	}
	return
}

func pikPakExplicitCold(p pikPakProbeResult) bool {
	if p.outcome == "ok" || p.status == http.StatusUnauthorized {
		return false
	}
	if p.coldDescription != "" {
		return true
	}
	if p.storageClass == "archive" && p.status != http.StatusUnauthorized {
		return true
	}
	return false
}

func pikPakColdEvidence(p pikPakProbeResult) bool {
	if pikPakExplicitCold(p) {
		return true
	}
	return p.status == http.StatusPartialContent && p.outcome == "body_length_mismatch" && p.bytesRead == 0 &&
		p.rangeStart >= 0 && p.rangeStart == p.requestedStart && p.rangeEnd >= p.rangeStart && p.rangeEnd <= p.requestedEnd &&
		(p.rangeTotal < 0 || p.rangeTotal > p.rangeEnd) && (p.contentLength < 0 || p.contentLength == p.rangeEnd-p.rangeStart+1)
}

// Range-only is the explicit fallback; the production default is the
// Piko-style wake GET followed by the same bounded wait URL polling.
func pikPakColdWakeEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("STREMTHRU_PIKPAK_COLD_WAKE")), "range")
}

// Wake GET never consumes media bytes, even if the response is HTTP 200.
func coldWake(ctx context.Context, client *http.Client, link string) (status int, result string) {
	status, result, _ = coldWakeWithRetryAfter(ctx, client, link)
	return
}

func coldWakeWithRetryAfter(ctx context.Context, client *http.Client, link string) (status int, result, retryAfter string) {
	status, result, retryAfter, _ = coldWakeDetailed(ctx, client, link)
	return
}

func coldWakeDetailed(ctx context.Context, client *http.Client, link string) (status int, result, retryAfter, detail string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, "request_error", "", "invalid_url"
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, "timeout", "", wakeTransportError(ctx.Err())
		}
		return 0, "request_error", "", wakeTransportError(err)
	}
	status = resp.StatusCode
	retryAfter = resp.Header.Get("Retry-After")
	storageClass, description := coldHeaderValues(resp.Header)
	if storageClass != "" || description != "" {
		return status, "cold", retryAfter, ""
	}
	if status >= 200 && status < 300 {
		return status, "sent", retryAfter, ""
	}
	return status, "http_status", retryAfter, "http_status"
}

// Keep signed URLs and raw transport errors out of diagnostics.
func wakeTransportError(err error) string {
	if errors.Is(err, errPikPakWaitDestination) {
		return "unsupported_destination"
	}
	if errors.Is(err, errPikPakWaitDNS) {
		return "dns"
	}
	if errors.Is(err, errPikPakWaitConnection) {
		return "connection"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var cert x509.UnknownAuthorityError
	var hostname x509.HostnameError
	if errors.As(err, &cert) || errors.As(err, &hostname) {
		return "tls_certificate"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return "connection"
	}
	return "request_error"
}
