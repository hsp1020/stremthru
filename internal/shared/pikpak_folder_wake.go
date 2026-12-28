package shared

import (
	"context"
	"net/http"

	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
)

// A separate transport avoids sharing the selected video's CDN connection pool.
var pikPakFolderWakeHTTP = func() *http.Client {
	transport := pikPakWaitHTTP.Transport.(*http.Transport).Clone()
	return &http.Client{Transport: transport, Timeout: pikPakWaitHTTP.Timeout, CheckRedirect: pikPakWaitHTTP.CheckRedirect}
}()

func pikPakFolderWakeCallback(ctx *storecontext.Context, data *store.GenerateLinkData) func() {
	client, ok := ctx.Store.(interface {
		QueueFolderWake(string, string, string, string, pikpak.FolderWakeGET)
	})
	if !ok || data.PikPakFolderID == "" || data.PikPakFileID == "" {
		return nil
	}
	account, root, folder, file := ctx.StoreAuthToken, data.PikPakRootID, data.PikPakFolderID, data.PikPakFileID
	return func() {
		client.QueueFolderWake(account, root, folder, file, func(ctx context.Context, link string) (int, string, string) {
			if _, ok := validPikPakWaitLink(link); !ok {
				return 0, "", "invalid_url"
			}
			status, _, retry, detail := coldWakeDetailed(ctx, pikPakFolderWakeHTTP, link)
			return status, retry, detail
		})
	}
}
