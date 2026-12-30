package play

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/metrics"
	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// packagedFile is the file rel of the package the request r is served from
// — its item's, pinned by the session's v= (resolve.go) — and the retry to
// serve it with should it be missing there: the item resolved once more (a
// version removed after its grace, an answer katalog-api has changed since)
// and the file in the folder answered then; "" when that is the same folder.
// path is "" when the item has no package to serve, err set when katalog-api
// could not say (packagedError).
func (h *HLSHandler) packagedFile(r *http.Request, rel ...string) (path string, retry func() (string, error), err error) {
	itemID := chi.URLParam(r, "itemId")
	pin := r.URL.Query().Get("v")
	p, _, err := h.Packages.itemPackage(r.Context(), itemID, pin, false)
	if err != nil || p == nil {
		if errors.Is(err, catalog.ErrNotFound) {
			err = nil
		}
		return "", nil, err
	}
	caps := capsOf(r)
	if tall, err := tallFile(r.Context(), p, caps, rel); err != nil {
		return "", nil, err
	} else if tall {
		return "", nil, errTaller
	}
	return p.path(rel...), func() (string, error) {
		h.Packages.forgetComplete(p.dir)
		again, _, err := h.Packages.itemPackageAgain(r.Context(), itemID, pin, false)
		if unread(err) {
			return "", err
		}
		if err != nil || again == nil || again.dir == p.dir {
			return "", unheard(err)
		}
		if tall, err := tallFile(r.Context(), again, caps, rel); tall || err != nil {
			return "", err
		}
		return again.path(rel...), nil
	}, nil
}

// packagedError answers a packaged request there is no path for: 403 for a
// rendition over the request's limit; else one katalog-api could not resolve
// (down, nothing cached of the item): 502, which players retry, where a file
// that is not there is a 404. A root that did not answer is 503 (away.go).
func packagedError(w http.ResponseWriter, err error) {
	if errors.Is(err, errTaller) {
		refuseTaller(w)
		return
	}
	log.Printf("resolve: %v", err)
	if answeredAway(w, err) {
		return
	}
	if unread(err) {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}
	http.Error(w, "catalog unavailable", http.StatusBadGateway)
}

// packagedPlayableBy reports whether at least one packaged video
// rendition of mf is HARDWARE-playable on the client: it uses a codec the
// client says it can decode AND its frame height is within the device's
// HW decoder ceiling for that codec family (caps.VideoMaxHeight). A
// package from before renditions.json has a single video rendition
// (HEVC for everything post-2024), so an item the client can't HW-decode
// — wrong codec, OR right codec but the package is 4K and the device's
// HEVC decoder tops out at 1080 — falls through to the on-demand libx264
// transcode ladder (which can downscale) instead of silently dropping
// to the device's software decoder, which on tablets like the SM-T500
// plays 4K HEVC unwatchably slowly. A ladder package plays when one of
// its rungs does; serveLadder then serves the client those rungs.
//
// The height gate is: VideoMaxHeight has no entry for the codec family,
// OR the entry is 0 (no limit), OR rendition.Height <= the entry. A
// rendition that clears the codec check but busts the height ceiling is
// NOT HW-playable; if NO rendition is HW-playable we return false so
// the master/playlist paths fall through to the transcode ladder.
//
// Returns true when the manifest could not be read (mf nil) so we don't
// 404 the player just because we couldn't introspect renditions.
func packagedPlayableBy(mf *pkgmanifest.Manifest, caps Caps) bool {
	if caps.nothingLeft { // the limit leaves its master no variant
		return false
	}
	if mf == nil || len(mf.Renditions.Video) == 0 {
		return true
	}
	for _, v := range mf.Renditions.Video {
		if !caps.fitsRung(videoRenditionID(v), v.Width, v.Height) {
			continue
		}
		fam := codecFamily(v.Codec)
		if fam == "" {
			// Unknown codec string — assume playable rather than
			// black-screen the user on a parse miss. No height gate
			// applies because we have no family to look the cap up under.
			return true
		}
		if !videoFamilyOK(fam, caps) {
			continue
		}
		// Codec is supported. Apply the per-family HW height ceiling: an
		// absent entry, a 0 entry, or a rendition no taller than the cap
		// is HW-playable. A rendition taller than the device's HW ceiling
		// for its codec is not — keep scanning in case another rendition
		// (a future fallback rung) fits, otherwise we fall through.
		if maxH := caps.VideoMaxHeight[fam]; maxH > 0 && v.Height > maxH {
			continue
		}
		return true
	}
	return false
}

// codecFamily reduces a master.m3u8-style codec string (avc1.640028,
// hvc1.1.6.L120.B0, hev1.1.6.L120.B0, vp09.00.10.08, av01.0.05M.08)
// to a stable family key matching ParseCaps tokens.
func codecFamily(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	switch {
	case strings.HasPrefix(c, "avc1") || strings.HasPrefix(c, "h264"):
		return "h264"
	case strings.HasPrefix(c, "hvc1") || strings.HasPrefix(c, "hev1") || strings.HasPrefix(c, "hevc") || strings.HasPrefix(c, "h265"):
		return "hevc"
	case strings.HasPrefix(c, "vp09") || strings.HasPrefix(c, "vp9"):
		return "vp9"
	case strings.HasPrefix(c, "av01") || strings.HasPrefix(c, "av1"):
		return "av1"
	}
	return ""
}

// playlistCache memoises the URI-rewritten m3u8 bodies for master and
// per-rendition playlists. The hot path here used to ReadFile + run
// the rewriteM3U8URIs scanner on every request, but the source files
// are static for the life of the package and the only per-request
// variable is the query string (used by rewriteM3U8URIs). Cache by
// (path, query) keyed on file mtime so repackages still get fresh
// content without a pod restart.
//
// The key holds no per-session part: the values of the session's
// parameters (sessionParams — its stream token, its start time) are marks
// in the key and in the cached body, filled in on every serve, so one entry
// serves every session of a playlist and the cache grows with the playlists
// played, not with the sessions. It holds playlistCacheBudget bytes at most,
// the least recently served dropped first, and the sweeper drops what was
// not served for its maxAge (pruneServeCaches).
type playlistCacheEntry struct {
	body      []byte // its URIs carrying the query with the session's values marked
	etag      string // of body as cached; the one served is sessionETag's
	mtime     time.Time
	lastTouch atomic.Int64 // unix nanos
}

var playlistCache sync.Map // map[playlistKey]*playlistCacheEntry

// playlistCacheBudget caps the bytes of the bodies playlistCache holds: a
// rendition playlist of a two-hour title is some 280 KB, so a few hundred
// of them. (A variable for the tests.)
var playlistCacheBudget int64 = 128 << 20

var (
	playlistCacheBytes atomic.Int64
	playlistCacheMu    sync.Mutex
)

// playlistVariants is, by path and query, the variant of the playlist
// cached last (servePlaylistCachedVariant), whose entry the next variant's
// replaces.
var playlistVariants sync.Map // map[variantBase]string

// servePlaylistCached reads + rewrites + caches an m3u8 file, its URIs
// carrying the request's query, then serves it with an ETag and a short
// max-age so browser revisits short-circuit at the cache layer. retry, when
// set, finds the file anew should it be missing (packagedFile).
func servePlaylistCached(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error)) {
	servePlaylistCachedTransform(w, r, path, r.URL.RawQuery, retry, nil)
}

// servePlaylistCachedTransform is servePlaylistCached with the query its
// URIs carry and an optional post-rewrite transform applied to the playlist
// body before it's cached and served. Used for the packaged master: the
// client's share of a ladder, and VIDEO-RANGE on HDR titles whose master
// lacks it. The transform runs once per (path, query) cache miss; cache hits
// serve the already-transformed body. It returns the body served (also on a
// 304), nil when there is none.
func servePlaylistCachedTransform(w http.ResponseWriter, r *http.Request, path, query string, retry func() (string, error), transform func(string) string) []byte {
	return servePlaylistCachedVariant(w, r, path, query, retry, "", transform)
}

