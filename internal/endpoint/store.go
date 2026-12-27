package endpoint

import (
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/internal/buddy"
	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/kv"
	"github.com/MunifTanjim/stremthru/internal/peer_token"
	"github.com/MunifTanjim/stremthru/internal/server"
	"github.com/MunifTanjim/stremthru/internal/shared"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	store_util "github.com/MunifTanjim/stremthru/internal/store/util"
	store_video "github.com/MunifTanjim/stremthru/internal/store/video"
	"github.com/MunifTanjim/stremthru/internal/torrent_info"
	"github.com/MunifTanjim/stremthru/internal/torz"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
)

var addMagnetMultipartMaxMemory = util.ToBytes("512KB")

// The AIOStreams StremThru SDK uses 30s for add and 10s for other
// operations. Leave room for HTTP transport and our response envelope.
const (
	pikPakStoreAddBudget  = 25 * time.Second
	pikPakStoreReadBudget = 8 * time.Second
)

func pikPakStoreBudget(r *http.Request, ctx *storecontext.Context, budget time.Duration) (*http.Request, context.CancelFunc) {
	if ctx.Store.GetName() != store.StoreNamePikPak {
		return r, func() {}
	}
	deadline := time.Now().Add(budget)
	if rc := server.GetReqCtxFromContext(r.Context()); rc != nil && !rc.StartTime.IsZero() {
		if started := rc.StartTime.Add(budget); started.Before(deadline) {
			deadline = started
		}
	}
	work, cancel := context.WithDeadline(r.Context(), deadline)
	return r.WithContext(work), cancel
}

func pikPakStoreHasTrackBudget(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(deadline) > time.Second)
}

func pikPakStoreTimeout(ctx *storecontext.Context, err error) error {
	if ctx.Store.GetName() != store.StoreNamePikPak || !errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) {
		return err
	}
	// A definite HTTP upstream error (e.g. 401/429) retains its original
	// protocol meaning, even if reading its body took too long.
	var upstream server.StremThruError
	if errors.As(err, &upstream) && upstream.GetStatusCode() >= 400 && upstream.GetStatusCode() != http.StatusRequestTimeout {
		return err
	}
	return &server.LegacyError{Type: server.LegacyErrorTypeStore, Code: "TIMEOUT",
		Msg: "PikPak operation timed out", StatusCode: http.StatusRequestTimeout,
		StoreName: string(store.StoreNamePikPak)}
}

func getUser(ctx *storecontext.Context) (*store.User, error) {
	params := &store.GetUserParams{}
	params.APIKey = ctx.StoreAuthToken
	return ctx.Store.GetUser(params)
}

func handleStoreUser(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodGet) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	ctx := storecontext.Get(r)
	user, err := getUser(ctx)
	SendResponse(w, r, 200, user, err)
}

type AddMagnetPayload struct {
	Magnet  string `json:"magnet"`
	Torrent string `json:"torrent"`
}

func checkMagnet(r *http.Request, ctx *storecontext.Context, magnets []string, sid string, localOnly bool) (*store.CheckMagnetData, error) {
	log := server.GetReqCtx(r).Log

	basicInfoByHashCh := make(chan map[string]torrent_info.BasicInfo, 1)
	go func() {
		data, err := torrent_info.GetBasicInfoByHash(magnets)
		if err != nil {
			log.Error("failed to get basic info by hashes", "error", err)
		}
		basicInfoByHashCh <- data
	}()

	params := &store.CheckMagnetParams{}
	params.APIKey = ctx.StoreAuthToken
	params.Magnets = magnets
	params.SId = sid
	params.LocalOnly = localOnly
	if ctx.ClientIP != "" {
		params.ClientIP = ctx.ClientIP
	}
	params.IsTrustedRequest, _ = peer_token.IsValid(peer_token.ExtractFromRequest(r))
	data, err := ctx.Store.CheckMagnet(params)
	if err != nil {
		return nil, err
	}
	if data.Items == nil {
		data.Items = []store.CheckMagnetDataItem{}
	}
	basicInfoByHash := <-basicInfoByHashCh
	for i := range data.Items {
		if info, ok := basicInfoByHash[data.Items[i].Hash]; ok {
			data.Items[i].Name = info.TorrentTitle
		}
	}
	return data, err
}

