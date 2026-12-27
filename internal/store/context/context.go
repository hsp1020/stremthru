package storecontext

import (
	"context"
	"net/http"

	"github.com/MunifTanjim/stremthru/store"
)

type contextKey struct{}

type Context struct {
	Store             store.Store
	StoreAuthToken    string
	IsProxyAuthorized bool
	ProxyAuthUser     string
	ProxyAuthPassword string
	ClientIP          string                // optional
	PlaybackTiming    *store.PlaybackTiming // PikPak diagnostics only
}

func Set(r *http.Request) *http.Request {
	ctx := context.WithValue(r.Context(), contextKey{}, &Context{})
	return r.WithContext(ctx)
}

func Get(r *http.Request) *Context {
	return r.Context().Value(contextKey{}).(*Context)
}

// BindPlaybackTiming adds only diagnostic context values, preserving the
// operation's existing cancellation and deadline behavior.
func (ctx *Context) BindPlaybackTiming(params *store.Ctx) {
	if ctx.PlaybackTiming != nil {
		params.Context = store.WithPlaybackTiming(params.GetContext(), ctx.PlaybackTiming)
	}
}