// servePlaylistCachedVariant is servePlaylistCachedTransform, its cache entry
// kept apart by variant as well: what else than the playlist's own bytes and
// the query its transform's output depends on (serveRenditionPlaylist: the
// version of the init segment it names).
func servePlaylistCachedVariant(w http.ResponseWriter, r *http.Request, path, query string, retry func() (string, error), variant string, transform func(string) string) []byte {
	path, st, err := statFound(r.Context(), path, retry)
	if err != nil {
		mediaError(w, err, "playlist not found")
		return nil
	}
	// The key holds the query so different ?caps=…/?q=… rewrites stay
	// distinct, its session's values marked (templateQuery) so every session
	// shares the entry. Cap at the lifetime of the file mtime — different
	// mtime = different entry, so a repackage shows up.
	marked, values, keep := templateQuery(query)
	if !keep {
		// served as before, rewritten whole, and kept by no cache
		e, _, err := loadPackaged(r.Context(), path, st.ModTime())
		if err != nil {
			mediaError(w, err, "playlist not found")
			return nil
		}
		body := rewriteM3U8URIs(string(e.bytes), query)
		if transform != nil {
			body = transform(body)
		}
		out := []byte(body)
		sum := sha1.Sum(out)
		return servePlaylistBody(w, r, out, nil, `"`+hex.EncodeToString(sum[:])+`"`)
	}
	cacheKey := playlistKey{path, marked, variant}
	if v, ok := playlistCache.Load(cacheKey); ok {
		if e := v.(*playlistCacheEntry); e.mtime.Equal(st.ModTime()) {
			e.lastTouch.Store(time.Now().UnixNano())
			return servePlaylistBody(w, r, e.body, values, e.etag)
		}
	}
	// Route the raw read through packagedCache so a Zap warm
	// (which writes the m3u8 bytes there via warmPackagedFile)
	// actually skips the NFS read on the first per-query miss.
	// playlistCache is keyed by (path, query) and every distinct
	// stream-token query is a fresh miss; without this fall-through
	// every first-fetch of a freshly-cached playlist would still hit
	// NFS and the warm-pool buys nothing for the playlist leg.
	e, _, err := loadPackaged(r.Context(), path, st.ModTime())
	if err != nil {
		mediaError(w, err, "playlist not found")
		return nil
	}
	body := rewriteM3U8URIs(string(e.bytes), marked)
	if transform != nil {
		body = transform(body)
	}
	out := []byte(body)
	sum := sha1.Sum(out)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	storePlaylist(cacheKey, &playlistCacheEntry{body: out, etag: etag, mtime: e.mtime})
	if variant != "" {
		// the entry of the variant before (an init's version, a record,
		// before it changed) is never asked for again: drop it
		base := variantBase{path, marked}
		if prev, loaded := playlistVariants.Swap(base, variant); loaded && prev.(string) != variant {
			dropPlaylist(playlistKey{path, marked, prev.(string)})
		}
	}
	return servePlaylistBody(w, r, out, values, etag)
}

// servePlaylistBody serves a playlist's cached body filled with its
// session's values, with the session's ETag (sessionETag of etag, the cached
// body's), a 304 to a request that holds it already, decided before the body
// is filled. It returns the body served; on a 304, the cached body, whose
// URIs name the same paths.
func servePlaylistBody(w http.ResponseWriter, r *http.Request, cached []byte, values []string, etag string) []byte {
	etag = sessionETag(etag, values)
	// What a person is listed follows their credential: at one address a
	// cache keeps it for that credential's header alone, renewed as fetched.
	w.Header().Add("Vary", "Authorization")
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return cached
	}
	body := fillQuery(cached, values)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Set("ETag", etag)
	_, _ = w.Write(body)
	return body
}

// recordVariant is the variant of a master's entry: the identity of the
// package's record its body was built from (its modification time and a
// hash of its bytes, as read), "none" when there was none to read.
func recordVariant(mf *pkgmanifest.Manifest) string {
	if mf == nil || mf.Stamp == "" {
		return "record=none"
	}
	return "record=" + mf.Stamp
}

// servePackagedMaster serves the master of the package p as the client may
// play it (serveLadder: one codec family at the heights its decoder takes,
// the audio groups it decodes, or the one rung ?q= names), with every
// rendition URI rewritten to carry the inbound query string. Without the
// rewrite the player would resolve `v0/playlist.m3u8` against the master's
// URL and drop `?stream=…`, leaving subsequent rendition fetches
// unauthenticated. A library version's master adds v=<versionId>
// (pinnedQuery), which pins the session to that version: a newer one
// superseding it meanwhile, the session ends on the bytes it started on. A
// master with one video rendition and one audio group is served as
// packaged. Every variant served is named (NAME) as /play/info's qualities
// name the rungs: "Original" for a rung the package's record says is the
// original's own stream copied (originalRungs), else by its rung's frame
// (nameVariants).
//
// Off the request path it warms the variant the client starts on (the
// served master's first variant and its audio rendition): their media
// playlists and init segments, and with ?t=<sec> the segments from there.
// Not the other rungs or audio groups — a ladder's other renditions are
// bytes no player asked for — and no segments without t, since the player
// may start anywhere (a resume, a Zap card's midpoint).
func (h *HLSHandler) servePackagedMaster(w http.ResponseWriter, r *http.Request, p *pkgDir, mf *pkgmanifest.Manifest) {
	caps := capsOf(r).of(r.Context(), p, mf)
	if caps.away != nil {
		packagedError(w, caps.away)
		return
	}
	q := r.URL.Query().Get("q")
	// An older shaka didn't emit VIDEO-RANGE, so a packaged HDR HEVC
	// rendition is mis-signalled as SDR and HDR displays never engage HDR
	// mode. The package manifest carries a per-rendition HDR flag from a
	// LOCAL file (no OIDC bearer needed — unlike re-resolving the source via
	// katalog-api, which this stream-token'd path can't do), so stamp
	// VIDEO-RANGE onto the variant lines that lack it when the package has
	// any HDR rendition.
	var videoRange func(string) string
	if manifestHasHDR(mf) {
		videoRange = injectVideoRangeTransform(mf)
	}
	// the body is built from the record too: its identity is the variant
	served := servePlaylistCachedVariant(w, r, p.path("hls", "master.m3u8"), pinnedQuery(r.URL.RawQuery, p.versionID), nil, recordVariant(mf), func(body string) string {
		if videoRange != nil {
			body = videoRange(body)
		}
		return nameVariants(serveLadder(toldMaster(body), caps, q, twinsOf(mf)).body, originalRungs(mf))
	})
	if served == nil {
		return
	}
	start := ladderStart(string(served))
	tSec, segments := -1.0, false
	if v := r.URL.Query().Get("t"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
			tSec, segments = n, true
		}
	}
	h.warm(func() { warmStart(p, start, tSec, segments) })
}

// pinnedQuery is the query the master of version versionID writes onto its
// URIs: the request's, any v= it had replaced by v=<versionID>, so every
// playlist and segment request of the session names the version it plays
// (resolve.go). The other parameters stay as they came, byte for byte. A
// package from before the library has no version: the query as it came.
func pinnedQuery(raw, versionID string) string {
	if versionID == "" {
		return raw
	}
	var out []string
	for _, kv := range strings.Split(raw, "&") {
		if kv != "" && kv != "v" && !strings.HasPrefix(kv, "v=") {
			out = append(out, kv)
		}
	}
	return strings.Join(append(out, "v="+url.QueryEscape(versionID)), "&")
}

// goWarm runs a cache warm off the request path. Tests run it in place.
var goWarm = func(f func()) {
	go func() {
		// A warm is off every request's path: a panic in one is logged with
		// its stack, not the end of the process.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("a warm panicked: %v\n%s", r, debug.Stack())
			}
		}()
		f()
	}()
}

// manifestHasHDR reports whether any packaged video rendition is HDR.
func manifestHasHDR(mf *pkgmanifest.Manifest) bool {
	if mf == nil {
		return false
	}
	for _, v := range mf.Renditions.Video {
		if v.HDR {
			return true
		}
	}
	return false
}

// injectVideoRangeTransform returns a playlist transform that appends a
// VIDEO-RANGE attribute to each #EXT-X-STREAM-INF line, keyed by the rendition
// the variant points at: PQ for an HDR rendition, SDR otherwise. The package
// manifest records HDR only as a bool, so HDR maps to PQ (HDR10 — the common
// case); a HLG title would be a rare mislabel, and the display still reads the
// true transfer curve from the stream's own colr/SEI. Lines that already carry
// VIDEO-RANGE are left untouched.
func injectVideoRangeTransform(mf *pkgmanifest.Manifest) func(string) string {
	hdr := make(map[string]bool, len(mf.Renditions.Video))
	for _, v := range mf.Renditions.Video {
		hdr[v.ID] = v.HDR
	}
	return func(body string) string {
		lines := strings.Split(body, "\n")
		for i := range lines {
			if !strings.HasPrefix(lines[i], "#EXT-X-STREAM-INF:") || strings.Contains(lines[i], "VIDEO-RANGE=") {
				continue
			}
			// The variant URI is the next non-empty, non-comment line; its
			// first path segment is the rendition id (e.g. "v0/playlist.m3u8").
			rendID := ""
			for j := i + 1; j < len(lines); j++ {
				t := strings.TrimSpace(lines[j])
				if t == "" || strings.HasPrefix(t, "#") {
					continue
				}
				if k := strings.IndexByte(t, '/'); k >= 0 {
					t = t[:k]
				}
				rendID = t
				break
			}
			vr := "SDR"
			if hdr[rendID] {
				vr = "PQ"
			}
			line, cr := lines[i], ""
			if strings.HasSuffix(line, "\r") {
				line, cr = strings.TrimSuffix(line, "\r"), "\r"
			}
			lines[i] = line + ",VIDEO-RANGE=" + vr + cr
		}
		return strings.Join(lines, "\n")
	}
}

// PackagedRenditionPlaylist serves the per-rendition playlist.m3u8
// (video, audio or WebVTT), again rewriting segment URIs to carry the
// query string. Path is /api/play/{itemId}/{rendId}/playlist.m3u8.
func (h *HLSHandler) PackagedRenditionPlaylist(w http.ResponseWriter, r *http.Request) {
	path, retry, err := h.packagedFile(r, "hls", chi.URLParam(r, "rendId"), "playlist.m3u8")
	if err != nil {
		packagedError(w, err)
		return
	}
	serveRenditionPlaylist(w, r, path, retry)
}