type TrackMagnetPayload struct {
	TorrentInfoCategory torrent_info.TorrentInfoCategory `json:"tinfo_category"`
	TorrentInfos        []buddy.TorrentInfoInput         `json:"tinfos"`
	Cached              map[string]bool                  `json:"cached"`
}

type TrackMagnetData struct {
}

func hadleStoreMagnetsTrack(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodPost) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	ctx := storecontext.Get(r)

	log := server.GetReqCtx(r).Log

	isValidToken, err := peer_token.IsValid(peer_token.ExtractFromRequest(r))
	if err != nil {
		log.Error("failed to validate peer token", "error", err)
		SendError(w, r, err)
		return
	}
	if !isValidToken {
		shared.ErrorUnauthorized(r).Send(w, r)
		return
	}

	payload := &TrackMagnetPayload{}
	if err := shared.ReadRequestBodyJSON(r, payload); err != nil {
		SendError(w, r, err)
		return
	}

	go buddy.BulkTrackMagnet(ctx.Store, payload.TorrentInfos, payload.Cached, payload.TorrentInfoCategory, ctx.StoreAuthToken)

	SendResponse(w, r, 202, &TrackMagnetData{}, nil)
}

func handleStoreMagnetsCheck(w http.ResponseWriter, r *http.Request) {
	if shared.IsMethod(r, http.MethodPost) {
		hadleStoreMagnetsTrack(w, r)
		return
	}

	if !shared.IsMethod(r, http.MethodGet) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	queryParams := r.URL.Query()
	magnet, ok := queryParams["magnet"]
	if !ok {
		shared.ErrorBadRequest(r, "missing magnet").Send(w, r)
		return
	}

	magnets := []string{}
	for _, m := range magnet {
		magnets = append(magnets, strings.FieldsFunc(m, func(r rune) bool {
			return r == ','
		})...)
	}

	rCtx := server.GetReqCtx(r)
	rCtx.ReqQuery.Set("magnet", "..."+strconv.Itoa(len(magnets))+" items...")

	if len(magnets) == 0 {
		shared.ErrorBadRequest(r, "missing magnet").Send(w, r)
		return
	}

	if len(magnets) > 500 {
		shared.ErrorBadRequest(r, "too many magnets, max allowed 500").Send(w, r)
		return
	}

	sid := queryParams.Get("sid")

	ctx := storecontext.Get(r)
	data, err := checkMagnet(r, ctx, magnets, sid, queryParams.Get("local_only") != "")
	SendResponse(w, r, 200, data, err)
}

func listMagnets(ctx *storecontext.Context, r *http.Request) (*store.ListMagnetsData, error) {
	queryParams := r.URL.Query()
	limit, err := GetQueryInt(queryParams, "limit", 100)
	if err != nil {
		return nil, shared.ErrorBadRequest(r, err.Error())
	}
	if limit > 500 {
		limit = 500
	}
	offset, err := GetQueryInt(queryParams, "offset", 0)
	if err != nil {
		return nil, shared.ErrorBadRequest(r, err.Error())
	}

	params := &store.ListMagnetsParams{
		Limit:    limit,
		Offset:   offset,
		ClientIP: ctx.ClientIP,
	}
	params.APIKey = ctx.StoreAuthToken
	if ctx.Store.GetName() == store.StoreNamePikPak {
		params.Context = r.Context()
		params.StoreAPI = true
	}
	data, err := ctx.Store.ListMagnets(params)

	if err == nil {
		if data.Items == nil {
			data.Items = []store.ListMagnetsDataItem{}
		}
		go store_util.RecordTorrentInfoFromListMagnets(ctx.Store.GetName().Code(), data.Items)
	}

	return data, err
}

func handleStoreMagnetsList(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodGet) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	ctx := storecontext.Get(r)
	r, cancel := pikPakStoreBudget(r, ctx, pikPakStoreReadBudget)
	defer cancel()
	data, err := listMagnets(ctx, r)
	SendResponse(w, r, 200, data, pikPakStoreTimeout(ctx, err))
}

