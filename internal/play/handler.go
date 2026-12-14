package play

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zaentrum/live-worker/api"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/metrics"
)

const passthroughBuf = 64 * 1024

type Handler struct {
	Catalog *catalog.Client
	// Packages says where an item's package is (resolve.go); nil: none is.
	Packages        *Resolver
	MediaRoot       string
	FFmpegBin       string
	FFprobeBin      string
	TranscodePreset string
	// UseNVENC is reflected in /play/info so the player's Playback info
	// dialog can show the user whether their transcode is happening on
	// GPU (h264_nvenc) or CPU (libx264) — HLS's, which plays the session,
	// when it is set. Set from the same env var as HLSHandler.UseNVENC.
	UseNVENC bool
	// AACEncoder is the ffmpeg AAC encoder the progressive pipeline uses,
	// as DetectAACEncoder found it ("" = the native aac encoder).
	AACEncoder string
	// CacheDir is the on-disk root for subtitle .vtt extracts. Shared
	// with HLSHandler.CacheDir so existing sweeper / disk budget logic
	// covers subtitle output too. Empty disables the disk cache and
	// reverts to the old streaming behaviour.
	CacheDir string

	// Live is the live worker (liveworker.go); nil without LIVE_WORKER_URL.
	// With LIVE_WORKER_MODE on, nothing here encodes: the progressive
	// transcode answers 404, an original's embedded subtitle is the worker's
	// and a package's is shifted in Go.
	Live *LiveWorker

	// HLS is the on-the-fly pipeline /play/info describes (its plan, its
	// stream copy indexes); nil: one of its own, without them kept.
	HLS *HLSHandler

	// subLocks dedupes concurrent ffmpeg runs for the same
	// (item, track, startSec) so the player's 26-track mount only
	// fires one extraction even if every <track> requests its url at
	// the same time.
	subLocks sync.Map // map[string]*sync.Mutex
}

// bearerFrom is the bearer of the Authorization header ("Bearer <token>").
// Used to forward the user's OIDC token to katalog-api so it can apply
// per-tenant access rules. Empty for any other scheme: a stream pass in an
// "Authorization: Stream" header is no bearer and goes nowhere.
func bearerFrom(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}

// OtherTitle is the answer, 403, to a request whose pass an item mark holds
// to another title than the one the route serves.
const OtherTitle = "the pass is for another title"

// heldElsewhere answers 403 (OtherTitle) and reports true when the request's
// pass is held to another title than itemID (auth.MayServe): what the
// routes whose title is known only from katalog-api's answer (a subtitle's,
// a font's) check before they serve anything.
func heldElsewhere(w http.ResponseWriter, r *http.Request, itemID string) bool {
	if auth.MayServe(r.Context(), itemID) {
		return false
	}
	http.Error(w, OtherTitle, http.StatusForbidden)
	return true
}

