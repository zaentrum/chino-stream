package play

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
)

// A request held to a highest quality (auth.MaxHeight) is served no picture
// taller than that, by the height a quality is named by (namedHeight): a
// 1920x800 film is 1080p. The client counts as one that decodes nothing
// taller:
//
//   - a package's renditions are decided once (of, overLimit), for its master,
//     /info, playback and files alike: by the frame the record gives one and
//     the one its master does, either being over, one neither gives over too;
//   - a package's master and /info leave the taller rungs out, and a q that
//     names one plays the ladder (serveLadder, rungPlayable);
//   - a package with no rung within the limit, or a master with none left,
//     plays on the fly (packagedPlayableBy), at the size its master gives
//     where its record gives none (sizedByMaster);
//   - a playlist, I-frame playlist, init or segment of a taller rung answers
//     403 by its own address (tallRendition);
//   - an original taller than the limit is encoded within it, never copied
//     (planOnTheFly), and its copy routes answer 403;
//   - the transcode ladder encodes within the limit (Caps.MaxVideoHeight).
//
// What has no known size is not within a limit: such a rung is left out and
// refused, such a source neither copied nor encoded.

// capsOf are the client's caps (?caps=) with the limit r is held to.
func capsOf(r *http.Request) Caps {
	c := ParseCaps(r.URL.Query().Get("caps"))
	c.Limit = auth.MaxHeight(r)
	return c
}

// fits reports whether a w×h frame is within the limit: always without one,
// never a frame whose height is not known.
func (c Caps) fits(w, h int) bool {
	if c.Limit <= 0 {
		return true
	}
	p := namedHeight(w, h)
	return p > 0 && p <= c.Limit
}

// of are the caps for the package p, mf its record (nil when it cannot be
// read): a limited request has every rendition of it decided (overLimit), and
// knows when its master has none left. Without a limit they are as they were.
func (c Caps) of(ctx context.Context, p *pkgDir, mf *pkgmanifest.Manifest) Caps {
	if c.Limit <= 0 || p == nil {
		return c
	}
	var master *hlsMaster
	body, err := readPackagedMaster(ctx, p)
	if err == nil {
		master = parseMaster(body)
	}
	c.away = unheard(err)
	c.over = overLimit(mf, master, c)
	c.nothingLeft = master != nil && len(master.variants) > 0 &&
		!slices.ContainsFunc(master.variants, func(v masterVariant) bool { return !c.over[v.rung] })
	return c
}

// overLimit is, per video rendition the record mf or the master of a package
// names (either may be nil), whether it is over the limit of caps: either
// gives it a frame over it, or neither gives it a size.
func overLimit(mf *pkgmanifest.Manifest, master *hlsMaster, caps Caps) map[string]bool {
	over, sized := map[string]bool{}, map[string]bool{}
	frame := func(id string, w, h int) {
		over[id] = over[id] || h > 0 && !caps.fits(w, h)
		sized[id] = sized[id] || h > 0
	}
	if mf != nil {
		for _, v := range mf.Renditions.Video {
			frame(videoRenditionID(v), v.Width, v.Height)
		}
	}
	if master != nil {
		for _, v := range master.variants {
			frame(v.rung, v.width, v.height)
		}
	}
	for id := range over {
		over[id] = over[id] || !sized[id]
	}
	return over
}

// fitsRung is fits for the rendition id of the package the caps are of, w×h
// the frame at hand: within the limit when the package's decision (of) and
// that frame both say so; without a decision, by the frame.
func (c Caps) fitsRung(id string, w, h int) bool {
	over, decided := c.over[id]
	if !decided {
		return c.fits(w, h)
	}
	return !over && (h <= 0 || c.fits(w, h))
}