func addMagnet(r *http.Request, ctx *storecontext.Context, magnet string, torrent *multipart.FileHeader) (*store.AddMagnetData, error) {
	params := &store.AddMagnetParams{}
	if ctx.Store.GetName() == store.StoreNamePikPak {
		params.Context = r.Context()
		params.StoreAPI = true
	}
	ctx.BindPlaybackTiming(&params.Ctx)
	params.APIKey = ctx.StoreAuthToken
	params.Magnet = magnet
	if ctx.ClientIP != "" {
		params.ClientIP = ctx.ClientIP
	}
	if torrent != nil {
		params.Torrent = torrent
		if _, _, err := params.GetTorrentMeta(); err != nil {
			e := shared.ErrorBadRequest(nil, "invalid torrent file").WithCause(err)
			return nil, e
		}
	}
	data, err := ctx.Store.AddMagnet(params)
	if ctx.Store.GetName() != store.StoreNamePikPak || pikPakStoreHasTrackBudget(r.Context()) {
		torz.TrackAddMagnet(ctx, magnet, data, err)
	}
	return data, err
}

func handleStoreMagnetAdd(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodPost) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	log := server.GetReqCtx(r).Log

	ctx := storecontext.Get(r)
	r, cancel := pikPakStoreBudget(r, ctx, pikPakStoreAddBudget)
	defer cancel()
	defer shared.BeginPikPakPlayback(r, ctx, "api_add_magnet")()
	var data *store.AddMagnetData
	var err error
	contentType := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(contentType, "application/json"):
		payload := &AddMagnetPayload{}
		if err := shared.ReadRequestBodyJSON(r, payload); err != nil {
			SendError(w, r, err)
			return
		}

		if payload.Magnet == "" && payload.Torrent == "" {
			shared.ErrorBadRequest(r, "missing magnet link").Send(w, r)
			return
		}

		ctx := storecontext.Get(r)

		if payload.Magnet != "" {
			data, err = addMagnet(r, ctx, payload.Magnet, nil)
		} else if payload.Torrent != "" {
			opts := &shared.FetchTorrentFileOptions{SkipCache: true, Log: log}
			if ctx.Store.GetName() == store.StoreNamePikPak {
				opts.Context = r.Context()
				opts.Unshared = true
			}
			magnet, fileHeader, fetchErr := shared.FetchTorrentFile(payload.Torrent, opts)
			if fetchErr != nil {
				if mapped, ok := pikPakStoreTimeout(ctx, fetchErr).(*server.LegacyError); ok && mapped.Code == "TIMEOUT" {
					SendError(w, r, mapped)
					return
				}
				shared.ErrorBadRequest(r, "unable to fetch torrent file").WithCause(fetchErr).Send(w, r)
				return
			}
			if magnet != "" {
				data, err = addMagnet(r, ctx, magnet, nil)
			} else {
				data, err = addMagnet(r, ctx, "", fileHeader)
			}
		}

	case strings.Contains(contentType, "multipart/form-data"):
		r.Body = http.MaxBytesReader(w, r.Body, config.Torz.TorrentFileMaxSize)
		if err := r.ParseMultipartForm(addMagnetMultipartMaxMemory); err != nil {
			SendError(w, r, err)
			return
		}

		var fileHeader *multipart.FileHeader
		if r.MultipartForm.File != nil {
			fileHeaders := r.MultipartForm.File["torrent"]
			if len(fileHeaders) == 0 {
				shared.ErrorBadRequest(r, "missing torrent file").Send(w, r)
				return
			}
			if len(fileHeaders) > 1 {
				shared.ErrorBadRequest(r, "multiple torrent files provided").Send(w, r)
				return
			}
			fileHeader = fileHeaders[0]
		}

		ctx := storecontext.Get(r)
		data, err = addMagnet(r, ctx, "", fileHeader)

	default:
		shared.ErrorUnsupportedMediaType(r).Send(w, r)
		return
	}

	if err == nil && data != nil {
		ctx.PlaybackTiming.SetOutcome("magnet_" + string(data.Status))
		data.Hash = strings.ToLower(data.Hash)
		if data.Files == nil {
			data.Files = []store.MagnetFile{}
		}
	}
	SendResponse(w, r, 201, data, pikPakStoreTimeout(ctx, err))
}