// Play dispatches a play request: looks up the file, probes its codecs,
// and either streams it directly (with byte-range support) or pipes it
// through ffmpeg. Range requests are honored ONLY in passthrough mode —
// transcoded streams are forward-only because seeking in the source
// requires restarting ffmpeg with an `-ss` offset (left for a later pass).
func (h *Handler) Play(w http.ResponseWriter, r *http.Request) {
	itemID := chi.URLParam(r, "itemId")
	if itemID == "" {
		http.Error(w, "missing itemId", http.StatusBadRequest)
		return
	}

	path, err := h.Catalog.PrimaryAssetPath(r.Context(), itemID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			if h.noOriginal(w, r, itemID, nil) {
				return
			}
			http.Error(w, "no playback asset for item", http.StatusNotFound)
			return
		}
		http.Error(w, "db: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Defense in depth: refuse paths that escape the configured media root.
	clean := filepath.Clean(path)
	if h.MediaRoot != "" && !strings.HasPrefix(clean, filepath.Clean(h.MediaRoot)+string(os.PathSeparator)) {
		log.Printf("play: refusing out-of-root path %q (root=%q)", clean, h.MediaRoot)
		// A server-side misconfiguration, not a client error: the asset is
		// registered at a path the stream service was not told to serve from.
		// Returning 403 made it read as a permissions problem and sent people
		// looking in entirely the wrong place.
		http.Error(w, "this file is stored outside the configured media root — "+
			"check MEDIA_ROOT on chino-stream", http.StatusInternalServerError)
		return
	}
	if _, err := os.Stat(clean); err != nil {
		if h.noOriginal(w, r, itemID, nil) {
			return
		}
		http.Error(w, "file missing on filesystem", http.StatusNotFound)
		return
	}

	probeStart := time.Now()
	probe, err := RunFFprobe(r.Context(), h.FFprobeBin, clean)
	metrics.FFprobeDuration.Observe(time.Since(probeStart).Seconds())
	if err != nil {
		log.Printf("play: ffprobe failed for %s: %v — falling back to passthrough", clean, err)
		metrics.PlayRequests.WithLabelValues("passthrough_fallback").Inc()
		h.passthrough(w, r, clean)
		return
	}
	log.Printf("play %s: video=%s audio=%s container=%s %dx%d",
		itemID, probe.VideoCodec, probe.AudioCodec, probe.Container, probe.Width, probe.Height)

	mode, _ := probe.Decide()
	// `?t=<sec>` (resume position) and `?force_transcode=1` (client-
	// initiated stall recovery on an unstable connection) both force a
	// transcode pipeline even when the codecs would otherwise allow
	// passthrough or remux. Passthrough can't seek by wall-clock time
	// (it serves bytes from offset 0 and relies on HTTP Range from the
	// browser), so once the client asks to resume at second N or
	// explicitly requests a transcoded fallback we must build the
	// ffmpeg pipeline; otherwise the user restarts from the file's
	// beginning every time the network hiccups.
	startSec := 0
	if v := r.URL.Query().Get("t"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			startSec = n
		}
	}
	if startSec > 0 || r.URL.Query().Get("force_transcode") == "1" {
		mode = "transcode"
	}
	// With LIVE_WORKER_MODE on nothing is encoded here, and the progressive
	// transcode — one long response at real time — cannot be cut into the
	// worker's segment jobs; no client asks for it (they play the HLS
	// master). The original's byte ranges stay.
	if h.Live.On() && (mode == "transcode" || mode == "remux") {
		http.Error(w, errProgressiveMoved.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("X-Stream-Mode", mode)
	metrics.PlayRequests.WithLabelValues(mode).Inc()
	switch mode {
	case "transcode", "remux":
		// q controls the rung of the quality ladder for transcode mode;
		// remux ignores it (stream-copy at source bitrate either way).
		// audio selects an alternate audio stream (per-kind index) — used
		// by the player's language switcher.
		q := ResolveQuality(r.URL.Query().Get("q"))
		audioIdx := 0
		if v := r.URL.Query().Get("audio"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(probe.AudioTracks) {
				audioIdx = n
			}
		}
		w.Header().Set("X-Stream-Quality", q.Name)
		w.Header().Set("X-Stream-Start", strconv.Itoa(startSec))
		w.Header().Set("X-Stream-Audio", strconv.Itoa(audioIdx))
		h.transcode(w, r, clean, mode, itemID, q, startSec, audioIdx)
	default:
		h.passthrough(w, r, clean)
	}
}

// sidecarSubtitleMIME maps the catalog's `format` column to the wire
// MIME the clients consume. Bitmap formats keep their native
// container (PGS .sup, VobSub .idx/.sub, DVB .dvb) and the renderer
// runs on the client; for VobSub we additionally need the .sub
// sibling — see siblingPaths.
var sidecarSubtitleMIME = map[string]string{
	"":       "text/vtt; charset=utf-8", // legacy rows pre-format column
	"webvtt": "text/vtt; charset=utf-8",
	"vtt":    "text/vtt; charset=utf-8",
	"srt":    "application/x-subrip; charset=utf-8",
	// Bluray PGS bitstream. MIME matches AndroidX Media3's
	// MimeTypes.APPLICATION_PGS so the same constant works on
	// Android, libpgs-js on web, and the Swift overlay on iOS.
	"pgs": "application/pgs",
	// VobSub is the .idx (palette + index) — the .sub bitmap
	// sibling is served at the same URL with the .sub extension.
	"vobsub": "application/x-vobsub",
	"dvb":    "application/dvb-subtitles",
}

// SidecarSubtitle serves a packaged sidecar subtitle straight off
// the packages PVC. The route accepts an optional extension —
// /api/play/subs/{subID}, /api/play/subs/{subID}.vtt,
// /api/play/subs/{subID}.sup, etc — but the catalog row's `format`
// column is the source of truth for MIME. Extensions are useful
// for clients that infer renderer from URL (Media3's MimeType,
// hls.js track tags) and for cache keys.
//
// Range, ETag, If-Modified-Since all flow through http.ServeFile.
// Sibling files (VobSub .sub next to the .idx) are resolved
// in-handler when the request's extension picks the sibling.
//
// The id is resolved via katalog-api /api/v1/subtitles/{id}/asset.
// The only Postgres round-trip is the catalog lookup; the file
// itself never round-trips.
func (h *Handler) SidecarSubtitle(w http.ResponseWriter, r *http.Request) {
	subID := chi.URLParam(r, "subID")
	if subID == "" {
		http.Error(w, "missing subtitle id", http.StatusBadRequest)
		return
	}
	a, err := h.Catalog.SubtitleAssetByID(r.Context(), subID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			http.Error(w, "unknown subtitle id", http.StatusNotFound)
			return
		}
		http.Error(w, "catalog: "+err.Error(), http.StatusBadGateway)
		return
	}
	if heldElsewhere(w, r, a.ItemID) {
		return
	}
	clean := filepath.Clean(a.Path)
	// VobSub sibling: a request for /{id}.sub maps to the .sub file
	// next to the catalog row's .idx path. Anything else uses the
	// stored path directly.
	reqExt := strings.ToLower(filepath.Ext(r.URL.Path))
	if a.Format == "vobsub" && reqExt == ".sub" {
		clean = strings.TrimSuffix(clean, filepath.Ext(clean)) + ".sub"
	}
	// Allow under the media root — the library's share, which holds the
	// versions' subtitles (versions/<id>/subs/), the copies of the sidecar
	// files next to an original (sources/<id>/) and the arrivals — or in the
	// package store a deployment whose media root is still its old media/
	// folder serves its packages' subtitles from.
	if !h.servable(clean) {
		http.Error(w, "subtitle path outside allowed roots", http.StatusForbidden)
		return
	}
	st, err := os.Stat(clean)
	if err != nil {
		http.Error(w, "subtitle file missing", http.StatusNotFound)
		return
	}
	mime, known := sidecarSubtitleMIME[a.Format]
	if !known {
		http.Error(w, "unsupported subtitle format "+a.Format, http.StatusBadGateway)
		return
	}
	// The .sub bitmap half of a VobSub pair is binary, not text.
	if a.Format == "vobsub" && reqExt == ".sub" {
		mime = "application/octet-stream"
	}
	// A SubRip file at its .vtt URL is served as WebVTT (srt.go).
	if a.Format == "srt" && reqExt == ".vtt" {
		serveSRTAsWebVTT(w, r, clean, st)
		return
	}
	w.Header().Set("Content-Type", mime)
	// Subtitle bytes are immutable per package run; cache aggressively.
	// Range requests on the bitmap formats matter for big PGS files
	// (5–50 MB) where iOS / Android stream from disk rather than
	// pre-parsing in memory.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	http.ServeFile(w, r, clean)
}

// styledSubtitleMIME is the wire MIME of a styled original by the catalog's
// styledFormat: an ASS or an SSA script as AndroidX Media3 names both
// (MimeTypes.TEXT_SSA), which libass-based renderers (JASSUB on the web) read
// as text.
var styledSubtitleMIME = map[string]string{
	"ass": "text/x-ssa; charset=utf-8",
}

// StyledSubtitle serves a subtitle's styled original — the ASS or SSA script
// its package keeps beside its WebVTT file — at /api/play/subs/{subID}.ass,
// for a player that draws styles. The subtitle's own URL (.vtt) is
// unchanged; a subtitle without a styled original is 404 here. The script is
// served only from the subs/ of a package of the subtitle's title
// (packageFile), its links followed; a subtitle's id is new with every
// package, so it is cached for good, by the browser alone (private).
func (h *Handler) StyledSubtitle(w http.ResponseWriter, r *http.Request) {
	subID := chi.URLParam(r, "subID")
	if subID == "" {
		http.Error(w, "missing subtitle id", http.StatusBadRequest)
		return
	}
	a, err := h.Catalog.SubtitleAssetByID(r.Context(), subID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			http.Error(w, "unknown subtitle id", http.StatusNotFound)
			return
		}
		http.Error(w, "catalog: "+err.Error(), http.StatusBadGateway)
		return
	}
	if heldElsewhere(w, r, a.ItemID) {
		return
	}
	if a.StyledPath == "" {
		http.Error(w, "the subtitle has no styled original", http.StatusNotFound)
		return
	}
	ctype, known := styledSubtitleMIME[a.StyledFormat]
	if !known {
		http.Error(w, "unsupported styled subtitle format "+a.StyledFormat, http.StatusBadGateway)
		return
	}
	h.servePackageFile(w, r, a.ItemID, a.StyledPath, "subs", ctype, "private, max-age=31536000, immutable")
}