// serveRenditionPlaylist serves a packaged rendition's media playlist as
// servePlaylistCached does, each init segment it names (#EXT-X-MAP) named
// with the init's own version — a hash of its bytes, initVersions — so a
// player asks for the init again once it changed in place, where the init's
// immutable caching would keep the bytes from before: a mend changes boxes
// of a package's init segment after it completed (package.json's mends) and
// renames the new file into place, its size and, on a store whose times are
// coarse, its modification time as they were. The segments' URIs are as
// before; a playlist none of whose inits is there is served as it is.
func serveRenditionPlaylist(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error)) {
	defer ahead(append(aheadPackaged(path), aheadPackaged(filepath.Join(filepath.Dir(path), "init.mp4"))...)...)()
	path, st, err := statFound(r.Context(), path, retry)
	var uris []string
	var versions map[string]string
	if err == nil {
		uris, err = mapURIsOf(r.Context(), path, st)
	}
	if err == nil {
		versions, err = initVersions(r.Context(), filepath.Dir(path), uris)
	}
	if unheard(err) != nil {
		mediaError(w, err, "playlist not found")
		return
	}
	if len(versions) == 0 {
		servePlaylistCached(w, r, path, nil)
		return
	}
	uris = uris[:0:0]
	for uri := range versions {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	variant := ""
	for _, uri := range uris {
		variant += uri + "=" + versions[uri] + ";"
	}
	servePlaylistCachedVariant(w, r, path, r.URL.RawQuery, nil, "init="+variant, func(body string) string {
		return withInitVersions(body, versions)
	})
}

// readInit reads an init segment from the store (a test counts its reads).
var readInit = readMedia

// maxInitBytes caps what an #EXT-X-MAP names that is read to name its
// version: an init segment is a few kilobytes, the schemas' validator reads
// one up to 4 MiB, and a file larger is named as it is.
const maxInitBytes = 4 << 20

// fileID tells one file's bytes at a path from another's without reading
// them: its size and modification time, and where the system says, its
// inode and change time — a file renamed into place is another inode, so a
// mend that keeps the size and, on a store with coarse times, the
// modification time is told apart all the same.
type fileID struct{ size, mtime, ino, ctime int64 }

func fileIDOf(st os.FileInfo) fileID {
	ino, ctime := sysFileID(st)
	return fileID{st.Size(), st.ModTime().UnixNano(), ino, ctime}
}

// mapURIsCache and initVersionCache keep, by path, what a file's bytes gave
// while it is the file it was (fileID): a playlist's #EXT-X-MAP URIs, an
// init's version.
var (
	mapURIsCache     sync.Map // path -> mapURIsEntry
	initVersionCache sync.Map // path -> initVersionEntry
)

type mapURIsEntry struct {
	id   fileID
	uris []string
	used atomic.Int64 // unix nanos: pruneServeCaches drops what is not used
}

type initVersionEntry struct {
	id      fileID
	version string
	used    atomic.Int64 // unix nanos
}

// mapURIsOf is the URIs the #EXT-X-MAP lines of the playlist at path name
// (their queries left out), each once, read again only once the playlist
// is another file than it was.
func mapURIsOf(ctx context.Context, path string, st os.FileInfo) ([]string, error) {
	id := fileIDOf(st)
	if v, ok := mapURIsCache.Load(path); ok && v.(*mapURIsEntry).id == id {
		v.(*mapURIsEntry).used.Store(time.Now().UnixNano())
		return v.(*mapURIsEntry).uris, nil
	}
	held, _, err := loadPackaged(ctx, path, st.ModTime())
	if err != nil {
		return nil, err
	}
	uris := mapURIsIn(string(held.bytes))
	e := &mapURIsEntry{id: id, uris: uris}
	e.used.Store(time.Now().UnixNano())
	mapURIsCache.Store(path, e)
	return uris, nil
}

// mapURIsIn is the URIs the #EXT-X-MAP lines of body name, each once: those
// of a file beside the playlist (no scheme, no absolute path, no ..).
func mapURIsIn(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		uri, ok := mapURI(line)
		if !ok || slices.Contains(out, uri) || strings.Contains(uri, ":") || strings.HasPrefix(uri, "/") ||
			strings.Contains(uri, "..") || strings.Contains(uri, "\\") {
			continue
		}
		out = append(out, uri)
	}
	return out
}

// initVersions is the version of each init segment uris names, beside the
// playlist in the folder dir, by its URI (initVersionAt). An init that is
// not there, or too large to be one, has none; an error is one that says
// nothing of an init (unheard).
func initVersions(ctx context.Context, dir string, uris []string) (map[string]string, error) {
	out := map[string]string{}
	for _, uri := range uris {
		v, err := initVersionAt(ctx, filepath.Join(dir, filepath.FromSlash(uri)))
		if err != nil {
			return nil, err
		}
		if v != "" {
			out[uri] = v
		}
	}
	return out, nil
}

// initVersionAt is the version of the init segment at path: the first 16
// hex digits of the sha256 of its bytes, kept while the file is the one it
// was (fileID) and read again — the read put in packagedCache as well, under
// the path's load lock — once it is another; "" when there is none, or it is
// no file of at most maxInitBytes. An error is one that says nothing of it.
func initVersionAt(ctx context.Context, path string) (string, error) {
	st, err := storage.Stat(ctx, path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxInitBytes {
		return "", unheard(err)
	}
	id := fileIDOf(st)
	if v, ok := initVersionCache.Load(path); ok && v.(*initVersionEntry).id == id {
		v.(*initVersionEntry).used.Store(time.Now().UnixNano())
		return v.(*initVersionEntry).version, nil
	}
	data, err := readInitAnew(ctx, path, st.ModTime())
	if err != nil || int64(len(data)) > maxInitBytes {
		return "", unheard(err)
	}
	version := initVersionOf(data)
	// kept only while the file read is the one stat'ed: one renamed into
	// place meanwhile is read again by the next request
	if after, err := storage.Stat(ctx, path); err == nil && fileIDOf(after) == id {
		e := &initVersionEntry{id: id, version: version}
		e.used.Store(time.Now().UnixNano())
		initVersionCache.Store(path, e)
	}
	return version, nil
}

// readInitAnew reads the init segment at path, which had mtime, whatever
// packagedCache holds of it, and has it hold what was read.
func readInitAnew(ctx context.Context, path string, mtime time.Time) ([]byte, error) {
	if storage.Further() > 0 {
		b, _, err := storage.Load(ctx, path, func(b []byte, st os.FileInfo) { storePackaged(path, b, st.ModTime()) })
		return b, err
	}
	mu := packagedLoadLock(path)
	mu.Lock()
	defer mu.Unlock()
	data, err := readInit(path)
	if err == nil {
		storePackaged(path, data, mtime)
	}
	return data, err
}

// initVersionOf is the version of an init segment's bytes.
func initVersionOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// mapURI is the URI of an #EXT-X-MAP line, its query left out.
func mapURI(line string) (string, bool) {
	if !strings.HasPrefix(line, "#EXT-X-MAP:") {
		return "", false
	}
	const marker = `URI="`
	i := strings.Index(line, marker)
	if i < 0 {
		return "", false
	}
	uri := line[i+len(marker):]
	if end := strings.IndexByte(uri, '"'); end >= 0 {
		uri = uri[:end]
	} else {
		return "", false
	}
	if q := strings.IndexByte(uri, '?'); q >= 0 {
		uri = uri[:q]
	}
	return uri, uri != ""
}

// withInitVersions is body with each #EXT-X-MAP URI that versions has a
// version for carrying init=<version>.
func withInitVersions(body string, versions map[string]string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if uri, ok := mapURI(line); ok && versions[uri] != "" {
			lines[i] = rewriteTagURIAttr(line, "init="+url.QueryEscape(versions[uri]))
		}
	}
	return strings.Join(lines, "\n")
}

// serveInitSegment serves the init segment at path as servePackagedStaticRetry
// does; asked for by a version (init=, as serveRenditionPlaylist names it),
// it is served immutable from memory when the bytes packagedCache holds of
// it are that version — the version is a hash of the bytes, so they are the
// ones the name stands for — and else read anew, under the path's load lock:
// immutable while the file is that version, "no-store" when it is another (a
// player holding a playlist from before a mend gets the bytes the init has
// now, which no cache keeps under the old name).
func serveInitSegment(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error)) {
	asked := r.URL.Query().Get("init")
	if asked == "" {
		servePackagedStaticRetry(w, r, path, retry, "video/mp4", "init not found")
		return
	}
	path, st, err := statFound(r.Context(), path, retry)
	if err != nil {
		mediaError(w, err, "init not found")
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	if v, ok := packagedCache.Load(path); ok {
		if entry := v.(*packagedCacheEntry); entry.version() == asked {
			entry.lastTouch.Store(time.Now().UnixNano())
			w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
			http.ServeContent(w, r, filepath.Base(path), entry.mtime, bytes.NewReader(entry.bytes))
			return
		}
	}
	data, err := readInitAnew(r.Context(), path, st.ModTime())
	if err != nil {
		mediaError(w, err, "init not found")
		return
	}
	if initVersionOf(data) == asked {
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), bytes.NewReader(data))
}