func handleStoreMagnets(w http.ResponseWriter, r *http.Request) {
	if shared.IsMethod(r, http.MethodGet) {
		handleStoreMagnetsList(w, r)
		return
	}

	if shared.IsMethod(r, http.MethodPost) {
		handleStoreMagnetAdd(w, r)
		return
	}

	shared.ErrorMethodNotAllowed(r).Send(w, r)
}

func getMagnet(r *http.Request, ctx *storecontext.Context, magnetId string) (*store.GetMagnetData, error) {
	params := &store.GetMagnetParams{}
	if ctx.Store.GetName() == store.StoreNamePikPak {
		params.Context = r.Context()
	}
	ctx.BindPlaybackTiming(&params.Ctx)
	params.APIKey = ctx.StoreAuthToken
	params.Id = magnetId
	if ctx.ClientIP != "" {
		params.ClientIP = ctx.ClientIP
	}
	data, err := ctx.Store.GetMagnet(params)
	if err == nil && (ctx.Store.GetName() != store.StoreNamePikPak || pikPakStoreHasTrackBudget(r.Context())) {
		buddy.TrackMagnet(ctx.Store, data.Hash, data.Name, data.Size, data.Private, data.Files, "", data.Status != store.MagnetStatusDownloaded, ctx.StoreAuthToken)
	}
	return data, err
}

func handleStoreMagnetGet(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodGet) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	magnetId := r.PathValue("magnetId")
	if magnetId == "" {
		shared.ErrorBadRequest(r, "missing magnetId").Send(w, r)
		return
	}

	ctx := storecontext.Get(r)
	r, cancel := pikPakStoreBudget(r, ctx, pikPakStoreReadBudget)
	defer cancel()
	defer shared.BeginPikPakPlayback(r, ctx, "api_get_magnet")()
	data, err := getMagnet(r, ctx, magnetId)
	if err == nil && data != nil {
		ctx.PlaybackTiming.SetOutcome("magnet_" + string(data.Status))
		data.Hash = strings.ToLower(data.Hash)
	}
	SendResponse(w, r, 200, data, pikPakStoreTimeout(ctx, err))
}

func removeMagnet(ctx *storecontext.Context, magnetId string) (*store.RemoveMagnetData, error) {
	params := &store.RemoveMagnetParams{}
	params.APIKey = ctx.StoreAuthToken
	params.Id = magnetId
	return ctx.Store.RemoveMagnet(params)
}

func handleStoreMagnetRemove(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodDelete) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	magnetId := r.PathValue("magnetId")
	if magnetId == "" {
		shared.ErrorBadRequest(r, "missing magnetId").Send(w, r)
		return
	}

	ctx := storecontext.Get(r)
	data, err := removeMagnet(ctx, magnetId)
	SendResponse(w, r, 200, data, err)
}

func handleStoreMagnet(w http.ResponseWriter, r *http.Request) {
	if shared.IsMethod(r, http.MethodGet) {
		handleStoreMagnetGet(w, r)
		return
	}

	if shared.IsMethod(r, http.MethodDelete) {
		handleStoreMagnetRemove(w, r)
		return
	}

	shared.ErrorMethodNotAllowed(r).Send(w, r)
}

type GenerateLinkPayload struct {
	Link string `json:"link"`
}

func tryPikPakWaitLink(ctx *storecontext.Context, lockedLink string, data *store.GenerateLinkData, err error) *store.GenerateLinkData {
	if ctx.Store.GetName() != store.StoreNamePikPak || !errors.Is(err, shared.ErrPikPakColdMediaNotReady) || data == nil {
		return nil
	}
	if waitURL, ok := shared.IssuePikPakWaitURL(ctx.StoreAuthToken, lockedLink, data.Link); ok {
		return &store.GenerateLinkData{Link: waitURL}
	}
	return nil
}