// sizedByMaster gives the package source s of a limited request the size its
// master gives the rendition read, where the record gives none, so that what
// it is offered is encoded within the limit. Its transcode is kept under a
// key of its own: what was made of the package unscaled, for a request with
// no limit, is not served as its. An error is a master not known (unheard).
func (s *source) sizedByMaster(ctx context.Context, caps Caps) error {
	if caps.Limit <= 0 || !s.fromPackage() || s.probe.Width > 0 && s.probe.Height > 0 || len(s.mf.Renditions.Video) == 0 {
		return nil
	}
	body, err := readPackagedMaster(ctx, s.pkg)
	if err != nil {
		return unheard(err)
	}
	read := videoRenditionID(s.mf.Renditions.Video[0])
	for _, v := range parseMaster(body).variants {
		if v.rung == read && v.width > 0 && v.height > 0 {
			probe := *s.probe
			probe.Width, probe.Height = v.width, v.height
			s.probe, s.key = &probe, s.key+"+sized"
			break
		}
	}
	return nil
}

// refuseTaller is the answer to a request for a picture over its limit.
func refuseTaller(w http.ResponseWriter) {
	http.Error(w, "above the highest quality", http.StatusForbidden)
}

// withoutTaller is a packaged master without the variants, and the I-frame
// playlists, of the video renditions over the limit of caps.
func withoutTaller(body string, caps Caps) string {
	m := parseMaster(body)
	drop := make([]bool, len(m.lines))
	kept := map[string]bool{}
	for _, v := range m.variants {
		if caps.fitsRung(v.rung, v.width, v.height) {
			kept[v.rung] = true
			continue
		}
		drop[v.inf] = true
		if v.uri >= 0 {
			drop[v.uri] = true
		}
	}
	for line, rung := range m.iframes {
		drop[line] = !kept[rung]
	}
	return strings.Join(m.render(drop).lines, "\n")
}

// tallRendition reports whether the rendition rend of the package p is a
// video rendition over the limit of caps (overLimit). A rendition is video by
// the record or the master naming it so, or by its id, vN: one neither names
// has no size. Audio and subtitles never are over a limit.
func tallRendition(ctx context.Context, p *pkgDir, rend string, caps Caps) (bool, error) {
	if caps.Limit <= 0 {
		return false, nil
	}
	mf, err := readPkgManifest(ctx, p)
	if unheard(err) != nil {
		return false, err // not known: neither over the limit nor within it
	}
	if err != nil {
		mf = nil
	}
	caps = caps.of(ctx, p, mf)
	over, video := caps.over[rend]
	return over || !video && strings.HasPrefix(rend, "v"), caps.away
}

// encodesWithin reports whether the transcode of src is within the limit r is
// held to, answering 403 when not: its frame follows the source's size
// (transcodeGeometry), and with that not known it can be any.
func encodesWithin(w http.ResponseWriter, r *http.Request, src *source) bool {
	if capsOf(r).Limit <= 0 || src.probe != nil && src.probe.Width > 0 && src.probe.Height > 0 {
		return true
	}
	refuseTaller(w)
	return false
}

// errTaller is a file of a rendition over the request's limit.
var errTaller = errors.New("above the highest quality")

// tallFile reports whether rel of the package p (hls/<rendition>/<file>) is
// a file of a rendition over the limit of caps; err where the record or the
// master that says so did not answer (unheard).
func tallFile(ctx context.Context, p *pkgDir, caps Caps, rel []string) (bool, error) {
	if len(rel) != 3 || rel[0] != "hls" {
		return false, nil
	}
	return tallRendition(ctx, p, rel[1], caps)
}

// firstWithin is the first video rendition of mf within the limit of caps,
// the zero rendition when there is none.
func firstWithin(mf *pkgmanifest.Manifest, caps Caps) pkgmanifest.VideoRendition {
	for _, v := range mf.Renditions.Video {
		if caps.fitsRung(videoRenditionID(v), v.Width, v.Height) {
			return v
		}
	}
	return pkgmanifest.VideoRendition{}
}