// PackagedIframesPlaylist serves shaka's I-frame trick-play playlist.
// Same shape as the regular rendition playlist; the player loads it
// when the user scrubs.
func (h *HLSHandler) PackagedIframesPlaylist(w http.ResponseWriter, r *http.Request) {
	path, retry, err := h.packagedFile(r, "hls", chi.URLParam(r, "rendId"), "iframes.m3u8")
	if err != nil {
		packagedError(w, err)
		return
	}
	serveIframesPlaylist(w, r, path, retry)
}

// serveIframesPlaylist serves the I-frame playlist at path, its URIs
// carrying the request's query; retry, when set, finds it anew should it be
// missing.
func serveIframesPlaylist(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error)) {
	defer ahead(aheadPackaged(filepath.Join(filepath.Dir(path), "init.mp4"))...)()
	var body []byte
	path, err := found(path, retry, func(path string) (err error) {
		body, err = storage.ReadFile(r.Context(), path)
		return err
	})
	var versions map[string]string
	if err == nil {
		// its init named by its version, as the rendition playlist names it
		versions, err = initVersions(r.Context(), filepath.Dir(path), mapURIsIn(string(body)))
	}
	if err != nil {
		mediaError(w, err, "iframes not found")
		return
	}
	out := withInitVersions(rewriteM3U8URIs(string(body), r.URL.RawQuery), versions)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(out))
}

// PackagedInitSegment serves a rendition's CMAF init.mp4 from the
// packages PVC. Reads into memory once per (path, mtime) and serves
// subsequent Range requests from the buffer — see servePackagedStatic
// for the rationale (NFS Range-read contention).
func (h *HLSHandler) PackagedInitSegment(w http.ResponseWriter, r *http.Request) {
	path, retry, err := h.packagedFile(r, "hls", chi.URLParam(r, "rendId"), "init.mp4")
	if err != nil {
		packagedError(w, err)
		return
	}
	serveInitSegment(w, r, path, retry)
}

// PackagedSegment serves one CMAF media segment from the packages
// PVC. Path: /api/play/{itemId}/{rendId}/seg-{seg}.m4s. The {seg}
// value is matched as 5-digit zero-padded in the route so shaka's
// seg-00001.m4s naming flows through unchanged.
func (h *HLSHandler) PackagedSegment(w http.ResponseWriter, r *http.Request) {
	path, retry, err := h.packagedFile(r, "hls", chi.URLParam(r, "rendId"), "seg-"+chi.URLParam(r, "seg")+".m4s")
	if err != nil {
		packagedError(w, err)
		return
	}
	if read := servePackagedStaticTimed(w, r, path, retry, "video/iso.segment", "segment not found"); read > 0 {
		metrics.ObserveSegment("package", read, packagedSegmentSeconds(path))
	}
}

// packagedSegmentSeconds is how long the packaged media segment at path
// lasts, as its rendition's playlist lists it; 0 when it does not.
func packagedSegmentSeconds(path string) float64 {
	pl, err := readRendition(filepath.Join(filepath.Dir(path), "playlist.m3u8"))
	if err != nil {
		return 0
	}
	name := filepath.Base(path)
	for i, s := range pl.segments {
		if s.uri != name {
			continue
		}
		if i+1 < len(pl.segments) {
			return pl.segments[i+1].start - s.start
		}
		return 0
	}
	return 0
}

// PackagedSubtitleSegment serves one WebVTT segment of a packaged
// subtitle rendition. Path: /api/play/{itemId}/{rendId}/seg-{seg}.vtt,
// rendId sN, the name shaka writes (seg-00001.vtt).
func (h *HLSHandler) PackagedSubtitleSegment(w http.ResponseWriter, r *http.Request) {
	h.servePackaged(w, r, "text/vtt; charset=utf-8", "subtitle segment not found",
		"hls", chi.URLParam(r, "rendId"), "seg-"+chi.URLParam(r, "seg")+".vtt")
}

// servePackaged serves the file rel of the request's package (packagedFile)
// as servePackagedStatic does.
func (h *HLSHandler) servePackaged(w http.ResponseWriter, r *http.Request, contentType, notFoundMsg string, rel ...string) {
	path, retry, err := h.packagedFile(r, rel...)
	if err != nil {
		packagedError(w, err)
		return
	}
	servePackagedStaticRetry(w, r, path, retry, contentType, notFoundMsg)
}

// packagedFileCache is an in-memory LRU-ish cache for packaged
// static files. Keyed by path; the value is the full file contents
// plus mtime + last-touch time.
//
// Why we have it: http.ServeFile uses Range-aware streaming with a
// live file descriptor across the whole response. On the packages
// PVC (NFS), three parallel Range requests for the same segment
// (typical hls.js behaviour during scrubs) take 6-56 seconds each
// because the NFS client serialises reads on the inode. Slurping
// the file once into a []byte and serving subsequent ranges from
// memory drops latency from tens of seconds to sub-ms.
//
// Size budget: chino-stream pod limit is 4 GiB; cap the cache at
// ~512 MiB so transcode buffers + Go heap + page cache still fit.
// Evictions are LRU-ish: when total bytes exceed the cap, walk the
// map and drop entries with oldest lastTouch until under budget.
const packagedCacheBudgetBytes = 512 * 1024 * 1024

type packagedCacheEntry struct {
	bytes     []byte
	mtime     time.Time
	lastTouch atomic.Int64           // unix nanos
	sum       atomic.Pointer[string] // initVersionOf(bytes), once asked
}

// version is initVersionOf the entry's bytes, hashed once.
func (e *packagedCacheEntry) version() string {
	if v := e.sum.Load(); v != nil {
		return *v
	}
	v := initVersionOf(e.bytes)
	e.sum.Store(&v)
	return v
}

var (
	packagedCacheMu      sync.Mutex
	packagedCacheLoading sync.Map // map[string]*sync.Mutex — per-path read serialisation
	packagedCache        sync.Map // map[string]*packagedCacheEntry
	packagedCacheBytes   atomic.Int64

	// zapPinnedPaths holds packagedCache keys the eviction sweep must NOT
	// drop — the bytes the live Zap warm pool depends on. Without this the
	// pool's pre-warmed bytes (untouched between warm and serve) are the
	// oldest-touched and get LRU-evicted by any sustained playback, leaving
	// /zap-feed perpetually empty (warmed:0) and clients stuck on their
	// movies-only cold fallback. The pool is ≤8 entries each warming only a
	// master + one rendition's playlist+init+~2 segments, so pinned bytes
	// stay a small fraction of the 512 MiB budget. The zap pool worker
	// PinPaths on add and UnpinPaths on drop (zappool.go).
	zapPinnedPaths sync.Map // map[string]struct{}
)

func packagedLoadLock(path string) *sync.Mutex {
	mu, _ := packagedCacheLoading.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// servePackagedStatic serves a file from the packages PVC with an
// in-memory cache that survives Range requests + concurrent
// duplicates. Returns 404 with `notFoundMsg` if the file doesn't
// exist; 500 if the read fails.
func servePackagedStatic(w http.ResponseWriter, r *http.Request, path, contentType, notFoundMsg string) {
	servePackagedStaticRetry(w, r, path, nil, contentType, notFoundMsg)
}

// servePackagedStaticRetry is servePackagedStatic with retry, which finds
// the file anew should it be missing at path (packagedFile).
func servePackagedStaticRetry(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error), contentType, notFoundMsg string) {
	servePackagedStaticTimed(w, r, path, retry, contentType, notFoundMsg)
}

// statFound is the file at path and its Stat, or those of the one retry finds
// in its place (found).
func statFound(ctx context.Context, path string, retry func() (string, error)) (at string, st os.FileInfo, err error) {
	at, err = found(path, retry, func(path string) (err error) {
		st, err = storage.Stat(ctx, path)
		return err
	})
	return at, st, err
}

// packagedNow is the package file at path as it is now, and how long reading
// it took: from packagedCache while it is unchanged, which a stat says. With
// several media roots a file that is not held is read without one: on a slow
// storage each call counts.
func packagedNow(ctx context.Context, path string) (*packagedCacheEntry, time.Duration, error) {
	var mtime time.Time
	if _, held := packagedCache.Load(path); held || storage.Further() == 0 {
		st, err := storage.Stat(ctx, path)
		if err != nil {
			return nil, 0, err
		}
		mtime = st.ModTime()
	}
	return loadPackaged(ctx, path, mtime)
}