// fontMIME is the wire MIME of a package's font file by the catalog's format
// (RFC 8081); a font of no format is bytes.
var fontMIME = map[string]string{
	"ttf":   "font/ttf",
	"otf":   "font/otf",
	"ttc":   "font/collection",
	"woff":  "font/woff",
	"woff2": "font/woff2",
	"":      "application/octet-stream",
}

// Font serves a font file of the package an item plays at
// /api/play/fonts/{fontID}.{ext} (ext the font's format, bin for none of
// them: advisory, as a subtitle's is), for a player that draws styled
// subtitles. The id is resolved via katalog-api /api/v1/fonts/{id}/asset and
// the file served only from the subs/fonts/ of a package of the font's title
// (packageFile), its links followed. A font's id is the same for the same
// place in the same package, also in a package store's package made again,
// so a font is cached for a day, by the browser alone (private), and then
// asked for again — a 304 while it is unchanged, by its ETag (which
// chino-api's proxy passes on) or its time — not for good as a subtitle is.
func (h *Handler) Font(w http.ResponseWriter, r *http.Request) {
	fontID := chi.URLParam(r, "fontID")
	if fontID == "" {
		http.Error(w, "missing font id", http.StatusBadRequest)
		return
	}
	a, err := h.Catalog.FontAssetByID(r.Context(), fontID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			http.Error(w, "unknown font id", http.StatusNotFound)
			return
		}
		http.Error(w, "catalog: "+err.Error(), http.StatusBadGateway)
		return
	}
	if heldElsewhere(w, r, a.ItemID) {
		return
	}
	ctype, known := fontMIME[a.Format]
	if !known {
		http.Error(w, "unsupported font format "+a.Format, http.StatusBadGateway)
		return
	}
	h.servePackageFile(w, r, a.ItemID, a.Path, filepath.Join("subs", "fonts"), ctype, "private, max-age=86400")
}

// servePackageFile serves path, a file of the folder sub of a package of the
// item itemID (packageFile), as ctype, cached as cache says, its bytes taken
// for nothing but ctype (nosniff), with a validator a browser's revalidation
// is answered 304 by.
func (h *Handler) servePackageFile(w http.ResponseWriter, r *http.Request, itemID, path, sub, ctype, cache string) {
	real, err := h.packageFile(r.Context(), itemID, path, sub)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "file missing", http.StatusNotFound)
		return
	case errors.Is(err, errOutsidePackage):
		http.Error(w, "the file is no file of its title's package", http.StatusForbidden)
		return
	case err != nil:
		http.Error(w, "catalog: "+err.Error(), http.StatusBadGateway)
		return
	}
	st, err := os.Stat(real)
	if err != nil || !st.Mode().IsRegular() {
		http.Error(w, "file missing", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, st.Size(), st.ModTime().UnixNano()))
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	http.ServeFile(w, r, real)
}

// errOutsidePackage is a file that is no file of its title's package.
var errOutsidePackage = errors.New("outside the title's package")

