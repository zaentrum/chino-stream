package http

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/metrics"
	"github.com/zaentrum/chino-stream/internal/names"
	"github.com/zaentrum/chino-stream/internal/play"
)

type Deps struct {
	Catalog   *catalog.Client
	MediaRoot string
	// SetMediaRoot is MEDIA_ROOT as it was set, "" when it was not, and
	// Volumes the mount table (MEDIA_VOLUMES; zero: the default table): what
	// a file named by its name is held to and made a path by (play/named.go).
	SetMediaRoot    string
	Volumes         names.Table
	OIDCIssuer      string
	OIDCAudience    string
	AuthEnabled     bool
	FFmpegBin       string
	FFprobeBin      string
	TranscodePreset string
	// StreamSigningKey shared with chino-api's auth.Signer. Empty falls
	// back to an ephemeral random key (tokens from chino-api won't
	// validate; OIDC bearer still works).
	StreamSigningKey string
	// HLSCacheDir is the on-disk staging area for transcoded HLS init
	// + media segments. Cleared periodically by a sweeper; survives pod
	// restarts only as long as the volume is persistent (currently
	// emptyDir, so segments warm again on each pod start).
	HLSCacheDir string
	// NVENC opt-in. Set when the pod has a nvidia.com/gpu allocated
	// and the runtime image bundles a CUDA-aware ffmpeg.
	UseNVENC    bool
	NVENCPreset string
	NVENCCQ     string
	// The live worker (ADR-0013, phase 1; play/liveworker.go): its URL
	// (empty: none, every on-the-fly session plays on ffmpeg), its bearer
	// token and LIVE_WORKER_MODE.
	LiveWorkerURL   string
	LiveWorkerToken string
	LiveWorkerMode  play.LiveWorkerMode
	// Subtitles are the jobs that make subtitle documents, for the caller to
	// Close at shutdown (nil: the handler's own).
	Subtitles *play.SubtitleJobs
}