// servePackagedStaticTimed is servePackagedStaticRetry, returning how long
// reading the file from the storage took (0: it was in memory, or not read).
func servePackagedStaticTimed(w http.ResponseWriter, r *http.Request, path string, retry func() (string, error), contentType, notFoundMsg string) time.Duration {
	var entry *packagedCacheEntry
	var read time.Duration
	path, err := found(path, retry, func(path string) (err error) {
		entry, read, err = packagedNow(r.Context(), path)
		return err
	})
	if err != nil {
		mediaError(w, err, notFoundMsg)
		return 0
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	http.ServeContent(w, r, filepath.Base(path), entry.mtime, bytes.NewReader(entry.bytes))
	return read
}

// evictPackagedCache drops the oldest-touched entries until the
// total cached byte count is back under budget. Single-threaded via
// packagedCacheMu so we don't fight ourselves under load spikes.
func evictPackagedCache() {
	packagedCacheMu.Lock()
	defer packagedCacheMu.Unlock()
	if packagedCacheBytes.Load() <= packagedCacheBudgetBytes {
		return
	}
	type kv struct {
		path  string
		entry *packagedCacheEntry
	}
	all := make([]kv, 0, 256)
	packagedCache.Range(func(k, v any) bool {
		all = append(all, kv{k.(string), v.(*packagedCacheEntry)})
		return true
	})
	sort.Slice(all, func(i, j int) bool {
		return all[i].entry.lastTouch.Load() < all[j].entry.lastTouch.Load()
	})
	for _, kv := range all {
		if packagedCacheBytes.Load() <= packagedCacheBudgetBytes*8/10 {
			break // drop to 80% so we don't immediately re-evict
		}
		// Never evict bytes the live Zap warm pool depends on — keeping
		// /zap-feed populated under playback load. Pinned set is small
		// (≤8 pool entries), so skipping them can't starve the cache.
		if _, pinned := zapPinnedPaths.Load(kv.path); pinned {
			continue
		}
		if packagedCache.CompareAndDelete(kv.path, kv.entry) {
			packagedCacheBytes.Add(-int64(len(kv.entry.bytes)))
		}
	}
}

// PinPaths / UnpinPaths protect (resp. release) packagedCache keys from
// the eviction sweep. Used by the Zap pool worker to keep its pre-warmed
// bytes resident for the life of a pool entry.
func PinPaths(paths []string) {
	for _, p := range paths {
		zapPinnedPaths.Store(p, struct{}{})
	}
}

func UnpinPaths(paths []string) {
	for _, p := range paths {
		zapPinnedPaths.Delete(p)
	}
}

// warmPackaged primes the caches for the package p OFF the request
// path so the player's follow-up master / playlist / init / segment
// fetches all land hot. It is fire-and-forget, panic-safe, and bounded:
// the master plus the variant the client starts on, nothing else.
//
// What it warms:
//
//	(a) master.m3u8, into packagedCache — the real servePlaylistCached
//	    read is then hot (the rewrite+cache step itself is cheap; the
//	    NFS read was the slow part).
//	(b) the start of the master the client is served for caps and q
//	    (serveLadder): its first variant's video rendition and that
//	    variant's audio rendition — media playlist, init.mp4 (a 924-byte
//	    init.mp4 was seen stalling 18.4s cold under NFS contention) and
//	    the segments at tSec (pickWarmSegments; the first ones when
//	    tSec<=0). A ladder's other rungs and audio groups are not
//	    warmed: a client starts on one variant, and warming every
//	    rendition of a ladder filled the cache with bytes no player
//	    asked for.
//
// A client that decodes none of the package's rungs is not warmed at
// all (packagedPlayableBy): it falls through to the transcode.
func (h *HLSHandler) warmPackaged(p *pkgDir, mf *pkgmanifest.Manifest, caps Caps, q string, tSec float64) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("warmPackaged %s panic: %v", p.dir, rec)
		}
	}()
	caps = caps.of(context.Background(), p, mf)
	if caps.away != nil || !packagedPlayableBy(mf, caps) {
		return
	}
	warmPackagedFile(p.path("hls", "master.m3u8"))
	master, err := readPackagedMaster(context.Background(), p)
	if err != nil {
		return
	}
	warmStart(p, serveLadder(master, caps, q, twinsOf(mf)), tSec, true)
}

// warmStart warms the variant a client starts on: s.video and s.audio — and
// s.more, the renditions a native player's other audio groups start on,
// since it picks the group itself — each its media playlist and init.mp4,
// and with segments the segments at tSec (the first ones when tSec<=0).
// Of a mixed group (s.listed) it warms the other renditions' playlists and
// inits too, at most maxWarmAudio audio renditions in all. It returns the
// paths that are in packagedCache afterwards and whether the video
// rendition is playable from there: its playlist, its init and, with
// segments, at least one segment landed.
func warmStart(p *pkgDir, s servedLadder, tSec float64, segments bool) (paths []string, videoOK bool) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("warmStart %s panic: %v", p.dir, rec)
		}
	}()
	paths, videoOK = warmRendition(p, s.video, tSec, segments)
	if !videoOK {
		return nil, false
	}
	warmed := map[string]bool{}
	for _, a := range append([]string{s.audio}, s.more...) {
		if a != "" && !warmed[a] {
			warmed[a] = true
			audio, _ := warmRendition(p, a, tSec, segments)
			paths = append(paths, audio...)
		}
	}
	// A mixed group's other renditions (s.listed): the playlist and init of
	// each, all at once, as a player that reads them all before it starts
	// asks for them; at most maxWarmAudio renditions in all.
	var rest []string
	for _, a := range s.listed {
		if !warmed[a] && len(warmed)+len(rest) < maxWarmAudio {
			rest = append(rest, a)
		}
	}
	landed := make([][]string, len(rest))
	var wg sync.WaitGroup
	for i, a := range rest {
		wg.Add(1)
		go func() {
			defer wg.Done()
			landed[i], _ = warmRendition(p, a, 0, false)
		}()
	}
	wg.Wait()
	for _, l := range landed {
		paths = append(paths, l...)
	}
	return paths, true
}

// maxWarmAudio bounds the audio renditions a master's warm reads: those it
// starts on and, of a mixed group, the others (servedLadder.listed,
// warmListedAudio).
const maxWarmAudio = 8

// warmRendition warms one packaged rendition (see warmStart). ok: its
// playlist and init landed, and with segments at least one segment.
func warmRendition(p *pkgDir, rendID string, tSec float64, segments bool) (paths []string, ok bool) {
	if rendID == "" {
		return nil, false
	}
	playlistPath := p.path("hls", rendID, "playlist.m3u8")
	initPath := p.path("hls", rendID, "init.mp4")
	if !warmPackagedFile(playlistPath) || !warmPackagedFile(initPath) {
		return nil, false
	}
	paths = []string{playlistPath, initPath}
	if !segments {
		return paths, true
	}
	for _, seg := range pickWarmSegments(playlistPath, tSec) {
		if path := p.path("hls", rendID, seg); warmPackagedFile(path) {
			paths = append(paths, path)
		}
	}
	return paths, len(paths) > 2
}

// pickWarmSegments parses a rendition playlist.m3u8 and returns the
// seg-*.m4s file name(s) to warm: when tSec>0 the segment whose
// cumulative [start,end) contains tSec plus the immediately following
// one; otherwise the first two segments. Bounded to at most 2 entries.
// Returns nil if the playlist can't be read/parsed (warmPackagedFile
// then simply has fewer files to warm).
//
// Parsing model: shaka emits a VOD playlist of alternating
// `#EXTINF:<dur>,` tag lines and bare URI lines (`seg-00001.m4s`). We
// accumulate EXTINF durations to track the start time of each segment
// and capture the URI that follows each EXTINF. Tag lines other than
// EXTINF (#EXT-X-MAP, #EXT-X-ENDLIST, …) and blank lines are skipped.
func pickWarmSegments(playlistPath string, tSec float64) []string {
	raw, err := readMedia(playlistPath)
	if err != nil {
		return nil
	}
	type segEntry struct {
		uri   string
		start float64
	}
	var segs []segEntry
	var cum float64
	pendingDur := -1.0
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXTINF:"):
			// "#EXTINF:5.994," → parse the duration up to the comma.
			v := strings.TrimPrefix(line, "#EXTINF:")
			if c := strings.IndexByte(v, ','); c >= 0 {
				v = v[:c]
			}
			if d, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				pendingDur = d
			}
		case strings.HasPrefix(line, "#"):
			// Other tag — ignore.
			continue
		default:
			// URI line. Strip any query string (shouldn't be present
			// on disk, but be defensive). Only count it as a segment
			// when a preceding EXTINF gave it a duration.
			uri := line
			if q := strings.IndexByte(uri, '?'); q >= 0 {
				uri = uri[:q]
			}
			dur := pendingDur
			pendingDur = -1.0
			if dur < 0 {
				continue
			}
			segs = append(segs, segEntry{uri: uri, start: cum})
			cum += dur
		}
	}
	if len(segs) == 0 {
		return nil
	}

	startIdx := 0
	if tSec > 0 {
		// Find the segment whose [start, start+dur) contains tSec. We
		// only stored start times, so the containing segment is the
		// last one whose start <= tSec.
		startIdx = 0
		for i, s := range segs {
			if s.start <= tSec {
				startIdx = i
			} else {
				break
			}
		}
	}

	// Warm a 4-segment window starting at the picked index. At the
	// ~6 s/segment shaka emits, that's ~24 s of media — comfortably
	// above ZapCard's hls.js maxBufferLength=20 setting so the player
	// can satisfy its initial buffer entirely from packagedCache
	// without a third / fourth NFS-bound segment fetch. Stops short
	// at the playlist's tail.
	const warmSegments = 4
	out := make([]string, 0, warmSegments)
	for i := 0; i < warmSegments && startIdx+i < len(segs); i++ {
		out = append(out, segs[startIdx+i].uri)
	}
	return out
}