// packageFile is path, a styled original's or a font's file as the catalog
// names it, every link of it followed, when it lies in the folder sub (subs,
// subs/fonts) of a package of the item itemID — the one it plays, or one a
// session may still finish on (katalog-api's playback, resolve.go) — and
// under a root packages are served from: a stored path is served only from
// the package it belongs to. The answer the resolver keeps is asked for
// again when it names no such folder: the item may be packaged anew since.
// It answers fs.ErrNotExist for a file that is not there, errOutsidePackage
// for one anywhere else.
func (h *Handler) packageFile(ctx context.Context, itemID, path, sub string) (string, error) {
	real, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	if !h.servableResolved(real) {
		return "", errOutsidePackage
	}
	for _, again := range []bool{false, true} {
		pb, err := h.Packages.item(ctx, itemID, again)
		if errors.Is(err, catalog.ErrNotFound) {
			return "", errOutsidePackage
		}
		if err != nil {
			return "", err
		}
		refs := append([]catalog.PackageRef{}, pb.Previous...)
		if pb.Package != nil {
			refs = append(refs, *pb.Package)
		}
		for _, ref := range refs {
			if dir, err := filepath.EvalSymlinks(filepath.Join(ref.Dir, sub)); err == nil && underRoot(real, dir) {
				return real, nil
			}
		}
	}
	return "", errOutsidePackage
}

// servableResolved is servable of a path whose links are followed, each root
// with its own followed too.
func (h *Handler) servableResolved(real string) bool {
	for _, root := range []string{legacyPackageStore, h.MediaRoot} {
		if root == "" {
			continue
		}
		if r, err := filepath.EvalSymlinks(root); err == nil && underRoot(real, r) {
			return true
		}
	}
	return false
}

// servable reports whether a clean path is one a subtitle of a package is
// served from: under the media root, or in the package store.
func (h *Handler) servable(clean string) bool {
	return underRoot(clean, legacyPackageStore) || (h.MediaRoot != "" && underRoot(clean, h.MediaRoot))
}

// legacyPackageStore is the package store of the packages from before the
// library, whose subtitles are served wherever the media root is; with the
// library the media root is the share and holds it. A variable only so
// tests can point it elsewhere.
var legacyPackageStore = "/var/lib/katalog/packages"

// underRoot reports whether the clean path is inside the folder root.
func underRoot(path, root string) bool {
	return strings.HasPrefix(path, filepath.Clean(root)+string(os.PathSeparator))
}

// EmbeddedSubtitle extracts an embedded subtitle stream to WebVTT and
// serves it, caching the output on disk so concurrent and repeat
// requests share a single ffmpeg invocation per (item, track, offset).
// Before the cache landed, a file with 26 embedded tracks would spawn
// 26 parallel ffmpeg processes the moment any client mounted them and
// OOM the pod; one per unique key keeps the pipeline bounded.
//
// Cache key includes startSec because the output cue timings shift
// by the same offset (the player asks for `?t=<sec>` after a quality
// switch / forced transcode where the new pipeline starts at that
// source-time). startSec=0 is the dominant case during normal
// playback and stays cached the longest under the sweeper.
func (h *Handler) EmbeddedSubtitle(w http.ResponseWriter, r *http.Request) {
	itemID := chi.URLParam(r, "itemId")
	idxStr := chi.URLParam(r, "streamIndex")
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		http.Error(w, "bad stream index", http.StatusBadRequest)
		return
	}
	// A package's subtitle sub<idx> when there is no original to read
	// (source.go): its WebVTT file, the one stream of it extracted alike.
	fromPackage := func(src *source) {
		sub := packageSubtitle(src.mf, idx)
		if sub == nil || sub.Format != "webvtt" {
			http.Error(w, "the package has no WebVTT subtitle "+idxStr, http.StatusNotFound)
			return
		}
		if h.Live.On() {
			// A WebVTT file already: its cues shifted in Go (webvtt.go).
			h.serveShiftedSubtitle(w, r, src.pkg.path(sub.Path), itemID+"#sub:"+idxStr)
			return
		}
		// Stream 0 of the subtitle's own file: cached under a key of its
		// own, the package's sub<idx>.
		h.serveSubtitleExtract(w, r, src.pkg.path(sub.Path), 0, src.key+"/sub"+idxStr, itemID+"#sub:"+idxStr)
	}
	path, err := h.Catalog.PrimaryAssetPath(r.Context(), itemID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			if h.noOriginal(w, r, itemID, fromPackage) {
				return
			}
			http.Error(w, "no playback asset for item", http.StatusNotFound)
			return
		}
		http.Error(w, "db: "+err.Error(), http.StatusInternalServerError)
		return
	}
	clean := filepath.Clean(path)
	if h.MediaRoot != "" && !strings.HasPrefix(clean, filepath.Clean(h.MediaRoot)+string(os.PathSeparator)) {
		// A server-side misconfiguration, not a client error: the asset is
		// registered at a path the stream service was not told to serve from.
		// Returning 403 made it read as a permissions problem and sent people
		// looking in entirely the wrong place.
		http.Error(w, "this file is stored outside the configured media root — "+
			"check MEDIA_ROOT on chino-stream", http.StatusInternalServerError)
		return
	}
	if _, err := os.Stat(clean); err != nil {
		if h.noOriginal(w, r, itemID, fromPackage) {
			return
		}
		http.Error(w, "file missing on filesystem", http.StatusNotFound)
		return
	}
	if h.Live.On() {
		h.serveLiveSubtitle(w, r, clean, idx, itemID, itemID+"#sub:"+idxStr)
		return
	}
	h.serveSubtitleExtract(w, r, clean, idx, itemID, itemID+"#sub:"+idxStr)
}

// errProgressiveMoved answers a progressive transcode with LIVE_WORKER_MODE on.
var errProgressiveMoved = errors.New("progressive transcoding moved to HLS")