func NewRouter(d Deps) (http.Handler, error) {
	verifier, err := auth.New(context.Background(), d.OIDCIssuer, d.OIDCAudience, d.AuthEnabled)
	if err != nil {
		return nil, err
	}
	signer, err := auth.NewSigner(d.StreamSigningKey)
	if err != nil {
		return nil, err
	}
	verifier = verifier.WithStreamSigner(signer)

	// The on-the-fly pipelines re-encode audio to AAC with whichever AAC
	// encoder this ffmpeg has. With none (ffmpeg missing or broken) they
	// cannot produce any audio, so /readyz reports not ready: a rollout of
	// such an image never replaces a working pod. /healthz stays up — a
	// restart would not add an encoder.
	aacEncoder, aacErr := play.DetectAACEncoder(context.Background(), d.FFmpegBin)
	// The live worker: with LIVE_WORKER_MODE on, new sessions encode nothing
	// here, and an ffmpeg without an AAC encoder only fails the sessions an
	// earlier mode left on it, so /readyz no longer waits for one.
	var live *play.LiveWorker
	if d.LiveWorkerURL != "" {
		live = play.NewLiveWorker(d.LiveWorkerURL, d.LiveWorkerToken, d.LiveWorkerMode)
		log.Printf("live worker %s, mode %s", d.LiveWorkerURL, live.Mode())
	} else if d.LiveWorkerMode != "" && d.LiveWorkerMode != play.LiveWorkerOff {
		log.Printf("LIVE_WORKER_MODE %s without LIVE_WORKER_URL: off", d.LiveWorkerMode)
	}
	notReady := aacErr
	if live.On() {
		notReady = nil
	}
	if aacErr != nil {
		if notReady != nil {
			log.Printf("ERROR: %v — on-the-fly audio cannot be encoded, /readyz answers 503", aacErr)
		} else {
			log.Printf("WARNING: %v — sessions left on ffmpeg cannot encode audio", aacErr)
		}
	} else {
		log.Printf("on-the-fly audio: AAC-LC via %s", aacEncoder)
	}

	// With several media roots a read of one has a limit, counted for each root
	// by itself (play/away.go).
	play.NameRoots(d.MediaRoot)

	// A file the catalog names by its name is a path here by the mount table
	// (play/named.go).
	table := d.Volumes
	if len(table.Places()) == 0 {
		table = names.DefaultTable()
	}
	play.NameVolumes(table, d.SetMediaRoot, d.MediaRoot)
	if d.Catalog != nil {
		d.Catalog.SetVolumes(table)
	}

	// One resolver for both handlers: where an item's or an extra's package
	// is, as katalog-api answers it (cached, play/resolve.go).
	packages := play.NewResolver(d.Catalog)
	playH := &play.Handler{
		Catalog:    d.Catalog,
		Packages:   packages,
		MediaRoot:  d.MediaRoot,
		FFmpegBin:  d.FFmpegBin,
		FFprobeBin: d.FFprobeBin,
		UseNVENC:   d.UseNVENC,
		// Share the HLS cache root so subtitle .vtt extracts go
		// through the same disk budget + sweeper as HLS segments.
		CacheDir:  d.HLSCacheDir,
		Live:      live,
		Subtitles: d.Subtitles,
	}
	hlsH := &play.HLSHandler{
		Catalog:         d.Catalog,
		Packages:        packages,
		MediaRoot:       d.MediaRoot,
		FFmpegBin:       d.FFmpegBin,
		FFprobeBin:      d.FFprobeBin,
		TranscodePreset: d.TranscodePreset,
		CacheDir:        d.HLSCacheDir,
		UseNVENC:        d.UseNVENC,
		NVENCPreset:     d.NVENCPreset,
		NVENCCQ:         d.NVENCCQ,
		AACEncoder:      aacEncoder,
		Live:            live,
	}
	playH.HLS = hlsH
	// Sweep cached segments older than 2 h every 10 min. Tunable later
	// when usage scales past one user.
	hlsH.StartCacheSweeper(context.Background(), 10*time.Minute, 2*time.Hour)
	// Zap warm-pool worker — pre-warms packagedCache with N speculative
	// candidates so the chino-web Zap pager's first-frame is RAM-hot
	// rather than NFS-cold. See zappool.go for the algorithm.
	play.StartZapPoolWorker(context.Background(), hlsH)

	r := chi.NewRouter()
	r0 := r
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	// middleware.Logger, with ?stream= / ?token= values blanked out.
	r.Use(requestLogger(os.Stdout))
	r.Use(middleware.Recoverer)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	r.Get("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if notReady != nil {
			http.Error(w, "not ready: "+notReady.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})

	// The service's metrics, for the installation's own metrics
	// collector. It takes no credential and serves nothing of a title:
	// it is for what runs beside the service, and is never published.
	r.Method("GET", "/metrics", metrics.Handler())

	r.Group(func(r chi.Router) {
		r.Use(verifier.Middleware)
		// A pass with an item mark is held to its title (held.go): every
		// route here is classified in routeClasses.
		r.Use(heldToItsTitle(r0))
		// Listing of items that have a finished CMAF package on disk.
		// Used by the Zap pager to filter its candidate pool to
		// instant-start items. Registered BEFORE /api/play/{itemId}
		// so chi's trie picks this static segment over treating
		// "packaged-ids" as an itemId parameter (it normally does
		// static-over-wildcard but explicit ordering removes the
		// surprise).
		r.Get("/api/play/packaged-ids", hlsH.PackagedIDs)
		// Zap warm-pool feed. Returns up to `limit` (default 1, max 8)
		// pre-warmed candidates with per-item seekSec. Registered
		// BEFORE the {itemId} route so chi picks the static segment
		// (chi prefers static-over-wildcard but explicit ordering
		// removes the surprise — same shape as packaged-ids above).
		r.Get("/api/play/zap-feed", hlsH.ZapFeed)
		r.Get("/api/play/{itemId}/info", playH.Info)
		// Embedded-subtitle extractor — runs ffmpeg with -map 0:s:N -c:s
		// webvtt so the browser can mount the result as a <track>. Tokens
		// from <track src> can't carry headers, so the caller appends
		// ?token=… (the auth middleware already accepts that form).
		r.Get("/api/play/{itemId}/subtitles/{streamIndex}.vtt", playH.EmbeddedSubtitle)
		// Sidecar subtitles: pre-packaged files on the packages PVC.
		// Catalog row's `format` column drives MIME (text/vtt for
		// vtt/srt, application/pgs for Bluray PGS, application/x-vobsub
		// for the .idx with sibling .sub, application/dvb-subtitles
		// for DVB). The id comes from the item-detail subtitles[]
		// list; the handler resolves to a path via katalog-api and
		// serves with byte-range, ETag, If-Modified-Since support.
		// The extension on the URL is advisory — clients use it for
		// cache keys + renderer hints; the catalog `format` is the
		// source of truth.
		r.Get("/api/play/subs/{subID}.vtt", playH.SidecarSubtitle)
		r.Get("/api/play/subs/{subID}.sup", playH.SidecarSubtitle)
		r.Get("/api/play/subs/{subID}.idx", playH.SidecarSubtitle)
		r.Get("/api/play/subs/{subID}.sub", playH.SidecarSubtitle)
		r.Get("/api/play/subs/{subID}.dvb", playH.SidecarSubtitle)
		// A subtitle's styled original (an ASS or SSA script its package
		// keeps beside its WebVTT file) and the fonts of the package, for a
		// player that draws styles; every other client keeps the .vtt. The
		// extension of a font is advisory too: the catalog's format drives
		// its MIME.
		r.Get("/api/play/subs/{subID}.ass", playH.StyledSubtitle)
		for _, ext := range []string{"ttf", "otf", "ttc", "woff", "woff2", "bin"} {
			r.Get("/api/play/fonts/{fontID}."+ext, playH.Font)
		}
		// HLS sub-router: master.m3u8, per-quality playlists, init
		// segment, and on-demand media segments. See HLSHandler.Routes
		// for the URL shape.
		r.Route("/api/play/{itemId}", func(r chi.Router) {
			hlsH.Routes(r)
		})
	})

	return r, nil
}