// readPackagedBytes returns the raw on-disk bytes for `path`, going
// through packagedCache so a prior warm (or a previous serve) skips
// the NFS read. The mtime arg is the value the caller already stat'd;
// passing it in keeps a single Stat at the call site rather than
// double-stat'ing here. Cache entries with a stale mtime are ignored
// (a repackage's fresh bytes win).
//
// This is the lookup the playlist serve path uses to avoid the NFS
// ReadFile leg on a per-query cache miss in playlistCache. Segment
// serving uses servePackagedStatic directly which already manages
// the same cache plus the http write — keeping that path inline
// avoids the extra alloc + copy here.
func readPackagedBytes(path string, mtime time.Time) ([]byte, error) {
	e, _, err := loadPackaged(context.Background(), path, mtime)
	if err != nil {
		return nil, err
	}
	return e.bytes, nil
}

// loadPackaged is packagedCache's entry of path, whose Stat gave mtime, and
// how long reading it took: 0 when it was held. Of several requests one reads
// it and the others wait for that. With one media root they do so on the
// path's load lock; with several nobody waits on a lock for a storage, they
// join the read (storage.Load), and the entry has the mtime of the file read.
func loadPackaged(ctx context.Context, path string, mtime time.Time) (*packagedCacheEntry, time.Duration, error) {
	if e := heldPackaged(path, mtime); e != nil {
		return e, 0, nil
	}
	if storage.Further() > 0 {
		t0 := time.Now()
		data, st, err := storage.Load(ctx, path, func(b []byte, st os.FileInfo) { storePackaged(path, b, st.ModTime()) })
		if err != nil {
			return nil, 0, err
		}
		if e := heldPackaged(path, st.ModTime()); e != nil {
			return e, time.Since(t0), nil
		}
		return &packagedCacheEntry{bytes: data, mtime: st.ModTime()}, time.Since(t0), nil
	}
	mu := packagedLoadLock(path)
	mu.Lock()
	defer mu.Unlock()
	if e := heldPackaged(path, mtime); e != nil {
		return e, 0, nil
	}
	t0 := time.Now()
	data, err := readMedia(path)
	if err != nil {
		return nil, 0, readError{err}
	}
	read := time.Since(t0)
	return storePackaged(path, data, mtime), read, nil
}

// heldPackaged is packagedCache's entry of path as of mtime, nil for none.
func heldPackaged(path string, mtime time.Time) *packagedCacheEntry {
	v, ok := packagedCache.Load(path)
	if !ok || !v.(*packagedCacheEntry).mtime.Equal(mtime) {
		return nil
	}
	e := v.(*packagedCacheEntry)
	e.lastTouch.Store(time.Now().UnixNano())
	return e
}

// storePackaged puts path's bytes, read when the file had mtime, in
// packagedCache in place of whatever it held for path. An entry of another
// mtime is the file as it was: a title packaged again writes the same paths,
// and keeping that entry served the earlier package's master, playlists and
// segments until the entry was evicted, which a path the Zap pool pins never
// is. The caller holds path's load lock (packagedLoadLock).
func storePackaged(path string, data []byte, mtime time.Time) *packagedCacheEntry {
	entry := &packagedCacheEntry{bytes: data, mtime: mtime}
	entry.lastTouch.Store(time.Now().UnixNano())
	delta := int64(len(data))
	if old, loaded := packagedCache.Swap(path, entry); loaded {
		delta -= int64(len(old.(*packagedCacheEntry).bytes))
	}
	if packagedCacheBytes.Add(delta) > packagedCacheBudgetBytes {
		go evictPackagedCache()
	}
	return entry
}

// warmPackagedFile loads a packaged static file into packagedCache
// via readPackagedBytes. Returns true when the file is resident in
// packagedCache after the call (either freshly loaded or already
// there with matching mtime), false when the file is missing / the
// NFS read errored / the input was empty. Safe to call concurrently;
// the per-path load lock inside readPackagedBytes dedupes with the
// real serve path so a warm and a real request never double-read.
// The bool lets the Zap warm-pool worker count how many of the legs
// it needed actually landed, so a corrupt / half-packaged item
// doesn't get published as a "warmed" pool entry that then serves
// nothing but NFS misses.
func warmPackagedFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := statMedia(path)
	if err != nil {
		return false
	}
	if _, err := readPackagedBytes(path, st.ModTime()); err != nil {
		return false
	}
	return true
}

// PackagedTrickplayVTT serves the WebVTT cue file that points scrub-
// preview thumbnails to their position inside the sprite sheets.
// Path: /api/play/{itemId}/trickplay/thumbnails.vtt.
func (h *HLSHandler) PackagedTrickplayVTT(w http.ResponseWriter, r *http.Request) {
	h.servePackaged(w, r, "text/vtt; charset=utf-8", "trickplay vtt not found", "trickplay", "thumbnails.vtt")
}

// PackagedTrickplaySprite serves one sprite-sheet JPG. The VTT cues
// reference these by relative name (sprite-NNNN.jpg) so the player's
// resolved URL lands here.
func (h *HLSHandler) PackagedTrickplaySprite(w http.ResponseWriter, r *http.Request) {
	h.servePackaged(w, r, "image/jpeg", "trickplay sprite not found", "trickplay", "sprite-"+chi.URLParam(r, "n")+".jpg")
}

// rewriteM3U8URIs walks every line of an m3u8 and appends ?query (or
// merges with an existing ?…) to every line that is a URI. Lines
// starting with '#' are tag lines, except we also have to mutate the
// URI="…" attribute inside #EXT-X-MEDIA tags and the URI="…" inside
// #EXT-X-I-FRAME-STREAM-INF.
//
// We keep the input line endings as-is; shaka emits unix '\n' which is
// what every modern player expects.
func rewriteM3U8URIs(body, query string) string {
	if query == "" {
		return body
	}
	var sb strings.Builder
	sb.Grow(len(body) + 128)
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			sb.WriteByte('\n')
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"), strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:"), strings.HasPrefix(line, "#EXT-X-MAP:"):
			sb.WriteString(rewriteTagURIAttr(line, query))
			sb.WriteByte('\n')
		case strings.HasPrefix(line, "#"):
			sb.WriteString(line)
			sb.WriteByte('\n')
		default:
			sb.WriteString(appendQuery(line, query))
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// rewriteTagURIAttr finds URI="…" inside an HLS tag line and appends
// ?query to the captured value, preserving everything else. Returns
// the line unchanged when no URI attribute is present.
func rewriteTagURIAttr(line, query string) string {
	const marker = `URI="`
	i := strings.Index(line, marker)
	if i < 0 {
		return line
	}
	start := i + len(marker)
	end := strings.IndexByte(line[start:], '"')
	if end < 0 {
		return line
	}
	end += start
	uri := line[start:end]
	return line[:start] + appendQuery(uri, query) + line[end:]
}

// appendQuery returns uri with ?query (or &query) appended.
func appendQuery(uri, query string) string {
	if strings.ContainsRune(uri, '?') {
		return uri + "&" + query
	}
	return uri + "?" + query
}

// manifestCache memoises parsed package records per path, invalidated by
// file mtime. The Master / Info / packagedPlayableBy hot path used to
// ReadFile + Unmarshal on EVERY request — at 5-30 ms per call this
// dominated packaged.m3u8 latency for Zap (CDP probe 2026-06-02). Cached
// lookups are sub-microsecond.
type manifestCacheEntry struct {
	mf    *pkgmanifest.Manifest
	mtime time.Time
	used  atomic.Int64 // unix nanos: pruneServeCaches drops what is not used
}

// manifestCache is keyed by the record's path: a version's package.json, a
// package's or an extra's manifest.json.
var manifestCache sync.Map // map[string]*manifestCacheEntry (path -> entry)

// readPkgManifest is the Manifest of the package p: its package.json in the
// library (pkgmanifest.FromPackageRecord), its manifest.json before it.
// Returns nil + an error on read or parse failure — the Info handler then
// logs and falls through to the source-side probe so the player at least
// gets *some* info.
//
// The parsed manifest is cached in-process keyed on the file's mtime,
// so an operator who repackages an item picks up the new manifest on
// the next request without a pod restart.
func readPkgManifest(ctx context.Context, p *pkgDir) (*pkgmanifest.Manifest, error) {
	if p == nil {
		return nil, os.ErrNotExist
	}
	decode := decodeManifest
	if p.library() {
		decode = pkgmanifest.FromPackageRecord
	}
	return readManifest(ctx, p.path(p.record), decode)
}

// itemPackageManifest is the package the item is served from (itemPackage,
// gate on, with pin) and its manifest: the item resolved once more when the
// package's record is missing — its folder removed since katalog-api
// answered (a version past its grace) — as a missing file of it is. mf is
// nil when the record cannot be read. The answer is the one the package was
// chosen from: the new one after it was resolved once more, whose picture
// area is of the file it names.
func (r *Resolver) itemPackageManifest(ctx context.Context, itemID, pin string) (*pkgDir, *pkgmanifest.Manifest, catalog.Playback, error) {
	p, a, err := r.itemPackage(ctx, itemID, pin, true)
	if err != nil || p == nil {
		return nil, nil, a, err
	}
	defer ahead(aheadRecord(p)...)()
	mf, err := readPkgManifest(ctx, p)
	if errors.Is(err, fs.ErrNotExist) {
		r.forgetComplete(p.dir)
		var again catalog.Playback
		if p, again, err = r.itemPackageAgain(ctx, itemID, pin, true); err != nil || p == nil {
			return nil, nil, a, err
		}
		a = again
		mf, err = readPkgManifest(ctx, p)
	}
	if unheard(err) != nil {
		return nil, nil, a, err
	}
	if err != nil {
		mf = nil
	}
	return p, mf, a, nil
}

