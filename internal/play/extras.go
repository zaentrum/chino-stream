package play

import (
	"cmp"
	"context"
	"errors"
	"log"
	"net/http"
	"regexp"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
)

// A title's extras: its trailers, teasers, featurettes and other bonus
// material, each a file of its own that katalog-manager has packaged apart
// from the title. katalog-api says where an extra's package is
// (/api/v1/extras/{extraId}/playback, resolve.go) and whose extra it is:
// in the library <title>/extras/<extraId>/, read by its package.json; before
// it the package store's extras/{shard2}/{extraId}/, read by its
// manifest.json. Either is laid out as an item's package, without trickplay.
// It is served under its title's id, with the routes of an item's packaged
// renditions, and its /info:
//
//	/api/play/{itemId}/extras/{extraId}/master.m3u8
//	/api/play/{itemId}/extras/{extraId}/info
//	/api/play/{itemId}/extras/{extraId}/{vN|aN|sN}/playlist.m3u8
//	/api/play/{itemId}/extras/{extraId}/{vN|aN}/iframes.m3u8, init.mp4, seg-{n}.m4s
//	/api/play/{itemId}/extras/{extraId}/{sN}/seg-{n}.vtt
//
// Every one of them answers 404 unless extraId is a UUID, katalog-api
// answers it as an extra of itemId (it answers only extras packaged and not
// removed), and its package is complete (.complete, which only the folder
// can say). chino-api holds a viewer to the rating of the title in the URL;
// the title check makes that the extra's own title, so an extra never plays
// under another one. A file missing from the folder answered resolves the
// extra once more, as an item's does.
//
// The master is the client's share of the extra's ladder (serveLadder: the
// rungs it decodes at its heights, or the one ?q= names), every URI in it
// carrying the request's query (the stream token, caps, q). An extra is
// packaged HEVC only, as a title is, so a client that decodes none of its
// rungs is served the live path an item's package has (source.go): the
// on-the-fly master and its renditions, transcoded from the extra's package,
// under the extra's own routes:
//
//	/api/play/{itemId}/extras/{extraId}/{high|medium|low}/index.m3u8, init.mp4, {n}.m4s
//	/api/play/{itemId}/extras/{extraId}/audio/{n}/index.m3u8, init.mp4, {n}.m4s
//
// Its /info is a title's /play/info of its package as the master serves it:
// packaged, or for a client that decodes none of its rungs on the fly, by
// the same ?caps= and ?q=, with the picture area katalog-api answers for the
// extra.
//
// An extra is no item: katalog-api lists it in neither the packaged ids nor
// answers it as an item, so it is not in the Zap pool, and
// /api/play/{extraId}/… finds no package.

// uuidPattern is the text form of a UUID, the only form an extra's id takes.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// extraRoutes are the routes of one extra, mounted under
// /api/play/{itemId}/extras/{extraId}.
func (h *HLSHandler) extraRoutes(r chi.Router) {
	r.Get("/master.m3u8", h.ExtraMaster)
	r.Get("/info", h.ExtraInfo)
	// The live path from the extra's package (requestSource reads extraId).
	r.Get("/{quality:(high|medium|low)}/index.m3u8", h.Playlist)
	r.Get("/{quality:(high|medium|low)}/init.mp4", h.InitSegment)
	r.Get("/{quality:(high|medium|low)}/{seg:[0-9]+}.m4s", h.Segment)
	r.Get("/audio/{audioIdx:[0-9]+}/index.m3u8", h.AudioPlaylist)
	r.Get("/audio/{audioIdx:[0-9]+}/init.mp4", h.AudioInitSegment)
	r.Get("/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s", h.AudioSegment)
	r.Get("/{rendId:[vas][0-9]+}/playlist.m3u8", h.ExtraRenditionPlaylist)
	r.Get("/{rendId:[va][0-9]+}/iframes.m3u8", h.ExtraIframesPlaylist)
	r.Get("/{rendId:[va][0-9]+}/init.mp4", h.ExtraInitSegment)
	r.Get("/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s", h.ExtraSegment)
	r.Get("/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt", h.ExtraSubtitleSegment)
}

