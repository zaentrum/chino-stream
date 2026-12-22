package play

import (
	"errors"
	"net/http"
	"strings"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
)

// A request held to a highest quality (auth.MaxHeight) is served no picture
// taller than that, by the height a quality is named by (namedHeight): a
// 1920x800 film is 1080p. The client counts as one that decodes nothing
// taller:
//
//   - a package's master and /info leave the taller rungs out, and a q that
//     names one plays the ladder (serveLadder, rungPlayable);
//   - a package with no rung within the limit plays on the fly
//     (packagedPlayableBy);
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
		if caps.fits(v.width, v.height) {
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
// video rendition over the limit of caps: by the frame its record gives it
// and the one its master does, and one neither gives a size. A rendition is
// video by either naming it so, or by its id, vN; audio and subtitles never
// are over a limit.
func tallRendition(p *pkgDir, rend string, caps Caps) bool {
	if caps.Limit <= 0 {
		return false
	}
	video, sized, over := strings.HasPrefix(rend, "v"), false, false
	frame := func(w, h int) {
		video = true
		if h > 0 {
			sized = true
			over = over || !caps.fits(w, h)
		}
	}
	if mf, err := readPkgManifest(p); err == nil {
		for _, v := range mf.Renditions.Video {
			if videoRenditionID(v) == rend {
				frame(v.Width, v.Height)
			}
		}
	}
	if master, err := readPackagedMaster(p); err == nil {
		for _, v := range parseMaster(master).variants {
			if v.rung == rend {
				frame(v.width, v.height)
			}
		}
	}
	return video && (over || !sized)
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
// a file of a rendition over the limit of caps.
func tallFile(p *pkgDir, caps Caps, rel []string) bool {
	return len(rel) == 3 && rel[0] == "hls" && tallRendition(p, rel[1], caps)
}

// firstWithin is the first video rendition of mf within the limit of caps,
// the zero rendition when there is none.
func firstWithin(mf *pkgmanifest.Manifest, caps Caps) pkgmanifest.VideoRendition {
	for _, v := range mf.Renditions.Video {
		if caps.fits(v.Width, v.Height) {
			return v
		}
	}
	return pkgmanifest.VideoRendition{}
}
