package shared

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestPikPakCDNProbeRead(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		contentRange string
		length       int
		body         string
		result       string
		bytes        int64
	}{
		{"ok", 206, "bytes 0-3/4", 4, "data", "ok", 4},
		{"truncated", 206, "bytes 0-3/100", 4, "d", "body_length_mismatch", 1},
		{"empty", 206, "bytes 0-3/100", 4, "", "body_length_mismatch", 0},
		{"length mismatch", 206, "bytes 0-3/100", 3, "abc", "content_length_mismatch", 3},
		{"wrong range", 206, "bytes 4-7/100", 4, "data", "invalid_content_range", 4},
		{"range ignored", 200, "", 4, "data", "range_ignored", 4},
		{"blocked", 503, "", 0, "", "http_status", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-32767" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("bad probe headers")
				}
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected credentials")
				}
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.Header().Set("Content-Length", fmt.Sprint(tc.length))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			got := readPikPakCDNRange(context.Background(), server.Client(), server.URL, 0, 32767)
			if got.outcome != tc.result || got.bytesRead != tc.bytes {
				t.Fatalf("got %s bytes %d; want %s bytes %d", got.outcome, got.bytesRead, tc.result, tc.bytes)
			}
		})
	}
}

func TestPikPakCDNProbeGate(t *testing.T) {
	p := pikPakProbeLimiter{until: make(map[[32]byte]time.Time), slots: make(chan struct{}, 1)}
	now := time.Now()
	key := [32]byte{1}
	other := [32]byte{2}
	if !p.reserve(key, now) || p.reserve(key, now) || p.reserve(other, now) {
		t.Fatal("dedup or limit failed")
	}
	p.done(key, "ok", now)
	if p.reserve(key, now.Add(time.Second)) || !p.reserve(other, now) {
		t.Fatal("success cooldown wrong")
	}
	p.done(other, "body_length_mismatch", now)
	if p.reserve(other, now.Add(9*time.Second)) || !p.reserve(other, now.Add(10*time.Second)) {
		t.Fatal("failure cooldown wrong")
	}
	p.done(other, "ok", now.Add(10*time.Second))
}

func TestPikPakCDNProbeURL(t *testing.T) {
	for s, want := range map[string]bool{"https://dl-a10b-1193.mypikpak.com/download/": true, "https://dl-1.mypikpak.net/x": true, "http://dl-1.mypikpak.net/x": false, "https://mypikpak.com.evil.test/x": false, "https://evil.mypikpak.net:8080/x": false, "https://user@dl.mypikpak.com/x": false, "https://127.0.0.1/x": false} {
		u, _ := url.Parse(s)
		if validPikPakProbeURL(u) != want {
			t.Errorf("URL validation mismatch %s", s)
		}
	}
}

func TestPikPakCDNOffsetAndTimeout(t *testing.T) {
	t.Run("tail", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "bytes=65532-65535" {
				t.Error("wrong tail range")
			}
			w.Header().Set("Content-Range", "bytes 65532-65535/65536")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("data"))
		}))
		defer server.Close()
		result := readPikPakCDNRange(context.Background(), server.Client(), server.URL, 65532, 65535)
		if result.outcome != "ok" || result.bytesRead != 4 || result.rangeTotal != 65536 || result.rangeStart != 65532 {
			t.Fatalf("unexpected %+v", result)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		result := readPikPakCDNRange(ctx, server.Client(), server.URL, 0, 32767)
		if result.outcome != "timeout" {
			t.Fatalf("unexpected %+v", result)
		}
	})
	for header, want := range map[string]int64{"bytes=123-": 123, "bytes=456-789": 456, "bytes=-123": 0, "bytes=1-2,3-4": 0, "bytes=9223372036854775807-": 0, "": 0} {
		if got := pikPakRequestedStart(header); got != want {
			t.Errorf("start %s: %d != %d", header, got, want)
		}
	}
}
func TestPikPakCDNProbeOrigin(t *testing.T) {
	p := pikPakProbeLimiter{}
	key := [32]byte{1}
	now := time.Now()
	if p.origin(key, "new_save", now) != "new_save" || p.origin(key, "unknown", now.Add(time.Minute)) != "new_save" || p.origin([32]byte{2}, "unknown", now) != "unknown" || p.origin(key, "unknown", now.Add(4*time.Hour)) != "unknown" {
		t.Fatal("origin not preserved/expired correctly")
	}
}