// decodeManifest parses a manifest.json.
func decodeManifest(raw []byte) (*pkgmanifest.Manifest, error) {
	var m pkgmanifest.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// readManifest parses the record at path with decode, cached in
// manifestCache until the file's mtime changes.
func readManifest(ctx context.Context, path string, decode func([]byte) (*pkgmanifest.Manifest, error)) (*pkgmanifest.Manifest, error) {
	st, err := storage.Stat(ctx, path)
	if err != nil {
		return nil, err
	}
	if v, ok := manifestCache.Load(path); ok {
		if e := v.(*manifestCacheEntry); e.mtime.Equal(st.ModTime()) {
			e.used.Store(time.Now().UnixNano())
			return e.mf, nil
		}
	}
	raw, err := storage.ReadFile(ctx, path)
	if err != nil {
		return nil, err
	}
	m, err := decode(raw)
	if err != nil {
		return nil, err
	}
	// the record's identity as read, which a master built from it is kept by
	sum := sha256.Sum256(raw)
	m.Stamp = strconv.FormatInt(st.ModTime().UnixNano(), 10) + "-" + hex.EncodeToString(sum[:8])
	e := &manifestCacheEntry{mf: m, mtime: st.ModTime()}
	e.used.Store(time.Now().UnixNano())
	manifestCache.Store(path, e)
	return m, nil
}

// libraryTitle is the title (and release year, 0 when unknown) of the item
// whose library version folder is dir: the primary title of its
// metadata.json, which katalog-manager projects whenever the catalog
// changes, else the title its item.json was created with. A version's
// package.json names no item; the item's own records do. "" when neither
// can be read, and for an extra's folder (<title>/extras/<extraId>): the
// records two folders up are its title's, whose name is not the extra's.
func libraryTitle(dir string) (string, int) {
	if filepath.Base(filepath.Dir(dir)) == "extras" {
		return "", 0
	}
	item := filepath.Dir(filepath.Dir(dir)) // <item>/versions/<versionId>
	if title, year := recordTitle(filepath.Join(item, "metadata.json")); title != "" {
		return title, year
	}
	return recordTitle(filepath.Join(item, "item.json"))
}

// recordTitles caches recordTitle per path, by mtime.
var recordTitles sync.Map // map[string]recordTitleEntry

type recordTitleEntry struct {
	title string
	year  int
	mtime time.Time
}

// recordTitle reads the title of an item record at path: a metadata.json's
// titles.primary and the year of its releaseDate, or an item.json's title.
func recordTitle(path string) (string, int) {
	st, err := statMedia(path)
	if err != nil {
		return "", 0
	}
	if v, ok := recordTitles.Load(path); ok {
		if e := v.(recordTitleEntry); e.mtime.Equal(st.ModTime()) {
			return e.title, e.year
		}
	}
	raw, err := readMedia(path)
	if err != nil {
		return "", 0
	}
	var rec struct {
		Title  string `json:"title"`
		Titles struct {
			Primary string `json:"primary"`
		} `json:"titles"`
		ReleaseDate string `json:"releaseDate"`
	}
	if json.Unmarshal(raw, &rec) != nil {
		return "", 0
	}
	e := recordTitleEntry{title: rec.Titles.Primary, mtime: st.ModTime()}
	if e.title == "" {
		e.title = rec.Title
	}
	if len(rec.ReleaseDate) >= 4 {
		e.year, _ = strconv.Atoi(rec.ReleaseDate[:4])
	}
	recordTitles.Store(path, e)
	return e.title, e.year
}

// writePackagedInfo emits the /play/info JSON shape for a packaged
// item. The fields match what chino-web's PlayerPage panel expects so
// it stops claiming a transcode is happening when none is.
//
// mode="packaged" + reason="…" is the load-bearing change: the player
// branches on mode and stops drawing the "Transcode required" badge
// for that value. Audio tracks are taken from the manifest's actual
// renditions (post-downmix, stereo AAC), not from a fresh probe of
// the source file (which would still report the original surround
// codec), each by its name (packagedAudioTracks), never by the source's
// title.
//
// The video fields describe the rung the client starts on: the first
// variant of the master it is served for caps and q. qualities is the
// choice it may offer (packagedQualities) — null for a package with one
// rendition, as before — and default_quality is "auto": the client's
// ladder, adaptive. Clients put the name they pick in ?q=. pictureArea is
// katalog-api's picture area of the title (area) as fractions of that
// rung's frame (infoPictureArea), where it says one of it. original is the
// language the title was made in: its audio tracks are marked (markOriginal).
// With folders each stereo track says the folder that master names it by
// (addFolders); the tracks of a union say theirs either way.
func writePackagedInfo(w http.ResponseWriter, r *http.Request, p *pkgDir, mf *pkgmanifest.Manifest, caps Caps, q string, area *catalog.PictureArea, original string, folders bool) {
	video := firstWithin(mf, caps)
	var qualities []map[string]any
	audioTracks, audioCodec := packagedAudioTracks(mf.Renditions.Audio), "aac"
	master, err := readPackagedMaster(r.Context(), p)
	if unheard(err) != nil {
		packagedError(w, err)
		return
	}
	if err == nil {
		served := serveLadder(master, caps, q, twinsOf(mf))
		for _, v := range mf.Renditions.Video {
			if v.ID == served.video {
				video = v
			}
		}
		qualities = packagedQualities(master, caps, originalRungs(mf))
		if tracks := unionAudioTracks(served.body, master, mf); tracks != nil {
			audioTracks, audioCodec = tracks, startCodec(tracks)
		} else {
			if caps.Native {
				addSurroundHints(audioTracks, served.body, mf)
			}
			if folders {
				addFolders(audioTracks, served.body, mf)
			}
		}
	}
	markOriginal(audioTracks, original)
	// v2 manifests put the title at the top level; v1 manifests had
	// only Source.Path. Prefer Title when present; fall back to the
	// source-path basename for legacy packages. A library version's
	// record names no title: the item's records do.
	filename := mf.Title
	if filename == "" && mf.Source != nil {
		filename = filepath.Base(mf.Source.Path)
	}
	if filename == "" && p.library() {
		filename, _ = libraryTitle(p.dir)
	}
	info := map[string]any{
		"filename":        filename,
		"container":       "cmaf",
		"video_codec":     video.Codec,
		"audio_codec":     audioCodec,
		"width":           video.Width,
		"height":          video.Height,
		"duration_ms":     mf.EffectiveDurationMs(),
		"mode":            "packaged",
		"reason":          "pre-segmented CMAF on disk; served as static byte-range fetches with no request-time ffmpeg",
		"qualities":       qualities,
		"default_quality": "auto",
		"audio_tracks":    audioTracks,
		"subtitle_tracks": packagedSubtitleTracks(mf.Subtitles),
	}
	if pa := infoPictureArea(area, video.Width, video.Height); pa != nil {
		info["pictureArea"] = pa
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// packagedAudioTracks are /play/info's audio_tracks of a package, one per
// stereo rendition: its name as the packager wrote it ("English", "No
// dialogue", "English · Commentary"), else - a manifest from before names -
// trackDisplayName of its language and title, unique as the master's NAMEs
// are. title is the same name, for a client that reads title: the source's
// title as it is, free text that is often its codec ("AC3 5.1 @ 640 Kbps"),
// is never a label. language has the script and the region the source's
// title names where the manifest's code names none (trackTag: "pt-BR" for
// "por" titled "PT-BR").
func packagedAudioTracks(renditions []pkgmanifest.AudioRendition) []map[string]any {
	names, renamed := make([]string, len(renditions)), make([]bool, len(renditions))
	for i, a := range renditions {
		stored := strings.TrimSpace(a.Name)
		names[i] = toldName(stored, a.Language)
		renamed[i] = names[i] != stored
		if names[i] == "" {
			names[i] = trackDisplayName(a.Language, a.Title)
		}
	}
	names = uniqueNames(uniqueRenamed(names, renamed))
	out := make([]map[string]any, 0, len(renditions))
	for i, a := range renditions {
		e := map[string]any{
			"index":    i,
			"codec":    a.Codec, // always mp4a in packaged mode
			"language": trackTag(a.Language, a.Title),
			"name":     names[i],
			"title":    names[i],
			"default":  a.Default,
			"channels": a.Channels, // always 2 in packaged mode
		}
		if asideRendition(a) {
			e[asideKey] = true
		}
		out = append(out, e)
	}
	return out
}

// unionAudioTracks are /play/info's audio_tracks of a package for a client
// served the union of its audio groups (serveUnion: one that decodes its 5.1
// companions): the renditions of the group its master names, in that
// master's order — each 5.1 companion just before the stereo rendition of
// its source track — so a client lists what its player lists, in the same
// order. Each has its name as that master has it (NAME, unique in the group,
// what a client picks it by; title the same), its codec, language (with the
// script and the region its source's title names: trackTag) and channels
// from the manifest, default as the master marks it, and group and
// rendition: the group's GROUP-ID and the rendition's id ("a2"), the folder
// its URI names. nil for a client served the stereo group alone, whose
// tracks are packagedAudioTracks, as they always were.
func unionAudioTracks(served, packaged string, mf *pkgmanifest.Manifest) []map[string]any {
	m := parseMaster(served)
	group := firstAudioGroup(m)
	if group == "" || group == firstAudioGroup(parseMaster(packaged)) {
		return nil
	}
	byID := map[string]pkgmanifest.AudioRendition{}
	for _, a := range mf.Renditions.AudioSurround {
		byID[renditionID(a)] = a
	}
	for _, a := range mf.Renditions.Audio {
		byID[renditionID(a)] = a
	}
	var out []map[string]any
	for _, md := range m.media {
		if md.typ != "AUDIO" || md.group != group {
			continue
		}
		a, attrs := byID[md.rend], hlsAttributes(m.lines[md.line])
		name := strings.TrimSpace(attrs["NAME"])
		if name == "" {
			name = toldName(strings.TrimSpace(a.Name), a.Language)
		}
		if name == "" {
			name = trackDisplayName(a.Language, a.Title)
		}
		channels := a.Channels
		if channels == 0 {
			channels = md.channels
		}
		language := trackTag(a.Language, a.Title)
		if language == "" {
			language = md.language
		}
		e := map[string]any{
			"index":     len(out),
			"codec":     a.Codec,
			"language":  language,
			"name":      name,
			"title":     name,
			"default":   md.isDefault,
			"channels":  channels,
			"group":     group,
			"rendition": md.rend,
		}
		if asideRendition(a) {
			e[asideKey] = true
		}
		out = append(out, e)
	}
	return out
}

// addSurroundHints marks, for a native player served a package's audio
// groups mirrored (mirrorAudioGroups), each of its tracks — the stereo
// group's members, as packagedAudioTracks lists them — that a further group
// plays by a 5.1 companion: "surround", that group, the companion's
// rendition id, codec and channels. The player picks the group itself; the
// track is the same one in either.
func addSurroundHints(tracks []map[string]any, served string, mf *pkgmanifest.Manifest) {
	m := parseMaster(served)
	stereo := firstAudioGroup(m)
	if stereo == "" {
		return
	}
	companions := map[string]pkgmanifest.AudioRendition{}
	for _, a := range mf.Renditions.AudioSurround {
		companions[renditionID(a)] = a
	}
	nameOf := map[string]string{} // a stereo rendition → its NAME
	type member struct {
		group, rend string
		channels    int
	}
	playedBy := map[string]member{} // a NAME → the further member playing a companion
	for _, md := range m.media {
		if md.typ != "AUDIO" {
			continue
		}
		name := hlsAttributes(m.lines[md.line])["NAME"]
		if md.group == stereo {
			nameOf[md.rend] = name
		} else if _, ok := companions[md.rend]; ok {
			if _, seen := playedBy[name]; !seen {
				playedBy[name] = member{md.group, md.rend, md.channels}
			}
		}
	}
	for i, a := range mf.Renditions.Audio {
		name, ok := nameOf[renditionID(a)]
		if i >= len(tracks) || !ok {
			continue
		}
		if p, ok := playedBy[name]; ok {
			c := companions[p.rend]
			channels := c.Channels
			if channels == 0 {
				channels = p.channels
			}
			tracks[i]["surround"] = map[string]any{"group": p.group, "rendition": p.rend, "codec": c.Codec, "channels": channels}
		}
	}
}

// addFolders says of each of a package's stereo tracks (packagedAudioTracks)
// "rendition", the folder the served master's stereo group names it by; a
// track that group does not list says none.
func addFolders(tracks []map[string]any, served string, mf *pkgmanifest.Manifest) {
	m := parseMaster(served)
	stereo := firstAudioGroup(m)
	listed := map[string]bool{}
	for _, md := range m.media {
		if md.typ == "AUDIO" && md.group == stereo {
			listed[md.rend] = true
		}
	}
	for i, a := range mf.Renditions.Audio {
		if i < len(tracks) && listed[renditionID(a)] {
			tracks[i]["rendition"] = renditionID(a)
		}
	}
}

// firstAudioGroup is the audio group of a master's first variant, "" when it
// names none.
func firstAudioGroup(m *hlsMaster) string {
	if len(m.variants) == 0 {
		return ""
	}
	return m.variants[0].audio
}

// startCodec is /play/info's audio_codec for audio tracks listed as
// unionAudioTracks and onTheFlyInfoTracks list them: the codec of the one a
// player starts on (the default, else the first), named as ffprobe names it
// ("eac3", "ac3", "aac").
func startCodec(tracks []map[string]any) string {
	start := ""
	for _, t := range tracks {
		c, _ := t["codec"].(string)
		if start == "" {
			start = c
		}
		if d, _ := t["default"].(bool); d {
			start = c
			break
		}
	}
	return codecName(start)
}

// codecName is an audio CODECS entry as ffprobe names the codec: "eac3" for
// ec-3, "ac3" for ac-3, "aac" for mp4a; anything else as it is.
func codecName(codec string) string {
	switch c := strings.ToLower(codec); {
	case c == "ec-3" || c == "eac3":
		return "eac3"
	case c == "ac-3" || c == "ac3":
		return "ac3"
	case strings.HasPrefix(c, "mp4a") || c == "aac":
		return "aac"
	default:
		return c
	}
}

// packagedSubtitleTracks are /play/info's subtitle_tracks of a package, its
// sidecars as the manifest lists them - the source's own tracks, then the
// subtitle files from next to it (external), whose sN count on past them -
// each with its name: the packager's, else subtitleDisplayName of its
// language, title and forced flag. title is the same name, never the
// source's title as it is; language has the script and the region that title
// names where the manifest's code names none (trackTag).
func packagedSubtitleTracks(subs []pkgmanifest.Subtitle) []map[string]any {
	out := make([]map[string]any, 0, len(subs))
	// The names of those the master lists (with an HLS rendition), to
	// number a renamed one there as toldMaster does.
	var listed []int
	var names []string
	var renamed []bool
	for _, s := range subs {
		stored := strings.TrimSpace(s.Name)
		name := toldName(stored, s.Language)
		if s.HLS != "" {
			listed, names, renamed = append(listed, len(out)), append(names, name), append(renamed, name != stored)
		}
		if name == "" {
			name = subtitleDisplayName(s.Language, s.Title, s.Forced)
		}
		e := map[string]any{"id": s.ID, "path": s.Path, "language": trackTag(s.Language, s.Title), "name": name, "title": name, "format": s.Format}
		if s.Default {
			e["default"] = true
		}
		if s.Forced {
			e["forced"] = true
		}
		if s.HLS != "" {
			e["hls"] = s.HLS
		}
		if s.External {
			e["external"] = true
		}
		out = append(out, e)
	}
	for i, name := range uniqueRenamed(names, renamed) {
		if name != names[i] {
			out[listed[i]]["name"], out[listed[i]]["title"] = name, name
		}
	}
	return out
}

// readPackagedMaster is the package's hls/master.m3u8, through packagedCache,
// its renditions as they are served (toldMaster).
func readPackagedMaster(ctx context.Context, p *pkgDir) (string, error) {
	e, _, err := packagedNow(ctx, p.path("hls", "master.m3u8"))
	if err != nil {
		return "", err
	}
	return toldMaster(string(e.bytes)), nil
}

// toldMaster is a package's master with the LANGUAGE and the NAME of its
// Croatian and Serbian renditions as they are served (toldCode, toldName),
// so that the package need not be written again. A name changed so that reads
// as another in its group is numbered (uniqueRenamed).
func toldMaster(body string) string {
	lines := strings.Split(body, "\n")
	groups := map[string][]int{} // "TYPE/group" → its EXT-X-MEDIA lines
	renamed := map[int]bool{}
	for i, line := range lines {
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			continue
		}
		a := hlsAttributes(line)
		group := a["TYPE"] + "/" + a["GROUP-ID"]
		groups[group] = append(groups[group], i)
		language := a["LANGUAGE"]
		if !toldByTwoLetters(language) {
			continue
		}
		lines[i] = setHLSAttribute(line, "LANGUAGE", toldCode(language))
		if name := toldName(a["NAME"], language); name != a["NAME"] {
			lines[i] = setHLSAttribute(lines[i], "NAME", name)
			renamed[i] = true
		}
	}
	for _, group := range groups {
		names, changed := make([]string, len(group)), make([]bool, len(group))
		for n, i := range group {
			names[n], changed[n] = hlsAttributes(lines[i])["NAME"], renamed[i]
		}
		for n, name := range uniqueRenamed(names, changed) {
			if name != names[n] {
				lines[group[n]] = setHLSAttribute(lines[group[n]], "NAME", name)
			}
		}
	}
	return strings.Join(lines, "\n")
}
