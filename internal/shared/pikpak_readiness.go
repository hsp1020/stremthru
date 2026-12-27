package shared

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
	"golang.org/x/sync/singleflight"
)

const PikPakReadinessNoticeTTL = 5 * time.Second

// Preserve the existing minute-long notice policy except PikPak downloading.
func PlaybackStatusVideoTTL(name store.StoreName, videoName string) time.Duration {
	if name == store.StoreNamePikPak && videoName == "downloading" {
		return PikPakReadinessNoticeTTL
	}
	return time.Minute
}

var ErrPikPakMediaNotReady = errors.New("PikPak media data not yet available")

// A confirmed archive/advertised-empty partial response may issue a wait
// capability. Generic busy or incomplete cases still use the old notice.
var ErrPikPakColdMediaNotReady = fmt.Errorf("PikPak cold media: %w", ErrPikPakMediaNotReady)

func pikPakNotReady(cold bool) error {
	if cold {
		return ErrPikPakColdMediaNotReady
	}
	return ErrPikPakMediaNotReady
}

type pikPakReadinessState struct {
	ready      bool
	cold       bool
	retryAfter time.Time
}

type pikPakReadinessGate struct {
	states cache.Cache[pikPakReadinessState]
	group  singleflight.Group
	slots  chan struct{}
}

func newPikPakReadinessGate() *pikPakReadinessGate {
	return &pikPakReadinessGate{
		states: cache.NewLRUCache[pikPakReadinessState](&cache.CacheConfig{Name: "pikpak:readiness", MaxSize: 32768, Lifetime: 10 * time.Minute}),
		slots:  make(chan struct{}, 16),
	}
}

var pikPakReadiness = newPikPakReadinessGate()

func pikPakReadinessKey(account, lockedLink string) string {
	if _, fileKey, ok := pikPakColdIdentity(account, lockedLink); ok {
		return fileKey
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(account+"\x00"+lockedLink)))
}

// Only the observed valid partial-content response with incomplete body is
// evidence that the file is not ready. Authentication, network errors, invalid
// ranges, and other unsupported responses do not establish cold storage.
func pikPakIncomplete(p pikPakProbeResult) bool {
	return p.status == http.StatusPartialContent && p.outcome == "body_length_mismatch"
}

type pikPakReadinessResult int

const (
	pikPakReadinessUnknown pikPakReadinessResult = iota
	pikPakReadinessReady
	pikPakReadinessIncomplete
)

func probePikPakReadiness(ctx context.Context, client *http.Client, link string, first int64, report func(string, int, pikPakProbeResult), attempt int, stopOnColdHeader ...bool) pikPakReadinessResult {
	read := func(sample string, start, end int64) pikPakProbeResult {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		p := readPikPakCDNRange(ctx, client, link, start, end, stopOnColdHeader...)
		report(sample, attempt, p)
		return p
	}
	head := read("requested", first, first+pikPakProbeBytes-1)
	if pikPakIncomplete(head) || pikPakColdEvidence(head) {
		return pikPakReadinessIncomplete
	}
	if head.outcome != "ok" {
		return pikPakReadinessUnknown
	}
	if head.rangeTotal > pikPakProbeBytes {
		tail := max(0, head.rangeTotal-pikPakProbeBytes)
		if tail != first {
			p := read("tail", tail, head.rangeTotal-1)
			if pikPakIncomplete(p) || pikPakColdEvidence(p) {
				return pikPakReadinessIncomplete
			}
			if p.outcome != "ok" {
				return pikPakReadinessUnknown
			}
		}
	}
	return pikPakReadinessReady
}