// extraPackage is the package of the extra extraID of the title itemID, nil
// when there is none to serve: extraID is no UUID, katalog-api knows no such
// packaged extra or answers it as another title's, or its package is not
// complete. err when katalog-api could not say. force asks katalog-api
// again (a file was missing from the folder it answered).
func (h *HLSHandler) extraPackage(ctx context.Context, itemID, extraID string, force bool) (*pkgDir, error) {
	if !uuidPattern.MatchString(extraID) {
		return nil, nil
	}
	x, err := h.Packages.extra(ctx, extraID, force)
	if errors.Is(err, catalog.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if x.ItemID == "" || x.ItemID != itemID {
		return nil, nil
	}
	ref := catalog.PackageRef{Dir: x.Dir, File: x.File, Record: x.Record}
	if ok, err := h.Packages.ready(ctx, ref, true); !ok {
		return nil, unreadOf(itemID+" extra "+extraID, err)
	}
	return pkgDirOf(ref), nil
}

// extraFile is the file rel of the package of the extra r names, and the
// retry to serve it with should it be missing there (packagedFile); "" when
// that extra is not one to serve (extraPackage), which it has answered 404,
// or 502 when katalog-api could not say.
func (h *HLSHandler) extraFile(w http.ResponseWriter, r *http.Request, rel ...string) (string, func() (string, error)) {
	p := h.servedExtra(w, r)
	if p == nil {
		return "", nil
	}
	if tall, err := tallFile(r.Context(), p, capsOf(r), rel); err != nil {
		packagedError(w, err)
		return "", nil
	} else if tall {
		refuseTaller(w)
		return "", nil
	}
	return h.extraRetry(r, p, rel...)
}

// servedExtra is the package of the extra r names (extraPackage), nil when
// it has answered 404 (none to serve) or 502 (katalog-api could not say).
func (h *HLSHandler) servedExtra(w http.ResponseWriter, r *http.Request) *pkgDir {
	p, err := h.extraPackage(r.Context(), chi.URLParam(r, "itemId"), chi.URLParam(r, "extraId"), false)
	if err != nil {
		packagedError(w, err)
		return nil
	}
	if p == nil {
		http.Error(w, "extra not found", http.StatusNotFound)
	}
	return p
}

// extraRetry is the file rel of the extra's package p and the retry to serve
// it with should it be missing: the extra resolved once more.
func (h *HLSHandler) extraRetry(r *http.Request, p *pkgDir, rel ...string) (string, func() (string, error)) {
	return p.path(rel...), func() (string, error) {
		h.Packages.forgetComplete(p.dir)
		again, err := h.extraPackage(r.Context(), chi.URLParam(r, "itemId"), chi.URLParam(r, "extraId"), true)
		if unread(err) {
			return "", err
		}
		if err != nil || again == nil || again.dir == p.dir {
			return "", unheard(err)
		}
		if tall, err := tallFile(r.Context(), again, capsOf(r), rel); tall || err != nil {
			return "", err
		}
		return again.path(rel...), nil
	}
}

// ExtraMaster serves an extra's master as the client is served it: its
// share of the ladder for ?caps= and ?q=, every URI carrying the query; for
// a client that decodes none of its rungs the on-the-fly master of the
// extra's package (see the top of this file).
func (h *HLSHandler) ExtraMaster(w http.ResponseWriter, r *http.Request) {
	p := h.servedExtra(w, r)
	if p == nil {
		return
	}
	caps := capsOf(r)
	mf, err := readPkgManifest(r.Context(), p)
	if err != nil {
		mf = nil
	}
	caps = caps.of(r.Context(), p, mf)
	if away := cmp.Or(unheard(err), caps.away); away != nil {
		packagedError(w, away)
		return
	}
	if mf != nil && len(mf.Renditions.Video) > 0 && !packagedPlayableBy(mf, caps) {
		probe := packageProbe(mf)
		src := &source{key: sourceKey("extra/"+chi.URLParam(r, "extraId"), p), pkg: p, mf: mf, probe: &probe}
		h.serveOnTheFlyMaster(w, r, src, caps)
		return
	}
	path, retry := h.extraRetry(r, p, "hls", "master.m3u8")
	q := r.URL.Query().Get("q")
	// the body is built from the record too: its identity is the variant
	servePlaylistCachedVariant(w, r, path, r.URL.RawQuery, retry, recordVariant(mf), func(body string) string {
		return nameVariants(serveLadder(toldMaster(body), caps, q, twinsOf(mf)).body, originalRungs(mf))
	})
}

// ExtraInfo answers an extra's /info as Info answers a title's /play/info,
// for the client the master serves (ExtraMaster): the packaged info of its
// package (writePackagedInfo), or for a client that decodes none of its
// rungs the on-the-fly master's (writePackageSourceInfo), by ?caps= and ?q=
// alike; its pictureArea from katalog-api's answer for the extra. 404 and
// 502 as the extra's other routes (servedExtra).
func (h *HLSHandler) ExtraInfo(w http.ResponseWriter, r *http.Request) {
	p := h.servedExtra(w, r)
	if p == nil {
		return
	}
	extraID := chi.URLParam(r, "extraId")
	// The answer servedExtra was given, as it is cached.
	var area *catalog.PictureArea
	if x, err := h.Packages.extra(r.Context(), extraID, false); err == nil {
		area = x.PictureArea
	}
	caps := capsOf(r)
	mf, err := readPkgManifest(r.Context(), p)
	if err != nil {
		// Its master is served as packaged then, and so it is described:
		// by the master alone.
		log.Printf("extra %s: its record cannot be read: %v", extraID, err)
		mf = &pkgmanifest.Manifest{}
	}
	caps = caps.of(r.Context(), p, mf)
	if away := cmp.Or(unheard(err), caps.away); away != nil {
		packagedError(w, away)
		return
	}
	if len(mf.Renditions.Video) > 0 && !packagedPlayableBy(mf, caps) {
		probe := packageProbe(mf)
		src := &source{key: sourceKey("extra/"+extraID, p), pkg: p, mf: mf, probe: &probe}
		h.writePackageSourceInfo(w, r, src, caps, area, "", false)
		return
	}
	writePackagedInfo(w, r, p, mf, caps, r.URL.Query().Get("q"), area, "", false)
}

// ExtraRenditionPlaylist serves the media playlist of an extra's video,
// audio or WebVTT rendition, its URIs carrying the query.
func (h *HLSHandler) ExtraRenditionPlaylist(w http.ResponseWriter, r *http.Request) {
	if path, retry := h.extraFile(w, r, "hls", chi.URLParam(r, "rendId"), "playlist.m3u8"); path != "" {
		serveRenditionPlaylist(w, r, path, retry)
	}
}

// ExtraIframesPlaylist serves the I-frame playlist of an extra's video rung.
func (h *HLSHandler) ExtraIframesPlaylist(w http.ResponseWriter, r *http.Request) {
	if path, retry := h.extraFile(w, r, "hls", chi.URLParam(r, "rendId"), "iframes.m3u8"); path != "" {
		serveIframesPlaylist(w, r, path, retry)
	}
}

// ExtraInitSegment serves the init.mp4 of an extra's video or audio
// rendition.
func (h *HLSHandler) ExtraInitSegment(w http.ResponseWriter, r *http.Request) {
	if path, retry := h.extraFile(w, r, "hls", chi.URLParam(r, "rendId"), "init.mp4"); path != "" {
		serveInitSegment(w, r, path, retry)
	}
}

// ExtraSegment serves one media segment of an extra's video or audio
// rendition (seg-NNNNN.m4s, as shaka names them), ranges and all.
func (h *HLSHandler) ExtraSegment(w http.ResponseWriter, r *http.Request) {
	if path, retry := h.extraFile(w, r, "hls", chi.URLParam(r, "rendId"), "seg-"+chi.URLParam(r, "seg")+".m4s"); path != "" {
		servePackagedStaticRetry(w, r, path, retry, "video/iso.segment", "segment not found")
	}
}

// ExtraSubtitleSegment serves one WebVTT segment of an extra's subtitle
// rendition (sN).
func (h *HLSHandler) ExtraSubtitleSegment(w http.ResponseWriter, r *http.Request) {
	if path, retry := h.extraFile(w, r, "hls", chi.URLParam(r, "rendId"), "seg-"+chi.URLParam(r, "seg")+".vtt"); path != "" {
		servePackagedStaticRetry(w, r, path, retry, "text/vtt; charset=utf-8", "subtitle segment not found")
	}
}