// subtitleStart is a subtitle request's ?t=, whole seconds, as it always was.
func subtitleStart(r *http.Request) int {
	if v := r.URL.Query().Get("t"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

// subtitleHeaders are a subtitle answer's headers: a document from ?t= on is
// kept five minutes, from the start an hour.
func subtitleHeaders(w http.ResponseWriter, startSec int) {
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	if startSec > 0 {
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
}

// serveLiveSubtitle serves the subtitle stream idx of the original src as
// WebVTT from ?t= on, made by the live worker (POST /v1/subtitle) and cached
// under key in a folder of the live pipeline's. A stream the worker cannot
// make (a bitmap one: 422) answers 502, as a failed extraction always did.
func (h *Handler) serveLiveSubtitle(w http.ResponseWriter, r *http.Request, src string, idx int, key, label string) {
	startSec := subtitleStart(r)
	req := api.SubtitleRequest{Source: api.Source{Path: src}, Stream: idx, StartSec: float64(startSec)}
	produce := func(ctx context.Context) ([]byte, error) { return h.Live.subtitleVTT(ctx, req) }
	var body []byte
	var err error
	if h.CacheDir == "" {
		body, err = produce(r.Context())
	} else {
		path := h.liveSubCachePath(key, idx, startSec)
		err = h.ensureLiveSubtitle(r.Context(), path, produce)
		if err == nil {
			body, err = os.ReadFile(path)
		}
	}
	if err != nil {
		log.Printf("subtitle %s (live): %v", label, err)
		status, retry := liveStatus(err)
		switch status {
		case http.StatusServiceUnavailable:
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int((retry+time.Second-1)/time.Second))))
			http.Error(w, "subtitle extract busy", status)
		case http.StatusGatewayTimeout:
			http.Error(w, "subtitle extract timed out", status)
		default:
			http.Error(w, "subtitle extract failed", http.StatusBadGateway)
		}
		return
	}
	subtitleHeaders(w, startSec)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ensureLiveSubtitle writes produce's document to path unless it is there,
// one at a time per path.
func (h *Handler) ensureLiveSubtitle(ctx context.Context, path string, produce func(context.Context) ([]byte, error)) error {
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		return nil
	}
	mu := h.subLockFor(path)
	mu.Lock()
	defer mu.Unlock()
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		return nil
	}
	body, err := produce(ctx)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, body)
}

// liveSubCachePath is subCachePath's folder of the live pipeline.
func (h *Handler) liveSubCachePath(itemID string, idx, startSec int) string {
	hash := sha1.Sum([]byte(itemID))
	id := hex.EncodeToString(hash[:8])
	return filepath.Join(h.CacheDir, id, "sub"+liveSuffix, fmt.Sprintf("%d_%d.vtt", idx, startSec))
}

// maxPackageSubtitle bounds a package's WebVTT file read whole to be shifted.
const maxPackageSubtitle = 16 << 20