func (g *pikPakReadinessGate) check(ctx context.Context, client *http.Client, account, lockedLink, link string, fresh bool, first int64, retryDelay time.Duration, report func(string, int, pikPakProbeResult)) error {
	key := pikPakReadinessKey(account, lockedLink)
	var state pikPakReadinessState
	found := g.states.Get(key, &state)
	if found && state.ready {
		return nil
	}
	if !fresh && !found {
		return nil
	}
	if found && time.Now().Before(state.retryAfter) {
		return pikPakNotReady(state.cold)
	}
	u, err := url.Parse(link)
	if err != nil || !validPikPakProbeURL(u) {
		report("skipped", 0, pikPakProbeResult{outcome: "unsupported_host", contentLength: -1, rangeStart: -1, rangeEnd: -1, rangeTotal: -1, headerMS: -1, firstByteMS: -1})
		if found {
			return ErrPikPakMediaNotReady
		}
		return nil
	}
	result := g.group.DoChan(key, func() (any, error) {
		var current pikPakReadinessState
		known := g.states.Get(key, &current)
		if known && current.ready {
			return nil, nil
		}
		if known && time.Now().Before(current.retryAfter) {
			return nil, pikPakNotReady(current.cold)
		}
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		case <-time.After(250 * time.Millisecond):
			// Never cache an unverified direct link merely because the
			// readiness worker pool is full. This is a temporary notice,
			// not a claim about the CDN or whether the file is cold.
			report("skipped", 0, pikPakProbeResult{outcome: "probe_busy", contentLength: -1, rangeStart: -1, rangeEnd: -1, rangeTotal: -1, headerMS: -1, firstByteMS: -1})
			return nil, ErrPikPakMediaNotReady
		}
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Explicit archive headers are conclusive. Otherwise only two
		// consecutive advertised, nonempty 206 ranges with zero payload
		// establish cold; generic/auth/network failures never do.
		explicitCold, zeroBody := false, false
		observeReport := func(sample string, attempt int, p pikPakProbeResult) {
			explicitCold = explicitCold || pikPakExplicitCold(p)
			zeroBody = pikPakColdEvidence(p) && !pikPakExplicitCold(p)
			report(sample, attempt, p)
		}
		firstResult := probePikPakReadiness(probeCtx, client, link, first, observeReport, 1, true)
		if firstResult == pikPakReadinessReady {
			g.states.AddWithLifetime(key, pikPakReadinessState{ready: true}, 3*time.Hour)
			return nil, nil
		}
		cold := explicitCold
		if !cold {
			firstZero := zeroBody
			if firstResult != pikPakReadinessIncomplete && !known && !firstZero {
				return nil, nil
			}
			select {
			case <-time.After(retryDelay):
			case <-probeCtx.Done():
			}
			explicitCold, zeroBody = false, false
			if probeCtx.Err() == nil && probePikPakReadiness(probeCtx, client, link, first, observeReport, 2, true) == pikPakReadinessReady {
				g.states.AddWithLifetime(key, pikPakReadinessState{ready: true}, 3*time.Hour)
				return nil, nil
			}
			cold = explicitCold || (firstZero && zeroBody)
		}
		g.states.Add(key, pikPakReadinessState{cold: cold, retryAfter: time.Now().Add(PikPakReadinessNoticeTTL)})
		return nil, pikPakNotReady(cold)
	})
	select {
	case r := <-result:
		return r.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func checkPikPakPlaybackReady(r *http.Request, ctx *storecontext.Context, lockedLink string, data *store.GenerateLinkData, storeAPI bool) error {
	t := ctx.PlaybackTiming
	source := t.Source()
	fresh := data.PikPakFreshSave || source == "new_save"
	log := server.GetReqCtx(r).Log
	done := t.Stage("cdn_readiness")
	defer done()
	return pikPakReadiness.check(r.Context(), pikPakProbeHTTP, ctx.StoreAuthToken, lockedLink, data.Link, fresh || storeAPI, pikPakRequestedStart(r.Header.Get("Range")), 100*time.Millisecond, func(sample string, attempt int, p pikPakProbeResult) {
		fields := []any{"source", source, "link_cache_hit", false, "fresh_save_candidate", fresh, "sample", sample, "mode", "readiness", "attempt", attempt}
		log.Info("PikPak CDN probe", append(fields, p.fields()...)...)
	})
}