func handleStoreLinkGenerate(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodPost) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	payload := &GenerateLinkPayload{}
	err := shared.ReadRequestBodyJSON(r, payload)
	if err != nil {
		SendError(w, r, err)
		return
	}

	ctx := storecontext.Get(r)
	r, cancel := pikPakStoreBudget(r, ctx, pikPakStoreReadBudget)
	defer cancel()
	defer shared.BeginPikPakPlayback(r, ctx, "api_generate_link")()
	link, err := shared.GenerateStoreAPIStremThruLink(r, ctx, payload.Link, "")
	waitIssued := false
	if waitLink := tryPikPakWaitLink(ctx, payload.Link, link, err); waitLink != nil {
		link = waitLink
		err = nil
		waitIssued = true
		ctx.PlaybackTiming.SetOutcome("wait_url")
		w.Header().Set("Cache-Control", "private, no-store")
	}
	if ctx.Store.GetName() == store.StoreNamePikPak && errors.Is(err, shared.ErrPikPakMediaNotReady) {
		// Store API clients (including AIOStreams) map TIMEOUT to the
		// downloading notice. Do not convert unrelated failures or retry here.
		link = nil
		err = &server.LegacyError{
			Type:       server.LegacyErrorTypeStore,
			Code:       "TIMEOUT",
			Msg:        shared.ErrPikPakMediaNotReady.Error(),
			StatusCode: http.StatusRequestTimeout,
			StoreName:  string(store.StoreNamePikPak),
		}
	}
	if err == nil && link != nil && !waitIssued {
		ctx.PlaybackTiming.SetOutcome("link_ready")
		go torz.TryQueueMediaInfoProbe(ctx, payload.Link, link)
	}
	SendResponse(w, r, 200, link, pikPakStoreTimeout(ctx, err))
}

type contentProxyConnection struct {
	IP   string `json:"ip"`
	Link string `json:"link"`
}

var contentProxyConnectionStore = kv.NewKVStore[contentProxyConnection](&kv.KVStoreConfig{
	Type: "cproxyconn",
})

func handleStatic(w http.ResponseWriter, r *http.Request) {
	if !shared.IsMethod(r, http.MethodGet) && !shared.IsMethod(r, http.MethodHead) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	video := r.PathValue("video")

	if err := store_video.Serve(video, w, r); err != nil {
		SendError(w, r, err)
	}
}

// The player has the opaque bearer capability, not the Store API credentials.
func handlePikPakWait(w http.ResponseWriter, r *http.Request) {
	handlePikPakWaitWith(w, r, shared.ResolvePikPakWait, shared.PikPakWaitNoticeURL)
}

func handlePikPakWaitWith(w http.ResponseWriter, r *http.Request,
	resolve func(context.Context, string, string) (string, shared.PikPakWaitStatus), notice func() string) {
	if rc := server.GetReqCtxFromContext(r.Context()); rc != nil {
		// The bearer and arbitrary request input must never enter HTTP logs.
		rc.NoRequestLog = true
		rc.ReqPath = "/v0/store/_/pikpak-wait/{capability}"
		rc.ReqQuery = nil
	}
	w.Header().Set("Cache-Control", "private, no-store, max-age=0")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !shared.PikPakWaitEnabled() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	link, status := resolve(r.Context(), r.PathValue("capability"), r.Header.Get("Range"))
	switch status {
	case shared.PikPakWaitTimedOut:
		link = notice()
		if link == "" {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
	case shared.PikPakWaitReady:
		// Never transfer media contents through this endpoint.
	case shared.PikPakWaitCanceled:
		w.WriteHeader(http.StatusRequestTimeout)
		return
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// 307 retains the player's method and Range semantics. Write no HTML
	// response containing the signed location; it appears only in Location.
	w.Header().Set("Location", link)
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func AddStoreEndpoints(mux *http.ServeMux) {
	withCors := server.Middleware(shared.EnableCORS)
	withStore := server.Middleware(StoreContext, RequireStore)

	mux.HandleFunc("/v0/store/user", withStore(handleStoreUser))

	if config.Feature.HasTorz() {
		mux.HandleFunc("/v0/store/magnets", withStore(handleStoreMagnets))
		mux.HandleFunc("/v0/store/magnets/check", withStore(handleStoreMagnetsCheck))
		mux.HandleFunc("/v0/store/magnets/{magnetId}", withStore(handleStoreMagnet))
		mux.HandleFunc("/v0/store/link/generate", withStore(handleStoreLinkGenerate))
	}

	mux.HandleFunc("/v0/store/_/static/{video}", withCors(handleStatic))
	mux.HandleFunc("/v0/store/_/pikpak-wait/{capability}", handlePikPakWait)
}