// serveShiftedSubtitle serves a package's WebVTT file from ?t= on, its cues
// shifted in Go (webvtt.go).
func (h *Handler) serveShiftedSubtitle(w http.ResponseWriter, r *http.Request, path, label string) {
	startSec := subtitleStart(r)
	st, err := os.Stat(path)
	if err != nil {
		http.Error(w, "subtitle file missing", http.StatusNotFound)
		return
	}
	if st.Size() > maxPackageSubtitle {
		http.Error(w, "subtitle file too large", http.StatusBadGateway)
		return
	}
	doc, err := os.ReadFile(path)
	if err == nil {
		doc, err = shiftWebVTT(doc, float64(startSec))
	}
	countRemux("subtitle", err)
	if err != nil {
		log.Printf("subtitle %s (live): %v", label, err)
		http.Error(w, "subtitle extract failed", http.StatusBadGateway)
		return
	}
	subtitleHeaders(w, startSec)
	w.Header().Set("Content-Length", strconv.Itoa(len(doc)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc)
}

// serveSubtitleExtract serves the subtitle stream idx of the file src as
// WebVTT from ?t= on (see EmbeddedSubtitle), cached under key.
func (h *Handler) serveSubtitleExtract(w http.ResponseWriter, r *http.Request, src string, idx int, key, label string) {
	clean := src
	startSec := 0
	if v := r.URL.Query().Get("t"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			startSec = n
		}
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	if startSec > 0 {
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}

	// Fall back to the streaming path if no CacheDir is configured —
	// keeps the handler functional in tests / dev where the operator
	// hasn't wired up an HLSCacheDir.
	if h.CacheDir == "" {
		w.WriteHeader(http.StatusOK)
		cmd := BuildEmbeddedSubtitleFFmpeg(r.Context(), h.FFmpegBin, clean, idx, startSec)
		if err := PipeFFmpegTo(cmd, w, label); err != nil {
			log.Printf("subtitle extract %s: %v", label, err)
		}
		return
	}

	cachePath := h.subCachePath(key, idx, startSec)
	if err := h.ensureSubtitleCached(r.Context(), clean, idx, startSec, label, cachePath); err != nil {
		log.Printf("subtitle extract %s: %v", label, err)
		http.Error(w, "subtitle extract failed", http.StatusBadGateway)
		return
	}
	f, err := os.Open(cachePath)
	if err != nil {
		http.Error(w, "subtitle cache read", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	if st != nil {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// subCachePath mirrors HLSHandler.cachePath's sharded layout so the
// existing cache sweeper picks up these files. Keys include the
// pipeline version so a future change to ffmpeg subtitle flags
// invalidates old entries automatically.
func (h *Handler) subCachePath(itemID string, idx, startSec int) string {
	hash := sha1.Sum([]byte(itemID))
	id := hex.EncodeToString(hash[:8])
	leaf := fmt.Sprintf("%d_%d.vtt", idx, startSec)
	return filepath.Join(h.CacheDir, id, "sub-"+subPipelineVersion, leaf)
}

func (h *Handler) subLockFor(key string) *sync.Mutex {
	mu, _ := h.subLocks.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// ensureSubtitleCached writes the extracted VTT to cachePath if it's
// missing. Concurrent callers for the same (item, idx, startSec) all
// block on a single mutex; the loser of the lock race re-checks the
// file on entry and serves from disk without re-running ffmpeg.
func (h *Handler) ensureSubtitleCached(ctx context.Context, src string, idx, startSec int, label, cachePath string) error {
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		return nil
	}
	mu := h.subLockFor(cachePath)
	mu.Lock()
	defer mu.Unlock()
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), "sub-*.vtt.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cmd := BuildEmbeddedSubtitleFFmpeg(ctx, h.FFmpegBin, src, idx, startSec)
	if err := PipeFFmpegTo(cmd, tmp, label); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// noOriginal answers a request for the item itemID that has no original to
// read (none, retired, gone from the storage) from its package: serve, when
// set, serves it; without serve only the original can answer and it is 404
// errNeedsOriginal. 404 errNotPlayable when katalog-api names a package that
// cannot be read. false when the item has no package either: the caller
// answers as it did.
func (h *Handler) noOriginal(w http.ResponseWriter, r *http.Request, itemID string, serve func(*source)) bool {
	src, notPlayable := packageSource(r.Context(), h.Packages, itemID, r.URL.Query().Get("v"))
	switch {
	case src != nil && serve != nil:
		serve(src)
	case src != nil:
		http.Error(w, errNeedsOriginal.Error(), http.StatusNotFound)
	case notPlayable:
		http.Error(w, errNotPlayable.Error(), http.StatusNotFound)
	default:
		return false
	}
	return true
}

// Info returns the codec probe + dispatch decision as JSON so the player
// can show the user why (or why not) the file is being transcoded.
//
// Four modes are reported:
//   - "packaged"   → the analyzer has built a pre-segmented CMAF tree
//     under /var/lib/katalog/packages/{id}/. The player
//     serves video + audio as static byte-range fetches
//     from disk. No request-time ffmpeg. For a ladder,
//     qualities lists Auto and the rungs the client may
//     pick (?q=<name>), default_quality is "auto".
//   - "transcode"  → legacy on-demand path. Source codec isn't browser-
//     compatible, so chino-stream runs ffmpeg per
//     window to produce HLS segments on the fly.
//   - "remux"      → video is client-OK but audio or container isn't.
//     The HLS fallback runs the same window transcoder
//     as "transcode", video included (see Master).
//   - "passthrough" → everything client-OK: /copy/ stream copy.
//
// The packaged check is cheap (a cached katalog-api answer and a stat of
// the package's .complete) and runs first, before the original is looked
// up, so a packaged item doesn't kick off an ffprobe just to be told
// something it doesn't apply to, and plays once its original is retired.
//
// In every mode pictureArea says where the picture is in the frame the
// client is served, where katalog-api's answer has its area and the frame
// is of the shape measured (picturearea.go).
func (h *Handler) Info(w http.ResponseWriter, r *http.Request) {
	itemID := chi.URLParam(r, "itemId")
	if itemID == "" {
		http.Error(w, "missing itemId", http.StatusBadRequest)
		return
	}
	// Packaged mode dispatches before the original is looked up at all —
	// an item whose original is retired has none — but only when the
	// client can actually decode the packaged codec. Otherwise we'd
	// advertise mode=packaged to a phone that can't play HEVC, the player
	// would happily mount the static stream, and the user would stare at
	// a black frame at 00:00.
	infoCaps := ParseCaps(r.URL.Query().Get("caps"))
	p, mf, answer, err := h.Packages.itemPackageManifest(r.Context(), itemID, "")
	if p != nil {
		if packagedPlayableBy(mf, infoCaps) {
			if mf != nil {
				writePackagedInfo(w, p, mf, infoCaps, r.URL.Query().Get("q"), answer.PictureArea)
				return
			}
			// Manifest unreadable — fall through to the source-side probe
			// so the player at least gets *some* info, even if the
			// pipeline label is wrong.
			log.Printf("packaged manifest of %s unreadable: %s", itemID, p.path(p.record))
		}
	} else if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		log.Printf("resolve %s: %v", itemID, err)
	}
	// On the fly the picture area is that answer's too - katalog-api's, as
	// it is cached; none when it could not say - of the frame played there:
	// the package's top rendition, or the original's.
	area := answer.PictureArea

	planner := h.HLS
	if planner == nil {
		planner = &HLSHandler{CacheDir: h.CacheDir, FFprobeBin: h.FFprobeBin, Live: h.Live, UseNVENC: h.UseNVENC}
	}
	// No original to read: the package, transcoded on the fly.
	fromPackage := func(src *source) {
		planner.writePackageSourceInfo(w, r, src, infoCaps, area)
	}
	path, err := h.Catalog.PrimaryAssetPath(r.Context(), itemID, bearerFrom(r))
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			if h.noOriginal(w, r, itemID, fromPackage) {
				return
			}
			http.Error(w, "no playback asset for item", http.StatusNotFound)
			return
		}
		http.Error(w, "db: "+err.Error(), http.StatusInternalServerError)
		return
	}
	clean := filepath.Clean(path)
	if h.MediaRoot != "" && !strings.HasPrefix(clean, filepath.Clean(h.MediaRoot)+string(os.PathSeparator)) {
		// A server-side misconfiguration, not a client error: the asset is
		// registered at a path the stream service was not told to serve from.
		// Returning 403 made it read as a permissions problem and sent people
		// looking in entirely the wrong place.
		http.Error(w, "this file is stored outside the configured media root — "+
			"check MEDIA_ROOT on chino-stream", http.StatusInternalServerError)
		return
	}

	if _, err := os.Stat(clean); err != nil {
		if h.noOriginal(w, r, itemID, fromPackage) {
			return
		}
		http.Error(w, "file missing on filesystem", http.StatusNotFound)
		return
	}
	probe, err := RunFFprobe(r.Context(), h.FFprobeBin, clean)
	if err != nil {
		http.Error(w, "ffprobe: "+err.Error(), http.StatusBadGateway)
		return
	}
	// /play/info is the first call the client makes — use its caps
	// hint (same format as master.m3u8's ?caps=) so the mode + reason
	// returned match what the player will actually get when it asks
	// for master.m3u8 a moment later. The plan is the master's
	// (planOnTheFly): reading it warms the original's stream copy index,
	// so the master and the first segment find it made.
	src := &source{key: itemID, file: clean, probe: &probe}
	q := r.URL.Query().Get("q")
	plan := planner.planOnTheFly(r.Context(), src, infoCaps, q)
	// Asked for a lower rung, the client has the ladder listed: q=high is
	// "Original" where it plays the original as it is, as its master names
	// it - the stream copy a client steps down from and back up to.
	highOriginal := q != "" && q != "high" && planner.playsOriginal(src, planner.planOnTheFly(r.Context(), src, infoCaps, "high"))
	planner.writeSourceInfo(w, filepath.Base(clean), &probe, plan.mode, plan.reason, nil, infoCaps.MaxVideoHeight(), highOriginal, area)
}

// writePackageSourceInfo answers /play/info for the package src played on
// the fly, an item's or an extra's, for a client with caps: the plan of the
// master it is served (planOnTheFly, the request's q), the package's title,
// its audio tracks as that master serves them, and pictureArea of
// katalog-api's area for the frame transcoded, the package's top rendition.
func (h *HLSHandler) writePackageSourceInfo(w http.ResponseWriter, r *http.Request, src *source, caps Caps, area *catalog.PictureArea) {
	plan := h.planOnTheFly(r.Context(), src, caps, r.URL.Query().Get("q"))
	title := src.mf.Title
	if title == "" && src.pkg.library() {
		title, _ = libraryTitle(src.pkg.dir)
	}
	// A client that decodes the package's 5.1 companions is served them with
	// the stereo tracks (onTheFlyUnion): listed so. A native player gets them
	// as a second group of the same tracks (onTheFlyMirror): its tracks as
	// ever, each a companion plays there marked "surround".
	var audio []map[string]any
	if union := onTheFlyUnion(src, caps); union != nil {
		audio = onTheFlyInfoTracks(union)
	} else if mirror := onTheFlyMirror(src, caps); mirror != nil {
		audio = infoTracks(src.probe.AudioTracks, audioRenditionNames(src.probe.AudioTracks))
		for i, c := range mirror {
			if i < len(audio) && c.companion() {
				audio[i]["surround"] = map[string]any{"group": onTheFlySurroundGroup, "rendition": c.rendition,
					"codec": codecName(c.codec), "channels": c.channels}
			}
		}
	}
	h.writeSourceInfo(w, title, src.probe, plan.mode, plan.reason, audio, caps.MaxVideoHeight(), false, area)
}

// writeSourceInfo answers /play/info for an on-the-fly source: its file
// name (a package's title), its probe, the mode and why. audio, when set,
// lists the audio tracks the client is served instead of the probe's
// (onTheFlyInfoTracks), audio_codec the one it starts on. maxHeight is the
// client's HW decoder cap (?caps=), which the ladder's frames keep under.
// The ladder is named for the live worker when LIVE_WORKER_MODE is on, as
// the master sends a new session there (a worker not ready sends it to
// ffmpeg, which names the rungs alike but for a source of unknown size).
// highOriginal names q=high "Original": it plays the original as it is
// (playsOriginal), whatever rung was asked for. The live worker and the
// encoder are those of this pipeline, which plays the session. pictureArea
// is katalog-api's picture area (area) as fractions of the source's frame,
// whose shape every rung keeps (infoPictureArea).
func (h *HLSHandler) writeSourceInfo(w http.ResponseWriter, filename string, probe *Probe, mode, reason string, audio []map[string]any, maxHeight int, highOriginal bool, area *catalog.PictureArea) {
	// Surface the available quality rungs so the client can render a
	// picker, each named by the frame it encodes for this source and
	// client (onTheFlyQualities), as its master names its variant.
	// Passthrough ignores the q parameter. Remux honours it on the HLS
	// path (it runs the same ladder) but is not offered the picker: that
	// would change what clients show for these titles, and remux should
	// stream-copy video eventually (see Master).
	var ladder []map[string]string
	if mode == "transcode" {
		ladder = onTheFlyQualities(probe, maxHeight, h.Live.On(), highOriginal)
	}
	// Encoder hint for the Playback info dialog. Meaningful for the
	// transcode and remux paths (both run the video encoder on HLS);
	// for passthrough nothing is re-encoded.
	encoder := "libx264"
	if h.UseNVENC {
		encoder = "h264_nvenc"
	}
	audioCodec := probe.AudioCodec
	if audio == nil {
		audio = infoTracks(probe.AudioTracks, audioRenditionNames(probe.AudioTracks))
	} else {
		audioCodec = startCodec(audio)
	}
	info := map[string]any{
		"filename":        filename,
		"container":       probe.Container,
		"video_codec":     probe.VideoCodec,
		"audio_codec":     audioCodec,
		"width":           probe.Width,
		"height":          probe.Height,
		"duration_ms":     probe.DurationMs,
		"mode":            mode,
		"reason":          reason,
		"qualities":       ladder,
		"default_quality": "high",
		"audio_tracks":    audio,
		"subtitle_tracks": infoTracks(probe.SubtitleTracks, subtitleNames(probe.SubtitleTracks)),
		"encoder":         encoder,
	}
	if pa := infoPictureArea(area, probe.Width, probe.Height); pa != nil {
		info["pictureArea"] = pa
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// infoTracks are a source's tracks as /play/info lists them: as ffprobe
// found them, each with its name - an audio track's the master's NAME for
// it - and title the same name, for a client that reads title, and its
// language with the script and the region its title names where its tag
// names none (trackTag: "pt-BR" for a "por" track titled "PT-BR"), as its
// name says them. The source's title as it is, free text that is often its
// codec ("AC3 5.1 @ 640 Kbps"), is never a label.
func infoTracks(tracks []TrackInfo, names []string) []map[string]any {
	out := make([]map[string]any, 0, len(tracks))
	for i, t := range tracks {
		e := map[string]any{"index": t.Index, "codec": t.Codec, "language": trackTag(t.Language, t.Title), "name": names[i], "title": names[i]}
		if t.Default {
			e["default"] = true
		}
		if t.Forced {
			e["forced"] = true
		}
		if t.Channels != 0 {
			e["channels"] = t.Channels
		}
		out = append(out, e)
	}
	return out
}

// subtitleNames are the names of a source's subtitle tracks
// (subtitleDisplayName: "English", "English · SDH", "English (forced)").
func subtitleNames(tracks []TrackInfo) []string {
	names := make([]string, len(tracks))
	for i, t := range tracks {
		names[i] = subtitleDisplayName(t.Language, t.Title, t.Forced)
	}
	return names
}

// passthrough streams the file directly with full byte-range support
// (Spring's old behaviour, ported to Go).
func (h *Handler) passthrough(w http.ResponseWriter, r *http.Request, path string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "open: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		http.Error(w, "stat: "+err.Error(), http.StatusInternalServerError)
		return
	}
	size := stat.Size()
	ct := mime.TypeByExtension(filepath.Ext(path))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")

	rng := r.Header.Get("Range")
	if rng == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		n, _ := io.Copy(w, f)
		metrics.BytesServed.WithLabelValues("passthrough").Add(float64(n))
		return
	}
	start, end, ok := parseRange(rng, size)
	if !ok {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
		http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		http.Error(w, "seek: "+err.Error(), http.StatusInternalServerError)
		return
	}
	length := end - start + 1
	w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(size, 10))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusPartialContent)
	n, _ := io.CopyN(w, f, length)
	metrics.BytesServed.WithLabelValues("passthrough").Add(float64(n))
}

