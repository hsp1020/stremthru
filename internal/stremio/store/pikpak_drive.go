package stremio_store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/shared"
	"github.com/MunifTanjim/stremthru/internal/torrent_info"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
	"github.com/MunifTanjim/stremthru/stremio"
)

var resolveStore = shared.GetStore
var resolveStoreByCode = shared.GetStoreByCode

type pikPakDriveStore interface {
	DriveFolders(store.Ctx) ([]pikpak.DriveFolder, error)
	DriveCatalog(store.Ctx, string, bool, uint64) ([]pikpak.DriveCatalogItem, uint64, error)
	DriveFolderContent(store.Ctx, string, string) (*store.GetMagnetData, error)
	ValidateDrivePlayback(store.Ctx, string, string, string) error
	ClearDriveCatalog(store.Ctx)
}

func isPikPakDriveAuthError(err error) bool {
	var e core.StremThruError
	return errors.As(err, &e) && (e.GetStatusCode() == http.StatusUnauthorized || e.GetStatusCode() == http.StatusForbidden || e.GetError().Code == core.ErrorCodeUnauthorized)
}
func setPikPakCatalogCacheControl(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, max-age=5")
}
func addPikPakFolderCatalogs(r *http.Request, s store.Store, token, code string, hide bool, catalogs *[]stremio.Catalog, prefixes *[]string) {
	drive, ok := s.(pikPakDriveStore)
	if !ok {
		return
	}
	folders, err := drive.DriveFolders(store.Ctx{APIKey: token, Context: r.Context()})
	if err != nil {
		return
	}
	for _, folder := range folders {
		folderCode := code + "-folder-" + hex.EncodeToString([]byte(folder.ID))
		catalog := getManifestCatalog(folderCode, hide)
		catalog.Name = folder.Name + " PP"
		*catalogs = append(*catalogs, catalog)
		*prefixes = append(*prefixes, getIdPrefix(folderCode))
	}
}

type cachedPikPakCatalog struct {
	Revision uint64
	Items    []CachedCatalogItem
}

var pikPakCatalogCache = cache.NewLRUCache[cachedPikPakCatalog](&cache.CacheConfig{Name: "stremio:store:pikpak:drive-catalog", MaxSize: 128, Lifetime: 15 * time.Minute})

func pikPakCatalogKey(code, token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token+"\x00"+code)))
}

func clearPikPakCatalogCaches(token, code string) {
	for _, c := range []string{"pp", "pp-webdl", "st-pp", "st-pp-webdl", code} {
		pikPakCatalogCache.Remove(pikPakCatalogKey(c, token))
		catalogCache.Remove(getCatalogCacheKey(c, token))
	}
	// Other folder keys are invalidated by the account index's new revision
	// on the forced complete walk, no cross-account eviction.
}

// Parse descriptions without logging private filenames when parsing fails.
func pikPakDriveDescription(hash, name string) string {
	description := ""
	if hash != "" {
		description = "[ 🧲 " + hash + " ]"
	}
	if pt, e := util.ParseTorrentTitle(name); e == nil {
		description = getMetaPreviewDescription(description, pt, false)
	}
	if description == "" {
		return name
	}
	return description
}

func getPikPakDriveCatalog(s store.Store, token string, idr *ParsedId) ([]CachedCatalogItem, error) {
	drive, ok := s.(pikPakDriveStore)
	if !ok || s.GetName() != store.StoreNamePikPak {
		return nil, fmt.Errorf("PikPak drive catalog unavailable")
	}
	code := idr.getStoreCode()
	key := pikPakCatalogKey(code, token)
	var old cachedPikPakCatalog
	pikPakCatalogCache.Get(key, &old)
	entries, revision, err := drive.DriveCatalog(store.Ctx{APIKey: token}, idr.folderID, idr.isWebDL, old.Revision)
	if err != nil {
		return nil, err
	}
	if old.Revision != 0 && revision == old.Revision {
		// Catalog responses add poster/background and must not mutate cached
		// slices shared by concurrent requests.
		return append([]CachedCatalogItem(nil), old.Items...), nil
	}
	items := make([]CachedCatalogItem, 0, len(entries))
	prefix := getIdPrefix(code)
	tInfo := []torrent_info.TorrentInfoInsertData{}
	for _, f := range entries {
		description := pikPakDriveDescription(f.Hash, f.Name)
		if f.Hash != "" {
			if idr.folderID == "" && !idr.isWebDL {
				tInfo = append(tInfo, torrent_info.TorrentInfoInsertData{Hash: f.Hash, TorrentTitle: f.Name, Size: f.Size, Source: torrent_info.TorrentInfoSource(store.StoreCodePikPak)})
			}
		}
		if f.Folder && idr.folderID != "" {
			description = "📁 " + strings.TrimSpace(description)
		}
		items = append(items, CachedCatalogItem{MetaPreview: stremio.MetaPreview{Id: prefix + f.ID, Type: ContentTypeOther, Name: f.Name, Description: description, PosterShape: stremio.MetaPosterShapePoster}, Hash: f.Hash})
	}
	if len(tInfo) > 0 {
		go torrent_info.Upsert(tInfo, "", true)
	}
	pikPakCatalogCache.Add(key, cachedPikPakCatalog{Revision: revision, Items: items})
	return append([]CachedCatalogItem(nil), items...), nil
}
