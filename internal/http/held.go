package http

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/play"
)

// A pass with an item mark (auth.ItemMark) is held to one title: every route
// of a title answers it for that title alone, and every route of no title
// refuses it. Which route is which is the table routeClasses, by method and
// chi pattern, one entry for every route the router has: a route that is not
// in it refuses a marked pass, and TestEveryRouteIsClassified fails until it
// is.

// routeClass is what a route serves, as a marked pass is held to it.
type routeClass int

const (
	// unclassified is a route the table does not name: a marked pass is
	// refused there.
	unclassified routeClass = iota
	// titleRoute serves the title of its {itemId} (and what hangs off it,
	// its extras among them): a marked pass is let through for its own
	// title alone, the id compared byte for byte.
	titleRoute
	// assetRoute serves a subtitle's or a font's file, whose title is known
	// only from katalog-api's answer: the handler compares it
	// (play.heldElsewhere) before it serves anything.
	assetRoute
	// noTitleRoute serves no one title (the Zap feed, the list of packaged
	// ids): a marked pass is refused.
	noTitleRoute
	// openRoute takes no credential at all (liveness, readiness, metrics):
	// it reads no pass and answers the same with one or without.
	openRoute
)

func (c routeClass) String() string {
	switch c {
	case titleRoute:
		return "title"
	case assetRoute:
		return "asset"
	case noTitleRoute:
		return "no title"
	case openRoute:
		return "open"
	}
	return "unclassified"
}

// routeClasses is the class of every route of the router, by "METHOD
// pattern" as chi.Walk names it.
var routeClasses = func() map[string]routeClass {
	m := map[string]routeClass{
		"GET /healthz": openRoute,
		"GET /readyz":  openRoute,
		"GET /metrics": openRoute,

		"GET /api/play/packaged-ids": noTitleRoute,
		"GET /api/play/zap-feed":     noTitleRoute,

		"GET /api/play/subs/{subID}.vtt": assetRoute,
		"GET /api/play/subs/{subID}.sup": assetRoute,
		"GET /api/play/subs/{subID}.idx": assetRoute,
		"GET /api/play/subs/{subID}.sub": assetRoute,
		"GET /api/play/subs/{subID}.dvb": assetRoute,
		"GET /api/play/subs/{subID}.ass": assetRoute,
	}
	for _, ext := range []string{"ttf", "otf", "ttc", "woff", "woff2", "bin"} {
		m["GET /api/play/fonts/{fontID}."+ext] = assetRoute
	}
	const item = "/api/play/{itemId}"
	for _, p := range []string{
		"/info",
		"/subtitles/{streamIndex}.vtt",
		"/master.m3u8",
		"/{quality:(high|medium|low)}/index.m3u8",
		"/{quality:(high|medium|low)}/init.mp4",
		"/{quality:(high|medium|low)}/{seg:[0-9]+}.m4s",
		"/copy/index.m3u8",
		"/copy/init.mp4",
		"/copy/{seg:[0-9]+}.m4s",
		"/video/index.m3u8",
		"/video/init.mp4",
		"/video/{seg:[0-9]+}.m4s",
		"/{track:audiocopy[0-9]+}/index.m3u8",
		"/{track:audiocopy[0-9]+}/init.mp4",
		"/{track:audiocopy[0-9]+}/{seg:[0-9]+}.m4s",
		"/{track:surround[0-9]+}/index.m3u8",
		"/{track:surround[0-9]+}/init.mp4",
		"/{track:surround[0-9]+}/{seg:[0-9]+}.m4s",
		"/audio/{audioIdx:[0-9]+}/index.m3u8",
		"/audio/{audioIdx:[0-9]+}/init.mp4",
		"/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s",
		"/{rendId:[va][0-9]+}/playlist.m3u8",
		"/{rendId:[va][0-9]+}/iframes.m3u8",
		"/{rendId:[va][0-9]+}/init.mp4",
		"/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s",
		"/{rendId:s[0-9]+}/playlist.m3u8",
		"/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt",
		"/trickplay/thumbnails.vtt",
		"/trickplay/sprite-{n:[0-9]+}.jpg",
		// The title's extras: extraPackage serves an extra only as the
		// title's of its {itemId}.
		"/extras/{extraId}/master.m3u8",
		"/extras/{extraId}/info",
		"/extras/{extraId}/{quality:(high|medium|low)}/index.m3u8",
		"/extras/{extraId}/{quality:(high|medium|low)}/init.mp4",
		"/extras/{extraId}/{quality:(high|medium|low)}/{seg:[0-9]+}.m4s",
		"/extras/{extraId}/audio/{audioIdx:[0-9]+}/index.m3u8",
		"/extras/{extraId}/audio/{audioIdx:[0-9]+}/init.mp4",
		"/extras/{extraId}/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s",
		"/extras/{extraId}/{rendId:[vas][0-9]+}/playlist.m3u8",
		"/extras/{extraId}/{rendId:[va][0-9]+}/iframes.m3u8",
		"/extras/{extraId}/{rendId:[va][0-9]+}/init.mp4",
		"/extras/{extraId}/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s",
		"/extras/{extraId}/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt",
	} {
		m["GET "+item+p] = titleRoute
	}
	m["POST "+item+"/prewarm"] = titleRoute
	return m
}()

// The answer, 403, to a marked pass on a route of no title or on one the
// table does not name.
const noTitle = "a pass for one title opens no route without a title"

// heldToItsTitle is the middleware, after the auth middleware, that holds a
// request with a marked pass to its title on root, the router: by the class
// of the route root routes the request to (routeClasses). A request without
// a marked pass goes through as before, and so does one root routes nowhere
// (its 404 or 405 is root's).
func heldToItsTitle(root *chi.Mux) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := auth.PassOf(r.Context())
			if !ok || !p.Held {
				next.ServeHTTP(w, r)
				return
			}
			// The path chi routes by.
			path := r.URL.RawPath
			if path == "" {
				path = r.URL.Path
			}
			rctx := chi.NewRouteContext()
			if !root.Match(rctx, r.Method, path) {
				next.ServeHTTP(w, r)
				return
			}
			switch routeClasses[r.Method+" "+rctx.RoutePattern()] {
			case titleRoute:
				// Both ids must name the title: the request's own route
				// parameter, the one the handlers serve, and the one of
				// the route this table classified (rctx). They are the
				// same for every request the router routes; they differ
				// only if a route context reaches here that is not the
				// path's, and then the request is refused, whichever is
				// the other title (TestTheGateHoldsBothIdsOfTheTitle).
				if !p.MayServe(chi.URLParam(r, "itemId")) || !p.MayServe(rctx.URLParam("itemId")) {
					http.Error(w, play.OtherTitle, http.StatusForbidden)
					return
				}
			case assetRoute:
				// The handler compares the asset's title.
			default:
				http.Error(w, noTitle, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