// transcode runs ffmpeg with the chosen mode and streams the fragmented
// MP4 output. No Range support — Content-Length is unknown until ffmpeg
// finishes, so we use chunked transfer. `q` and `startSec` come from
// the client; the client uses them to step down quality on stalls and to
// resume from the current playback position after a switch.
func (h *Handler) transcode(w http.ResponseWriter, r *http.Request, path, mode, itemID string, q Quality, startSec, audioIdx int) {
	if r.Header.Get("Range") != "" {
		// Browsers issue a Range probe on the very first request. For
		// transcoded streams we can't seek arbitrarily, so reply 200 OK
		// and let the player play forward. Returning 416 would cause the
		// browser to abort.
		w.Header().Set("X-Stream-Range", "ignored-during-transcode")
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	cmd := BuildFFmpeg(r.Context(), h.FFmpegBin, h.TranscodePreset, h.AACEncoder, path, mode, q, startSec, audioIdx)
	log.Printf("play %s: %s q=%s start=%ds audio=%d", itemID, mode, q.Name, startSec, audioIdx)

	metrics.TranscodesActive.Inc()
	defer metrics.TranscodesActive.Dec()
	sessionStart := time.Now()
	cw := &countingWriter{w: w, mode: mode}
	if err := PipeFFmpegTo(cmd, cw, itemID); err != nil {
		// At this point headers are already flushed — best we can do is log.
		// ClientAbortedError is normal (browser scrubbed/closed).
		log.Printf("play %s: %s pipe ended: %v", itemID, mode, err)
	}
	metrics.TranscodeDuration.WithLabelValues(mode).Observe(time.Since(sessionStart).Seconds())
}

// countingWriter wraps an http.ResponseWriter to bump the per-mode bytes
// counter as ffmpeg writes its chunked output. Stays a writer-only adapter
// (no need to surface http.Flusher etc. — ffmpeg writes fast enough that
// the underlying writer's buffering is fine).
type countingWriter struct {
	w    interface{ Write([]byte) (int, error) }
	mode string
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		metrics.BytesServed.WithLabelValues(c.mode).Add(float64(n))
	}
	return n, err
}

// parseRange handles `bytes=start-end`, `bytes=start-`, `bytes=-suffix`.
// Returns inclusive start..end (both bounds within file).
func parseRange(h string, size int64) (start, end int64, ok bool) {
	if !strings.HasPrefix(h, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(h, "bytes=")
	if i := strings.IndexByte(spec, ','); i >= 0 {
		spec = spec[:i]
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false
	}
	s, e := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])
	if s == "" {
		n, err := strconv.ParseInt(e, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		start = size - n
		if start < 0 {
			start = 0
		}
		end = size - 1
	} else {
		ss, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		start = ss
		if e == "" {
			end = size - 1
		} else {
			ee, err := strconv.ParseInt(e, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			end = ee
		}
	}
	if start < 0 || end >= size || start > end {
		return 0, 0, false
	}
	_ = passthroughBuf
	return start, end, true
}
