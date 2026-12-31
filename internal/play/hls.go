package play

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/metrics"
	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// HLS-on-demand handler. Replaces the previous progressive-MP4 /play
// pipeline with a chunked HLS pipeline:
//
//	/play/{id}/master.m3u8     → variant master playlist (one quality
//	                             rung today; multi-bitrate in the future)
//	/play/{id}/{q}/index.m3u8  → media playlist (#EXT-X-MAP + #EXTINF list)
//	/play/{id}/{q}/init.mp4    → fMP4 initialization segment (ftyp+moov)
//	/play/{id}/{q}/{n}.m4s     → media segment N (fMP4 moof+mdat)
//
// Segment N covers source-time [N*segmentSec, (N+1)*segmentSec). The
// last segment may be shorter — the playlist's trailing #EXTINF reflects
// that. Each segment request runs a short ffmpeg (`-ss N*S -i src -t S
// … -movflags +cmaf+...`) and pipes the fMP4 segment to the client.
// Output is cached on disk under HLSCacheDir, keyed by item+quality+N,
// so subsequent requests for the same segment skip the transcode.
//
// Why HLS: the previous progressive pipeline kept one long-lived HTTP
// connection open for the entire movie. Chromium would close it after
// buffering "enough" → upstream ffmpeg got SIGKILLed → player saw
// premature EOF → recoverFault glitch every ~10 min. With short
// segments the connection lifetime is bounded (~5-8s of TCP per
// segment), so the heuristic never fires.
type HLSHandler struct {
	Catalog *catalog.Client
	// Packages says where an item's package is (resolve.go); nil: none is,
	// everything plays on the fly.
	Packages *Resolver
	// MediaRoot is MEDIA_ROOT: the folder, or the folders separated by a
	// colon, an original may lie in (roots.go).
	MediaRoot       string
	FFmpegBin       string
	FFprobeBin      string
	TranscodePreset string
	CacheDir        string

	// NVENC opt-in. When true, the transcode path uses CUDA hardware
	// decode + h264_nvenc encode and TranscodePreset is interpreted as
	// libx264's preset (used only when NVENC is unavailable). NVENC
	// presets (p1 ↔ p7) and CQ are passed through NVENCPreset / NVENCCQ.
	// Set from the USE_NVENC env var at startup. Mirroring the pod's
	// nvidia.com/gpu request: when the resource is granted, set this
	// true; otherwise leave it false and libx264 still works on any
	// node.
	UseNVENC    bool
	NVENCPreset string
	NVENCCQ     string

	// AACEncoder is the ffmpeg AAC encoder the audio renditions use, as
	// DetectAACEncoder found it ("" = the native aac encoder).
	AACEncoder string

	// Live is the live worker (liveworker.go); nil without LIVE_WORKER_URL:
	// every on-the-fly session plays on ffmpeg, as before.
	Live *LiveWorker

	// segmentLocks dedupes concurrent ffmpeg runs for the same
	// (item, quality, segment) — the first request transcodes and
	// writes to disk, others wait on the same mutex and read the
	// cached file. Without this we'd burn N× the CPU when N players
	// hit the same segment at the same time (e.g., everyone watching
	// the same live-shared moment).
	segmentLocks sync.Map // map[string]*sync.Mutex

	// windowFails is the per-window failure budget (see windowbudget.go):
	// at most maxWindowAttempts failed runs per windowRetryCooldown, after
	// which requests answer 404 and the player ABR-falls to a lower rung.
	windowFails windowFailures

	// windows are the windows being produced, each shared by the requests
	// for its segments, which are served as ffmpeg finishes them
	// (window.go).
	windows productions

	// streamIndexes are the stream copy's indexes of the originals
	// (copyindex.go), copyCache the copy segments made, in memory, copyMakes
	// those being made, copyTries their passing failures, copyWork those
	// made off the request path, and passPlanFails the muxed stream copy
	// plans that could not be made, until when (copyserve.go).
	streamIndexes streamIndexStore
	copyCache     copyCache
	copyMu        sync.Mutex
	copyMakes     map[string]*copyMake
	copyTries     copyTries
	copyWork      sync.WaitGroup
	passPlanFails sync.Map // path → time.Time

	// warms are the cache warms under way (warm), and lateWork the plans and
	// segments of the muxed stream copy being made, which go on when who asked
	// for one is refused (storage.Once). Tests wait for them.
	warms    sync.WaitGroup
	lateWork sync.WaitGroup
}

// warm is goWarm of f, counted: a warm goes on after the request's answer.
func (h *HLSHandler) warm(f func()) {
	h.warms.Add(1)
	goWarm(func() {
		defer h.warms.Done()
		f()
	})
}

// segmentSec is the target HLS segment length. 6s is the canonical HLS
// value: long enough that segment overhead (ffmpeg start, init parsing)
// stays a small fraction of the encoding work, short enough that the
// player can ABR-switch quality / seek with low latency.
const segmentSec = 6

// windowSize is how many segments a single ffmpeg invocation produces.
// Per-segment ffmpeg can't deliver clean boundaries: each fresh run
// reset the encoder, so the resulting segment durations didn't add up
// exactly (video ~6.006 s per segment from 23.976 fps frame timing,
// audio fractional AAC frames). With tfdt forced to integer seconds
// every segment overlapped its neighbour by 6 ms (video) or 37 ms
// (audio) — and MSE either dropped frames or clicked at every seam.
//
// One ffmpeg per window of segments keeps encoder state across the
// internal boundaries, so within a window the segments are byte-for-
// byte adjacent. Only the every-windowSize seam can still glitch (in
// practice the keyframe forced at the window boundary is also a clean
// IDR so the boundary stays clean too).
//
// 10 × 6 s = 60 s per ffmpeg invocation is the LAN-friendly default:
// long enough to amortize ffmpeg startup + colour-space probing, short
// enough that the first segment of a window arrives well inside the
// player's 5 min buffer budget.
const windowSize = 10

// copyPipelineVersion is the on-disk schema version for the /copy/
// stream-copy cache. Bump this when the ffmpeg arguments produce
// bytes that won't append cleanly to MSE buffers generated by the
// previous version (codec config change, container flag change,
// audio downmix toggle, etc.). The version is suffixed onto the
// cache key in cachePath, so a bump shifts cold-rebuild responsibility
// to ffmpeg without manual disk cleanup.
const copyPipelineVersion = "v4"

// subPipelineVersion mirrors copyPipelineVersion for the embedded
// subtitle .vtt extracts. Bump on ffmpeg flag changes that affect
// the cue output.
const subPipelineVersion = "v1"

// HLS returns a sub-router with all HLS routes mounted under it. The
// caller wires this under `/api/play/{itemId}/...` so the chino-api
// proxy can forward those URLs straight through.
//
// The legacy quality-keyed routes (/{quality}/...) and the new
// rendition-keyed routes (/{rendId}/...) coexist. The Master handler
// dispatches based on whether the item has a completed package on
// disk and points the player at one set or the other; the player then
// follows whichever URIs the master gave it.
func (h *HLSHandler) Routes(r chi.Router) {
	r.Get("/master.m3u8", h.Master)
	// Fire-and-forget warm endpoint used by the Zap pager for cards
	// the user is likely to swipe to next. Returns 202 immediately;
	// the actual warm runs in a background goroutine off the warm-only
	// ffmpeg pool so it never starves real-request transcodes.
	r.Post("/prewarm", h.Prewarm)
	// Legacy on-demand quality ladder. Constrained so it can't collide
	// with the rendition routes below ("v0", "a0", ...).
	r.Get("/{quality:(high|medium|low)}/index.m3u8", h.Playlist)
	r.Get("/{quality:(high|medium|low)}/init.mp4", h.InitSegment)
	r.Get("/{quality:(high|medium|low)}/{seg:[0-9]+}.m4s", h.Segment)
	// Stream-copy passthrough — for items whose codecs are already
	// browser-compatible. ffmpeg runs but with -c copy, no re-encode.
	r.Get("/copy/index.m3u8", h.PassthroughPlaylist)
	r.Get("/copy/init.mp4", h.PassthroughInit)
	r.Get("/copy/{seg:[0-9]+}.m4s", h.PassthroughSegment)
	// The stream copy of an original (copyserve.go): its video, and each
	// audio track the client decodes apart, on the original's keyframes;
	// an audio track converted to 5.1 AAC for a client that decodes AAC
	// beyond two channels. One path segment each, as a proxy in front
	// forwards an on-the-fly rung's routes.
	r.Get("/video/index.m3u8", h.CopyVideoPlaylist)
	r.Get("/video/init.mp4", h.CopyVideoInit)
	r.Get("/video/{seg:[0-9]+}.m4s", h.CopyVideoSegment)
	r.Get("/{track:audiocopy[0-9]+}/index.m3u8", h.CopyAudioPlaylist)
	r.Get("/{track:audiocopy[0-9]+}/init.mp4", h.CopyAudioInit)
	r.Get("/{track:audiocopy[0-9]+}/{seg:[0-9]+}.m4s", h.CopyAudioSegment)
	r.Get("/{track:surround[0-9]+}/index.m3u8", h.SurroundAudioPlaylist)
	r.Get("/{track:surround[0-9]+}/init.mp4", h.SurroundAudioInit)
	r.Get("/{track:surround[0-9]+}/{seg:[0-9]+}.m4s", h.SurroundAudioSegment)
	// Audio tracks (legacy): separate rendition group in HLS so the
	// player can switch language without restarting video.
	r.Get("/audio/{audioIdx:[0-9]+}/index.m3u8", h.AudioPlaylist)
	r.Get("/audio/{audioIdx:[0-9]+}/init.mp4", h.AudioInitSegment)
	r.Get("/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s", h.AudioSegment)
	// Packaged CMAF (read from /var/lib/katalog/packages). Rendition
	// IDs are vN for video and aN for audio. Regex on rendId pins the
	// shape so paths can't escape these handlers.
	r.Get("/{rendId:[va][0-9]+}/playlist.m3u8", h.PackagedRenditionPlaylist)
	r.Get("/{rendId:[va][0-9]+}/iframes.m3u8", h.PackagedIframesPlaylist)
	r.Get("/{rendId:[va][0-9]+}/init.mp4", h.PackagedInitSegment)
	r.Get("/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s", h.PackagedSegment)
	// Packaged WebVTT subtitle renditions (sN, N = the sidecar's index):
	// a media playlist of seg-NNNNN.vtt segments, no init. A master
	// references them when the packager ran with HLS_SUBTITLES.
	r.Get("/{rendId:s[0-9]+}/playlist.m3u8", h.PackagedRenditionPlaylist)
	r.Get("/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt", h.PackagedSubtitleSegment)
	// Trickplay (scrub-preview thumbnails). Player loads the VTT once
	// then pulls one sprite per ~16.7 min window as the user scrubs.
	r.Get("/trickplay/thumbnails.vtt", h.PackagedTrickplayVTT)
	r.Get("/trickplay/sprite-{n:[0-9]+}.jpg", h.PackagedTrickplaySprite)
	// The title's extras (trailers, featurettes, … packaged apart from it,
	// extras.go): an extra's master and renditions, packaged only. The
	// static "extras" segment cannot collide with a rendition id.
	r.Route("/extras/{extraId}", h.extraRoutes)
}

// probeCache memoises ffprobe results to skip the ~150-250 ms per-call
// cost when multiple endpoints fire close together for the same item
// (Info → Master → Playlist → Init → Segment all want the same Probe).
// Entries live for probeCacheTTL after their source file's mtime stops
// changing — long enough to amortize a page load, short enough that an
// operator's `mv newfile.mp4 oldfile.mp4` shows up on the next view.
type probeEntry struct {
	probe Probe
	mtime time.Time
	at    time.Time
}

var (
	probeCacheMu sync.RWMutex
	probeCache   = make(map[string]probeEntry)
)

const probeCacheTTL = 5 * time.Minute

// resolveSource finds what the item itemID plays from on the fly
// (source.go): its original — looked up as it always was (katalog-api's
// /asset, validated against MediaRoot, probed with ffprobe, the probe
// cached per path and mtime) — or, when there is no original to read (none,
// retired, gone from the storage, outside MediaRoot), its package, the
// version pin selects (packageSource). errNotPlayable when katalog-api names
// a package that cannot be read and there is no original; unasked when there
// is no source to play and katalog-api could not be asked for the original or
// the package. An original outside MediaRoot is never opened, and with no
// package to play its error says so.
func (h *HLSHandler) resolveSource(ctx context.Context, itemID, bearer, pin string) (*source, error) {
	asset, err := h.Catalog.PrimaryAsset(ctx, itemID, bearer)
	path, outside := asset.Path, false
	assetUnasked := err != nil && !errors.Is(err, catalog.ErrNotFound)
	if err == nil {
		clean, ok, statErr := originalUnder(h.MediaRoot, path, asset.File)
		var st os.FileInfo
		if statErr == nil {
			st, statErr = statOriginal(ctx, clean, asset.File, &ok)
		}
		switch {
		case unheard(statErr) != nil:
			return nil, statErr
		case storageError(statErr):
			// Neither a missing file nor one outside the root (a link that
			// cannot be followed looks like that): a passing failure of the
			// storage, answered as one (sourceError).
			err = fmt.Errorf("%w: %w", errStorageRead, statErr)
		case !ok:
			// Name both sides. This message was the only symptom of a
			// misconfiguration that made playback impossible for every asset,
			// and it said neither which path nor which root.
			outside, err = true, fmt.Errorf(
				"asset path %q is %w %q — chino-stream cannot open it",
				clean, errOutsideRoots, filepath.Clean(rootsOf(asset.File, h.MediaRoot)))
		case statErr != nil:
			err = statErr
		default:
			if p, ok := lookupProbe(clean, st.ModTime()); ok {
				return &source{key: itemID, file: clean, probe: p}, nil
			}
			probe, err := RunFFprobe(ctx, h.FFprobeBin, clean)
			if err != nil {
				return nil, err
			}
			if !probe.unkept {
				storeProbe(clean, st.ModTime(), probe)
			}
			return &source{key: itemID, file: clean, probe: &probe}, nil
		}
	}
	// No original to read: the package.
	src, notPlayable, away, notAsked := packageSource(ctx, h.Packages, itemID, pin)
	switch {
	case src != nil:
		if outside {
			outsideWarnings.outside(itemID, path, rootsOf(asset.File, h.MediaRoot))
		}
		return src, nil
	case away != nil && !(unread(away) && errors.Is(err, errStorageRead)):
		return nil, away
	case assetUnasked:
		return nil, unasked{err}
	case notAsked != nil && !outside && !errors.Is(err, errStorageRead):
		return nil, unasked{notAsked}
	case notPlayable && !outside && !errors.Is(err, errStorageRead):
		return nil, errNotPlayable
	}
	return nil, err
}

// requestSource is what the on-the-fly request r transcodes: under
// /extras/{extraId}/ that extra's package (an extra keeps no original),
// else its item's source (resolveSource, pinned by v=); a limited request's
// package sized by its master where the record gives no size (sizedByMaster).
func (h *HLSHandler) requestSource(r *http.Request) (src *source, err error) {
	itemID := chi.URLParam(r, "itemId")
	if extraID := chi.URLParam(r, "extraId"); extraID != "" {
		src, err = h.extraSource(r.Context(), itemID, extraID)
	} else {
		src, err = h.resolveSource(r.Context(), itemID, bearerFrom(r), r.URL.Query().Get("v"))
	}
	if err == nil {
		err = src.sizedByMaster(r.Context(), capsOf(r))
	}
	return src, err
}

// errExtraNotFound answers an extra there is none of to serve.
var errExtraNotFound = errors.New("extra not found")

// extraSource is the package of the extra extraID of the title itemID as an
// on-the-fly source (extraPackage's rules); errExtraNotFound when there is
// none to serve.
func (h *HLSHandler) extraSource(ctx context.Context, itemID, extraID string) (*source, error) {
	p, err := h.extraPackage(ctx, itemID, extraID, false)
	if err != nil {
		if unheard(err) == nil && !unread(err) {
			err = unasked{err}
		}
		return nil, err
	}
	if p == nil {
		return nil, errExtraNotFound
	}
	mf, err := readPkgManifest(ctx, p)
	if unheard(err) != nil {
		return nil, err
	}
	if err != nil || len(mf.Renditions.Video) == 0 {
		return nil, errExtraNotFound
	}
	probe := packageProbe(mf)
	return &source{key: sourceKey("extra/"+extraID, p), pkg: p, mf: mf, probe: &probe}, nil
}

func lookupProbe(path string, mtime time.Time) (*Probe, bool) {
	probeCacheMu.RLock()
	e, ok := probeCache[path]
	probeCacheMu.RUnlock()
	if !ok || !e.mtime.Equal(mtime) || time.Since(e.at) > probeCacheTTL {
		return nil, false
	}
	p := e.probe
	return &p, true
}

func storeProbe(path string, mtime time.Time, probe Probe) {
	probeCacheMu.Lock()
	probeCache[path] = probeEntry{probe: probe, mtime: mtime, at: time.Now()}
	probeCacheMu.Unlock()
}

// warmCopy kicks off the plan + init.mp4 for an item that the master decided
// would route through /copy/. Run in a goroutine from Master() so the client's
// follow-up /copy/index.m3u8 and /copy/init.mp4 fetches find the work already
// done. Uses context.Background() because the original request will return
// long before the warm finishes.
//
// 3-minute timeout: an MP4's sample tables are read in under a second, and
// ffmpeg's copy of another container's first segment is a matter of seconds.
// Set high enough that an NFS hiccup on the first read of a cold file doesn't
// kill the warm prematurely. A live session's (live) is the Go remux's alone.
func (h *HLSHandler) warmCopy(src *source, live bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctx = withWarmContext(ctx)
	ns, _, err := copyNamespace(src.file)
	if err != nil {
		log.Printf("warmCopy %s: %v", src.key, err)
		return
	}
	initPath := h.cachePath(src.key, ns, "init")
	ix, err := h.goCopy(src, live)
	switch {
	case err != nil:
	case ix != nil:
		err = h.goCopyInit(ctx, ix, initPath)
	default:
		var plan *passPlan
		if plan, err = h.loadOrBuildPlan(ctx, src); err == nil {
			err = h.ensurePassthroughInit(ctx, src, plan, initPath)
		}
	}
	if err != nil {
		log.Printf("warmCopy %s: %v", src.key, err)
	}
}

// warmOnTheFly warms a transcode on the fly for a client with caps (its
// master's, its /prewarm's), off the request path: window 0 of rung ql and
// the audio it starts on (warmTranscode), a native player's 5.1 group's
// start (warmMirrorStart), and a mixed group's other companions
// (warmListedCompanions). A live session's (live) warms the live pipeline
// from tSec instead of window 0 (warmLive).
func (h *HLSHandler) warmOnTheFly(src *source, ql Quality, caps Caps, live bool, tSec float64) {
	union, mirror := onTheFlyUnion(src, caps), onTheFlyMirror(src, caps)
	start := unionDefault(union)
	if live {
		h.warmLive(src, ql, caps.MaxVideoHeight(), start, tSec)
	} else {
		h.warm(func() { h.warmTranscode(src, ql, caps.MaxVideoHeight(), start) })
	}
	if mirror != nil {
		h.warm(func() { warmMirrorStart(src, mirror) })
	}
	if listed := onTheFlyListed(src, union, mirror); listed != nil {
		started := onTheFlyStarted(src, start, mirror)
		h.warm(func() { warmListedCompanions(src, listed, started) })
	}
}

// onTheFlyListed is every audio rendition the on-the-fly master of the
// package src lists — the union, or a native player's stereo transcodes and
// 5.1 group — once each, in its order, when a group of it is mixed (its
// renditions in more than one codec, which Media3 reads every rendition of
// before it starts: servedLadder.listed); nil otherwise.
func onTheFlyListed(src *source, union, mirror []audioChoice) []audioChoice {
	var listed []audioChoice
	switch {
	case union != nil && mixedChoices(union):
		listed = union
	case mirror != nil && mixedChoices(mirror):
		tracks := src.probe.AudioTracks
		names := audioRenditionNames(tracks)
		def := defaultAudioIndex(tracks)
		for i, t := range tracks {
			listed = append(listed, stereoChoice(t, names[i], t.Index == def))
		}
		listed = append(listed, mirror...)
	default:
		return nil
	}
	var out []audioChoice
	seen := map[string]bool{}
	for _, c := range listed {
		if !seen[c.rendition] {
			seen[c.rendition] = true
			out = append(out, c)
		}
	}
	return out
}

// mixedChoices says whether choices are in more than one codec.
func mixedChoices(choices []audioChoice) bool {
	for _, c := range choices {
		if !strings.EqualFold(c.codec, choices[0].codec) {
			return true
		}
	}
	return false
}

// onTheFlyStarted are the audio renditions warmOnTheFly's start warms
// cover: warmTranscode's — the companion it starts on, else the default
// stereo track — and warmMirrorStart's companion.
func onTheFlyStarted(src *source, start *audioChoice, mirror []audioChoice) []string {
	var out []string
	if start != nil && start.companion() {
		out = append(out, start.rendition)
	} else if src.probe != nil && len(src.probe.AudioTracks) > 0 {
		out = append(out, fmt.Sprintf("audio/%d", defaultAudioIndex(src.probe.AudioTracks)))
	}
	if d := unionDefault(mirror); d != nil && d.companion() {
		out = append(out, d.rendition)
	}
	return out
}

// warmListedCompanions warms the companions of listed (onTheFlyListed) the
// start warms left (started) — what is a file read: each one's playlist and
// init from the package, all at once, at most maxWarmAudio audio renditions
// in all. A stereo member gets no warm: its init is the first output of a
// transcode window, a 60 s encode that a client which never plays it
// (hls.js) would have paid for; a client that asks for it starts it then.
func warmListedCompanions(src *source, listed []audioChoice, started []string) {
	n := len(started)
	var wg sync.WaitGroup
	for _, c := range listed {
		if !c.companion() || slices.Contains(started, c.rendition) {
			continue
		}
		if n >= maxWarmAudio {
			break
		}
		n++
		wg.Add(1)
		go func() {
			defer wg.Done()
			warmRendition(src.pkg, c.rendition, 0, false)
		}()
	}
	wg.Wait()
}

// warmMirrorStart warms, for a native player of a package's on-the-fly
// master (onTheFlyMirror), the companion its 5.1 group starts on, as
// packaged: the player picks the group itself, and may start on that one.
func warmMirrorStart(src *source, mirror []audioChoice) {
	if d := unionDefault(mirror); d != nil && d.companion() && src.fromPackage() {
		warmRendition(src.pkg, d.rendition, 0, true)
	}
}

// warmTranscode starts window 0 of the transcode ladder — its video and,
// alongside it, its default audio rendition — so the client's first
// /high/init.mp4 + seg-0 and audio requests find them under way or done.
// Window 0 covers segments 0-9 (~60 s), which is more buffer than the
// player needs to start. It returns once their first segments are there;
// their productions go on to the window's end (a warm's runs to its end,
// window.go). audio, when set, is the union rendition the client starts on
// (onTheFlyUnion): a package's companion is warmed as packaged (its
// playlist, init and first segments), a stereo track as before.
//
// 5-minute timeout: an HEVC → H.264 transcode of a 1080p source at
// `-preset veryfast` runs at roughly 0.5-1× realtime on the cluster's
// CPU pool, so producing 60 s of output can take ~60-120 s. Anything
// shorter risks killing the goroutine mid-window and leaving the cache
// half-populated — the request-context ffmpeg path then has to restart
// from scratch instead of inheriting partial work.
func (h *HLSHandler) warmTranscode(src *source, ql Quality, maxHeight int, start *audioChoice) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ctx = withWarmContext(ctx)
	var audio sync.WaitGroup
	if start != nil && start.companion() && src.fromPackage() {
		audio.Add(1)
		go func() {
			defer audio.Done()
			warmRendition(src.pkg, start.rendition, 0, true)
		}()
	} else if probe := src.probe; probe != nil && len(probe.AudioTracks) > 0 {
		audioIdx := defaultAudioIndex(probe.AudioTracks)
		audio.Add(1)
		go func() {
			defer audio.Done()
			if err := h.ensureAudioWindow(ctx, src, audioIdx, 0, 0); err != nil {
				log.Printf("warmTranscode audio %s: %v", src.key, err)
			}
		}()
	}
	if err := h.ensureVideoWindow(ctx, src, ql.Name, ql, 0, 0, maxHeight); err != nil {
		log.Printf("warmTranscode video %s: %v", src.key, err)
	}
	audio.Wait()
}

// playablePackage is the package the request's item is served from and its
// manifest, when the client can play it (packagedPlayableBy); nil when the
// item has no package to serve (none, or one not complete), one the client
// decodes none of, or katalog-api cannot say (logged) — then the item plays
// on the fly. away is set when the package was not heard (unheard): then the
// item does not play on the fly instead.
func (h *HLSHandler) playablePackage(r *http.Request, caps Caps) (p *pkgDir, mf *pkgmanifest.Manifest, away error) {
	itemID := chi.URLParam(r, "itemId")
	p, mf, _, err := h.Packages.itemPackageManifest(r.Context(), itemID, r.URL.Query().Get("v"))
	if unheard(err) != nil {
		return nil, nil, err
	}
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		log.Printf("resolve %s: %v — on the fly", itemID, err)
	}
	// A manifest that cannot be read (mf nil) is served as packaged
	// (packagedPlayableBy).
	caps = caps.of(r.Context(), p, mf)
	if caps.away != nil || p == nil || !packagedPlayableBy(mf, caps) {
		return nil, nil, caps.away
	}
	return p, mf, nil
}

// Master returns the master playlist. Two source-of-truth modes:
//
//   - Packaged: the item's package — the folder katalog-api answers
//     (resolve.go), a library version or the package store's — has its
//     .complete sentinel and the client decodes a rung of it. We serve
//     its master.m3u8 as the client may play it (only the URI query
//     strings are rewritten so the player keeps the inbound ?stream=
//     token on each rendition fetch).
//
//   - Legacy on-demand: no completed package → emit a SINGLE video
//     variant pointing at the rung selected by `?q=` (default high).
//     The old multi-variant ladder caused hls.js to settle on the
//     medium rung even on fast LANs because ffmpeg's realtime output
//     bottlenecked its bandwidth estimate. Quality switches are now
//     driven by the client changing the `?q=` query and reloading the
//     master — a hard src change in hls.js — which the existing
//     pendingSeekRef path already handles for resume position.
//
// Items move from legacy to packaged when an operator POSTs the admin
// packaging endpoint; existing in-flight viewers keep using legacy on
// the URLs they already fetched, new viewers get packaged.
func (h *HLSHandler) Master(w http.ResponseWriter, r *http.Request) {
	// Caps come from ?caps= on the client (chino-web's MediaCapabilities
	// probe). We need them BEFORE the packaged check too — if the
	// packaged master only advertises HEVC and the client can't decode
	// hvc, we'd ship bytes the device renders as a black screen and
	// the player would loop until the user gave up. Skip packaged in
	// that case and fall through to the on-demand transcode path,
	// which produces libx264 from the source file.
	caps := capsOf(r)
	p, mf, away := h.playablePackage(r, caps)
	if away != nil {
		sourceError(w, away)
		return
	}
	if p != nil {
		h.servePackagedMaster(w, r, p, mf)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	h.serveOnTheFlyMaster(w, r, src, caps)
}

// serveOnTheFlyMaster serves the on-the-fly master of src for the client
// with caps (see Master), and warms the start of what it points the client
// at. A package's master pins the session to the version read (pinnedQuery),
// as a packaged master does.
func (h *HLSHandler) serveOnTheFlyMaster(w http.ResponseWriter, r *http.Request, src *source, caps Caps) {
	if err := src.sizedByMaster(r.Context(), caps); err != nil {
		sourceError(w, err)
		return
	}
	if !encodesWithin(w, r, src) {
		return
	}
	probe := src.probe
	// Dispatch matrix:
	//
	//   probe + caps → mode → pipeline
	//   ─────────────────────────────────────────────────────────────
	//   video OK, audio OK + ≤2ch  passthrough  → /copy/   -c copy
	//   video OK, audio or         remux        → /{q}/    full libx264/NVENC ladder:
	//   container NOT OK                                   video is re-encoded too
	//   video NOT OK               transcode    → /{q}/    full libx264/NVENC ladder
	//
	// Remux re-encodes video here: the window transcoder has no
	// video-copy mode. Routing remux
	// through /copy/ with only the audio re-encoded is not a contained
	// change. It needs:
	//   - a video-only copy variant beside the windowed audio
	//     renditions — the copy segments mux the first audio track, so
	//     language switching would go;
	//   - real CODECS strings — the copy variant hard-codes avc1 / hvc1
	//     Main, wrong for VP9/AV1 (the WebM sources, most of remux) and
	//     HEVC Main10 — and `-tag:v hvc1` for HEVC out of MKV (Safari
	//     rejects hev1);
	//   - a keyframe index for MKV/WebM: buildPassPlan's ffprobe
	//     fallback reads the whole file, minutes for a large remux on NFS.
	// Until then DecideWith's reason says what happens.
	//
	// A limited request is offered nothing of a source of no known size
	// (limit.go): every rendition of it would be refused.
	//
	// Client signals what it can decode via ?caps=avc,hvc,aacmc,... so
	// the first pick is right the first time (no circuit-breaker round
	// trip). Missing/empty caps falls back to DefaultCaps (the safe set
	// every modern browser handles).
	qParam := r.URL.Query().Get("q")
	ql := ResolveQuality(qParam)
	// The plan (copyserve.go): the stream copy where the client decodes the
	// video as it is (its audio copied or converted track by track), the
	// muxed copy of an MP4 it takes whole, else the transcode ladder — also
	// for a q below high (the quality switcher only makes sense when we're
	// actually encoding). A package is never stream-copied.
	plan := h.planOnTheFly(r.Context(), src, caps, qParam)
	if plan.away != nil {
		sourceError(w, plan.away)
		return
	}
	if plan.fallback != "" {
		metrics.CopyFallbacks.WithLabelValues(plan.fallback).Inc()
	}
	if plan.mode == "remux" {
		h.serveCopyMaster(w, r, src, caps, plan)
		return
	}
	useCopy := plan.mode == "passthrough"
	// With LIVE_WORKER_MODE on a new session goes to the live pipeline
	// (liveSession), and its URIs carry lw=1, which pins every request of it
	// there (liveworker.go); else to ffmpeg, as before, without lw.
	useCopy, live, err := h.liveSession(r.Context(), src, useCopy)
	if err != nil {
		sourceError(w, err)
		return
	}
	q := r.URL.RawQuery
	if src.fromPackage() {
		q = pinnedQuery(q, src.pkg.versionID)
	}
	switch {
	case live:
		q = withLivePin(q)
	case h.Live != nil:
		q = withoutLivePin(q)
	}
	if q != "" {
		q = "?" + q
	}
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:7\n")
	// Audio renditions — one per audio track in the source. The first
	// (or the one with the default-disposition flag) gets DEFAULT=YES
	// so hls.js picks it automatically; users switch via the audio
	// menu, which maps onto hls.audioTrack.
	audioGroup := onTheFlyAudioGroup
	defaultIdx := defaultAudioIndex(probe.AudioTracks)
	names := audioRenditionNames(probe.AudioTracks)
	// A package's 5.1 companions for a client that decodes them: one group
	// of them and the stereo transcodes (onTheFlyUnion), as a packaged
	// master serves them — for a native player a second group, the stereo
	// group's members played by them where they have one (onTheFlyMirror).
	union, mirror := onTheFlyUnion(src, caps), onTheFlyMirror(src, caps)
	for _, c := range union {
		sb.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"%d\",URI=\"%s%s\"\n",
			audioGroup, c.name, c.language, yesNo(c.isDefault), c.channels, c.uri, q,
		))
	}
	for i, t := range probe.AudioTracks {
		if union != nil {
			break
		}
		name := names[i]
		def := "NO"
		if t.Index == defaultIdx {
			def = "YES"
		}
		lang := t.Language
		if lang == "" {
			lang = "und"
		}
		// Copy variant has one audio rendition built into each segment
		// (multi-audio passthrough would need per-track CMAF, deferred).
		// Skip the EXT-X-MEDIA audio group in copy mode so hls.js
		// reads audio from the video segments themselves.
		if useCopy {
			continue
		}
		channels := "" // beside a 5.1 group each group's members say theirs
		if mirror != nil {
			channels = `CHANNELS="2",`
		}
		sb.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,%sURI=\"audio/%d/index.m3u8%s\"\n",
			audioGroup, name, lang, def, channels, t.Index, q,
		))
	}
	for _, c := range mirror {
		sb.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"%d\",URI=\"%s%s\"\n",
			onTheFlySurroundGroup, c.name, c.language, yesNo(c.isDefault), c.channels, c.uri, q,
		))
	}
	// The single variant, advertised at what it really is: the copy at
	// the source's size and bitrate, a transcode rung at the size it
	// encodes (rung.go — the encoder uses the same geometry).
	if useCopy {
		line := fallbackStreamInf(probe, ql, 0, true, live, "")
		// An MP4's copy has the file's own sample entry in its init: the
		// variant names that one (hev1 is not hvc1, High is not every level).
		ix, err := sourceCopyIndex(src)
		if ix != nil && ix.codec != "" {
			line = withVideoCodec(line, ix.codec)
		}
		sb.WriteString(line + "\n")
		// The copy's URIs name the original they are of (copySource).
		copyQuery := q
		_, stamp, serr := copyNamespace(src.file)
		if away := cmp.Or(err, unheard(serr)); away != nil {
			sourceError(w, away)
			return
		}
		if serr == nil {
			if copyQuery == "" {
				copyQuery = "?o=" + stamp
			} else {
				copyQuery += "&o=" + stamp
			}
		}
		sb.WriteString(fmt.Sprintf("copy/index.m3u8%s\n", copyQuery))
	} else {
		// Transcode variant — single rung matching ?q=.
		group := ""
		if len(probe.AudioTracks) > 0 {
			group = audioGroup
		}
		uri := fmt.Sprintf("%s/index.m3u8%s\n", ql.Name, q)
		if union != nil {
			sb.WriteString(choicesStreamInf(probe, ql, caps.MaxVideoHeight(), live, audioGroup, union) + "\n" + uri)
		} else {
			sb.WriteString(fallbackStreamInf(probe, ql, caps.MaxVideoHeight(), false, live, group) + "\n" + uri)
		}
		if mirror != nil {
			// Apple's shape: the rung once more, with the 5.1 group.
			sb.WriteString(choicesStreamInf(probe, ql, caps.MaxVideoHeight(), live, onTheFlySurroundGroup, mirror) + "\n" + uri)
		}
	}
	// Pre-warm: kick off the first window's transcode / first-segment plan
	// in the background so the playlist + init.mp4 + seg-0 fetches that
	// follow this master.m3u8 race the work that's already in flight. Cuts
	// ~400 ms off cold start on a libx264 transcode path.
	if useCopy {
		h.warm(func() { h.warmCopy(src, live) })
	} else {
		h.warmOnTheFly(src, ql, caps, live, tParam(r))
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(sb.String()))
}

// PackagedIDs lists the movies and episodes that have a package, as
// katalog-api says (/api/v1/packaged-ids; the folders are never walked).
// The Zap pager calls this once per session to filter its candidate pool
// to instant-start items — packaged items skip ffmpeg entirely and serve
// in tens of ms.
//
// The answer is cached for 60 s, stale-while-revalidate (Resolver.
// PackagedIDs), so back-to-back calls don't hammer katalog-api. No
// auth-related state is exposed (just opaque ids the caller already has
// in their catalog listing), but we still gate behind the existing
// verifier middleware because the broader play group does.
func (h *HLSHandler) PackagedIDs(w http.ResponseWriter, _ *http.Request) {
	ids := h.Packages.PackagedIDs()
	w.Header().Set("Content-Type", "application/json")
	// 30-second client cache so a tab refreshing the Zap pool inside
	// the same minute reuses the response.
	w.Header().Set("Cache-Control", "private, max-age=30")
	var sb strings.Builder
	sb.WriteString(`{"ids":[`)
	for i, id := range ids {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('"')
		sb.WriteString(id)
		sb.WriteByte('"')
	}
	sb.WriteString(`]}`)
	_, _ = w.Write([]byte(sb.String()))
}

// Prewarm primes the chino-stream caches for a card the user is
// likely to swipe to next, without actually serving any media. The
// Zap pager fires a fire-and-forget POST to this endpoint for the
// distance=1 card so that when the user does swipe, ffprobe is
// cached, the source file is in the OS page cache, the NVENC context
// is primed, and (for transcode items) window 0 is already on disk.
//
// Behaviour mirrors Master() up to the playlist emit step, then
// branches into the same background warmCopy / warmTranscode the
// real Master kicks off. Differences:
//
//   - HTTP 202 returned immediately; no playlist body
//   - Packaged items warm the NFS client + OS page cache + the
//     in-memory packagedCache for the variant the client starts on,
//     off the request path (warmPackaged). The early-return that used
//     to claim "nothing to warm" was wrong: cold packaged reads stall
//     for seconds under NFS contention (a 924-byte init.mp4 was seen
//     to stall 18.4s; video segments p90 1.35s, max 17.7s), and Zap
//     channel-surf lands on a COLD new item on every swipe.
//   - The transcode warm goroutines acquire from warmFFmpegSlots, not
//     the main pool, so they can NEVER starve a real-request transcode
//
// Optional ?t=<sec> picks the segments to warm (the seek/resume hint):
// when present we warm from the segment containing tSec; otherwise from
// the first segment.
//
// Authn rides on the same verifier middleware as Master; the bearer
// can come from Authorization or ?stream=token.
func (h *HLSHandler) Prewarm(w http.ResponseWriter, r *http.Request) {
	caps := capsOf(r)
	tSec := 0.0
	if v := r.URL.Query().Get("t"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			tSec = n
		}
	}
	p, mf, away := h.playablePackage(r, caps)
	if away != nil {
		sourceError(w, away)
		return
	}
	if p != nil {
		// Fire-and-forget background warm: prime the NFS client, OS
		// page cache and packagedCache so the real playlist/init/seg
		// fetches that follow are hot — for the variant this client
		// starts on (its caps and q), not every rendition. 202 with a
		// body so client telemetry can distinguish "packaged-warming"
		// from "warming" (transcode) and the old "packaged" no-op.
		q := r.URL.Query().Get("q")
		h.warm(func() { h.warmPackaged(p, mf, caps, q, tSec) })
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("packaged-warming"))
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	qParam := r.URL.Query().Get("q")
	ql := ResolveQuality(qParam)
	// The plan the master will serve the session (serveOnTheFlyMaster).
	plan := h.planOnTheFly(r.Context(), src, caps, qParam)
	if plan.away != nil {
		sourceError(w, plan.away)
		return
	}
	if plan.mode == "remux" {
		live := h.copyLive(r.Context(), plan)
		group, _ := copyRenditions(src.probe, plan.ix, plan.audio, caps, live)
		h.warmCopySession(src, plan.ix, plan, group, live, tSec)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("warming"))
		return
	}
	useCopy := plan.mode == "passthrough"
	// The pipeline the master will send the session to (liveSession).
	useCopy, live, err := h.liveSession(r.Context(), src, useCopy)
	if err != nil {
		sourceError(w, err)
		return
	}
	if useCopy {
		h.warm(func() { h.warmCopy(src, live) })
	} else {
		h.warmOnTheFly(src, ql, caps, live, tSec)
	}
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("warming"))
}

// defaultAudioIndex picks the source audio track that should be
// auto-selected. Prefers a track with disposition=default; otherwise
// the first available track.
func defaultAudioIndex(tracks []TrackInfo) int {
	for _, t := range tracks {
		if t.Default {
			return t.Index
		}
	}
	if len(tracks) > 0 {
		return tracks[0].Index
	}
	return 0
}

// Playlist returns the media playlist for one quality variant. Lists
// the init segment via #EXT-X-MAP and every media segment with its
// #EXTINF duration. Always a VOD playlist (#EXT-X-PLAYLIST-TYPE:VOD)
// with #EXT-X-ENDLIST so the player knows the full length up front.
func (h *HLSHandler) Playlist(w http.ResponseWriter, r *http.Request) {
	quality := chi.URLParam(r, "quality")
	if _, ok := QualityLadder[quality]; !ok {
		http.Error(w, "unknown quality", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	if !encodesWithin(w, r, src) {
		return
	}
	durSec := float64(src.probe.DurationMs) / 1000.0
	if durSec <= 0 {
		http.Error(w, "source has no duration", http.StatusBadGateway)
		return
	}
	q := r.URL.RawQuery
	if q != "" {
		q = "?" + q
	}
	segCount := int(durSec / float64(segmentSec))
	tail := durSec - float64(segCount*segmentSec)
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:7\n")
	sb.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segmentSec))
	sb.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	sb.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"init.mp4%s\"\n", q))
	for n := 0; n < segCount; n++ {
		sb.WriteString(fmt.Sprintf("#EXTINF:%d.000,\n%d.m4s%s\n", segmentSec, n, q))
	}
	if tail > 0.5 {
		sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%d.m4s%s\n", tail, segCount, q))
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(sb.String()))
}

// InitSegment returns the fMP4 init bytes (ftyp + moov, no samples).
// Produced by the same ffmpeg invocation that emits window 0's segments,
// so the avcC/esds in init and the samples in the segments come from
// one encoder instance — byte-for-byte compatible by construction.
func (h *HLSHandler) InitSegment(w http.ResponseWriter, r *http.Request) {
	quality := chi.URLParam(r, "quality")
	ql, ok := QualityLadder[quality]
	if !ok {
		http.Error(w, "unknown quality", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	// The HW height cap rides on the same ?caps= the master carried, and the
	// limit on the same query, so every leg (init / segment) re-derives the
	// identical cache namespace and serves the bytes ensureVideoWindow wrote
	// under it.
	if !encodesWithin(w, r, src) {
		return
	}
	maxHeight := capsOf(r).MaxVideoHeight()
	if h.pinned(r) {
		h.serveLiveVideo(w, r, src, quality, ql, maxHeight, -1)
		return
	}
	if err := h.ensureVideoWindow(r.Context(), src, quality, ql, 0, 0, maxHeight); err != nil {
		log.Printf("hls init %s/%s: %v", src.key, quality, err)
		windowError(w, err, "init segment")
		return
	}
	h.serveCached(w, r, h.cachePath(src.key, videoCacheNamespace(src, quality, ql, maxHeight), "init"), "video/mp4")
}

// Segment serves one HLS media segment. On a cache miss, the entire
// containing window of segments is produced in a single ffmpeg run —
// keeping encoder state across internal boundaries so the segments
// within the window are seamlessly adjacent.
func (h *HLSHandler) Segment(w http.ResponseWriter, r *http.Request) {
	quality := chi.URLParam(r, "quality")
	segStr := chi.URLParam(r, "seg")
	ql, ok := QualityLadder[quality]
	if !ok {
		http.Error(w, "unknown quality", http.StatusBadRequest)
		return
	}
	seg, err := strconv.Atoi(segStr)
	if err != nil || seg < 0 {
		http.Error(w, "bad segment number", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	if !encodesWithin(w, r, src) {
		return
	}
	maxHeight := capsOf(r).MaxVideoHeight()
	if h.pinned(r) {
		h.serveLiveVideo(w, r, src, quality, ql, maxHeight, seg)
		return
	}
	if probe := src.probe; probe != nil && probe.DurationMs > 0 {
		total := float64(probe.DurationMs) / 1000.0
		if float64(seg*segmentSec) >= total {
			http.Error(w, "segment past end", http.StatusNotFound)
			return
		}
	}
	windowIdx := seg / windowSize
	if err := h.ensureVideoWindow(r.Context(), src, quality, ql, windowIdx, seg, maxHeight); err != nil {
		log.Printf("hls seg %s/%s/%d (win %d): %v", src.key, quality, seg, windowIdx, err)
		windowError(w, err, "segment")
		return
	}
	cachePath := h.cachePath(src.key, videoCacheNamespace(src, quality, ql, maxHeight), strconv.Itoa(seg))
	if _, err := os.Stat(cachePath); err != nil {
		// Produced and gone again (the sweeper raced us): let the client
		// ABR-fall to a lower rung rather than blocking the player.
		http.Error(w, "segment unavailable", http.StatusNotFound)
		return
	}
	h.serveCached(w, r, cachePath, "video/iso.segment")
	if h.Live.shadowing() {
		h.shadowVideo(src, quality, ql, maxHeight, seg)
	}
}

// ensureVideoWindow makes sure the requested segment (and init.mp4)
// for windowIdx are present in the cache. One ffmpeg invocation
// produces the whole window — see windowSize — keeping encoder state
// across internal boundaries so segments are seamless.
//
// requestedSeg is the absolute segment number the caller wants; the
// fast-path check is keyed on it (not just on the first segment of
// the window) because the NVENC/hwaccel path has been seen to exit 0
// with a partially-populated window. If ffmpeg ran and the specific
// segment didn't land, we retry once with a fresh tmpdir — that clears
// the silent-truncation race for most 4K HEVC sources. Failed runs
// count against the window's budget (produceWindow); out of budget it
// returns errWindowUnavailable and the caller 404s so the client can
// fall back to a lower rung.
//
// Concurrent requests for any segment in the same window dedupe on
// the per-window mutex, so we never burn N× CPU on the same transcode.
func (h *HLSHandler) ensureVideoWindow(ctx context.Context, src *source, quality string, ql Quality, windowIdx, requestedSeg, maxHeight int) error {
	// capQuality is the on-disk cache namespace. When a HW height cap is
	// in play the encoder output differs (downscaled to the ceiling), so
	// it must NOT share the uncapped rung's cache — otherwise a capped
	// device and an uncapped one collide on the same {item}/{quality}
	// segments. The player URL path stays "{quality}"; only the cache dir
	// is namespaced (each handler re-derives the same cap from ?caps=).
	capQuality := videoCacheNamespace(src, quality, ql, maxHeight)
	initPath := h.cachePath(src.key, capQuality, "init")
	requestedSegPath := h.cachePath(src.key, capQuality, strconv.Itoa(requestedSeg))
	windowKey := fmt.Sprintf("%s/%s/%d", src.key, capQuality, windowIdx)
	return h.awaitWindow(ctx, "vwin", windowKey, requestedSeg,
		func() bool { return statOK(initPath) && statOK(requestedSegPath) },
		func(ctx context.Context, installed func()) (string, error) {
			return h.transcodeVideoWindow(ctx, src, quality, ql, windowIdx, maxHeight, installed)
		},
		func() error { return h.invalidateWindowSegments(src.key, capQuality, windowIdx) },
	)
}

// videoCacheQuality is the cache-dir namespace for a transcode rung.
// Without a HW height cap it's just the rung name (unchanged on-disk
// layout, so legacy caches stay valid). With a cap it appends "-h<cap>"
// so capped (downscaled) output never aliases uncapped output for the
// same item+rung. A cap below the level's box (boxedCap) appends
// "-box<cap>": its scaled rungs are fitted into 16:9 boxes, a frame the
// "-h<cap>" files made before were not, and a window of those next to one
// of these would play two frame sizes on one init.
func videoCacheQuality(quality string, maxHeight int) string {
	if maxHeight <= 0 {
		return quality
	}
	if boxedCap(maxHeight) {
		return quality + "-box" + strconv.Itoa(maxHeight)
	}
	return quality + "-h" + strconv.Itoa(maxHeight)
}

// videoCacheNamespace is the cache-dir namespace of rung quality (ql) of src
// for a device capped at maxHeight: videoCacheQuality, with "-fit" after it
// for a scaled rung fitted into the level's box by width with no cap below
// it (transcodeGeometry: the medium of a 3840x1390 source, 1920x696). Such a
// rung's files made before scaled to the height, wider than that box
// (1990x720), and a window of those next to one of these would play two
// frame sizes on one init. Every other rung keeps videoCacheQuality.
func videoCacheNamespace(src *source, quality string, ql Quality, maxHeight int) string {
	ns := videoCacheQuality(quality, maxHeight)
	if scaleTargetHeight(ql.Scale) <= 0 || boxedCap(maxHeight) || src == nil || src.probe == nil {
		return ns
	}
	if transcodeGeometry(ql, src.probe.Width, src.probe.Height, maxHeight).fitW > 0 {
		return ns + "-fit"
	}
	return ns
}

// transcodeVideoWindow runs ffmpeg once for windowIdx and installs the
// produced segments into the cache, returning the tail of ffmpeg's
// stderr. Split out from ensureVideoWindow so the partial-install retry
// loop can re-invoke it without duplicating the arg-building code.
func (h *HLSHandler) transcodeVideoWindow(ctx context.Context, src *source, quality string, ql Quality, windowIdx, maxHeight int, installed func()) (string, error) {
	probe := src.probe
	isHDR := probe != nil && probe.IsHDR()
	capQuality := videoCacheNamespace(src, quality, ql, maxHeight)
	initPath := h.cachePath(src.key, capQuality, "init")
	windowStartSec := windowIdx * windowSize * segmentSec
	windowDurSec := windowSize * segmentSec
	if probe != nil && probe.DurationMs > 0 {
		total := int(probe.DurationMs / 1000)
		// +1 because ffmpeg's -t is exclusive and we'd rather over-shoot
		// by a frame than truncate the final segment to nothing.
		if windowStartSec+windowDurSec > total {
			windowDurSec = total - windowStartSec + 1
		}
	}
	if windowDurSec < 1 {
		return "", fmt.Errorf("window %d past source end", windowIdx)
	}

	if err := os.MkdirAll(filepath.Dir(initPath), 0o755); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(initPath), fmt.Sprintf("vwin%d-", windowIdx))
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	// Source dims drive the rung's scale filter for sources larger than
	// the rung's nominal target. Without this, a 4K source fed through
	// the "high" rung would try to encode at native 3840×1606 in
	// libx264/NVENC with -level 4.0 (max 1920×1088) and ffmpeg bails
	// with "InitializeEncoder failed: Invalid Level".
	srcW, srcH := 0, 0
	if probe != nil {
		srcW, srcH = probe.Width, probe.Height
	}
	// HDR->SDR tone-mapping only exists on the libx264 path (see
	// videoEncoderArgs); the NVENC path skips it and produces a desaturated,
	// too-dark picture. Route HDR to libx264 so it tone-maps — but ONLY at
	// ≤1080p, where libx264 keeps up with the 60s-window deadline in real time.
	// A 4K HDR source stays on NVENC (still desaturated) because CPU
	// tone-mapping 4K under real-time serving pressure would stall playback at
	// every window seam; the GPU tonemap_cuda path (follow-up) fixes 4K.
	// useNvenc gates BOTH the input hwaccel flags AND the encoder args so
	// CUDA-decoded frames are never handed to the software filter/encoder
	// chain (which fails with a "no path between colorspaces"/"Impossible to
	// convert" error).
	useNvenc := h.UseNVENC && !(isHDR && srcH > 0 && srcH <= 1080)

	args := []string{
		"-y", "-hide_banner", "-loglevel", "warning",
		"-fflags", "+genpts+igndts+discardcorrupt",
		"-err_detect", "ignore_err",
	}
	if useNvenc {
		// CUDA hwaccel decode keeps frames on the GPU; the matching
		// scale_cuda + h264_nvenc in videoEncoderArgs reads them straight
		// from device memory. Without -hwaccel_output_format cuda the
		// decode lands in system memory and scale_cuda fails with a
		// "no path" error.
		args = append(args, "-hwaccel", "cuda", "-hwaccel_output_format", "cuda")
	}
	// The input: the original, or the window's segments of the package's
	// top video rendition (source.input).
	videoDir := ""
	if src.fromPackage() {
		videoDir = src.mf.Renditions.Video[0].Dir
	}
	in, err := src.input(videoDir, "v", windowStartSec, windowDurSec)
	if err != nil {
		return "", err
	}
	args = append(args, in...)
	args = append(args,
		"-t", strconv.Itoa(windowDurSec),
		"-map", "0:v:0",
	)
	encoder := videoEncoderArgs(ql, h.TranscodePreset, isHDR, useNvenc, h.NVENCPreset, h.NVENCCQ, srcW, srcH, maxHeight)
	// A cut package's first window leaves out the hidden pictures (hidden.go):
	// only the first segment has any, so no other window reads them.
	if src.fromPackage() && windowStartSec == 0 {
		if encoder, err = src.pastHidden(encoder); err != nil {
			return "", err
		}
	}
	args = append(args, encoder...)
	args = append(args,
		// Shift output PTS so segments declare absolute timeline.
		"-output_ts_offset", strconv.Itoa(windowStartSec),
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_time", strconv.Itoa(segmentSec),
		"-hls_init_time", "0",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(tmpDir, "seg_%d.m4s"),
		filepath.Join(tmpDir, "playlist.m3u8"),
	)
	return h.runInstalling(ctx, args, fmt.Sprintf("vwin %d %s/%s", windowIdx, capQuality, src.label()),
		&windowInstaller{h: h, tmpDir: tmpDir, key: src.key, quality: capQuality, windowIdx: windowIdx, installed: installed, path: "encode"})
}

// invalidateWindowSegments removes every cached segment for one
// window, leaving init.bin untouched. Called before a retry so the
// next install can land without colliding with stale partial output.
func (h *HLSHandler) invalidateWindowSegments(itemID, quality string, windowIdx int) error {
	base := windowIdx * windowSize
	for i := 0; i < windowSize; i++ {
		p := h.cachePath(itemID, quality, strconv.Itoa(base+i))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// ensureAudioWindow is the audio counterpart of ensureVideoWindow.
// Same windowing strategy and the same fast-path-keyed-on-the-
// requested-segment + retry behaviour — audio transcodes are usually
// deterministic (AAC + LC + plain ffmpeg path, no NVENC) so the retry
// is rarely needed in practice, but symmetry keeps the recovery
// behaviour predictable across both pipelines.
func (h *HLSHandler) ensureAudioWindow(ctx context.Context, src *source, audioIdx, windowIdx, requestedSeg int) error {
	return h.ensureAudioWindowCh(ctx, src, audioIdx, windowIdx, requestedSeg, 2)
}

// audioCacheKey is the cache namespace of the audio track audioIdx converted
// to channels: audio-N for stereo, as always, audio51-N for 5.1.
func audioCacheKey(audioIdx, channels int) string {
	if channels > 2 {
		return "audio51-" + strconv.Itoa(audioIdx)
	}
	return "audio-" + strconv.Itoa(audioIdx)
}

// ensureAudioWindowCh is ensureAudioWindow for the track converted to
// channels: 2 (stereo AAC), or 6 (5.1 AAC).
func (h *HLSHandler) ensureAudioWindowCh(ctx context.Context, src *source, audioIdx, windowIdx, requestedSeg, channels int) error {
	audioKey := audioCacheKey(audioIdx, channels)
	initPath := h.cachePath(src.key, audioKey, "init")
	requestedSegPath := h.cachePath(src.key, audioKey, strconv.Itoa(requestedSeg))
	windowKey := fmt.Sprintf("%s/%s/%d", src.key, audioKey, windowIdx)
	return h.awaitWindow(ctx, "awin", windowKey, requestedSeg,
		func() bool { return statOK(initPath) && statOK(requestedSegPath) },
		func(ctx context.Context, installed func()) (string, error) {
			return h.transcodeAudioWindow(ctx, src, audioIdx, audioKey, windowIdx, channels, installed)
		},
		func() error { return h.invalidateWindowSegments(src.key, audioKey, windowIdx) },
	)
}

func (h *HLSHandler) transcodeAudioWindow(ctx context.Context, src *source, audioIdx int, audioKey string, windowIdx, channels int, installed func()) (string, error) {
	probe := src.probe
	initPath := h.cachePath(src.key, audioKey, "init")
	windowStartSec := windowIdx * windowSize * segmentSec
	windowDurSec := windowSize * segmentSec
	if probe != nil && probe.DurationMs > 0 {
		total := int(probe.DurationMs / 1000)
		if windowStartSec+windowDurSec > total {
			windowDurSec = total - windowStartSec + 1
		}
	}
	if windowDurSec < 1 {
		return "", fmt.Errorf("audio window %d past source end", windowIdx)
	}

	if err := os.MkdirAll(filepath.Dir(initPath), 0o755); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(initPath), fmt.Sprintf("awin%d-", windowIdx))
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	// The input: the original's audio track audioIdx, or the window's
	// segments of the package's stereo rendition audioIdx (source.input),
	// whose one track is 0:a:0.
	audioDir, stream := "", fmt.Sprintf("0:a:%d", audioIdx)
	if src.fromPackage() {
		if audioIdx >= len(src.mf.Renditions.Audio) {
			return "", fmt.Errorf("the package has no audio rendition %d", audioIdx)
		}
		audioDir, stream = src.mf.Renditions.Audio[audioIdx].Dir, "0:a:0"
	}
	in, err := src.input(audioDir, "a", windowStartSec, windowDurSec)
	if err != nil {
		return "", err
	}
	args := []string{
		"-y", "-hide_banner", "-loglevel", "warning",
		"-fflags", "+genpts+igndts+discardcorrupt",
		"-err_detect", "ignore_err",
	}
	args = append(args, in...)
	args = append(args,
		"-t", strconv.Itoa(windowDurSec),
		"-vn",
		"-map", stream,
	)
	if channels > 2 {
		args = append(args, aacArgsChannels(h.AACEncoder, surroundAudioBitrate, 6)...)
	} else {
		args = append(args, aacArgs(h.AACEncoder, windowAudioBitrate)...)
	}
	args = append(args,
		"-output_ts_offset", strconv.Itoa(windowStartSec),
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_time", strconv.Itoa(segmentSec),
		"-hls_init_time", "0",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(tmpDir, "seg_%d.m4s"),
		filepath.Join(tmpDir, "playlist.m3u8"),
	)
	return h.runInstalling(ctx, args, fmt.Sprintf("awin %d/%d %s", audioIdx, windowIdx, src.label()),
		&windowInstaller{h: h, tmpDir: tmpDir, key: src.key, quality: audioKey, windowIdx: windowIdx, installed: installed, path: "audio"})
}

// A window's segments come out of ffmpeg's hls muxer with their tfdt
// counted from the window's start, whatever -output_ts_offset says: its
// `-f hls -hls_segment_type fmp4` writes each run's baseMediaDecodeTime
// from 0. Window 0's are right; window 1's would start at 0 again instead
// of at 60 s, and MSE would lay every window over the first. So each
// segment is shifted by its window's start (windowInstaller, window.go)
// before it is installed. Within a window the deltas between segments are
// exact (one encoder ran across them), so one bias per window does.

// addTfdtBiasInPlace adds (biasSec × per-track-timescale) to every
// tfdt baseMediaDecodeTime in the file. Used to shift a whole window's
// worth of segments to its correct position in the global timeline.
// Operates in place — the file's byte length doesn't change because
// we only mutate the existing 8-byte bmdt fields.
func addTfdtBiasInPlace(path string, biasSec uint64, timescales map[uint32]uint32) error {
	buf, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	patchMoofTfdtBias(buf, biasSec, timescales)
	return os.WriteFile(path, buf, 0o644)
}

func patchMoofTfdtBias(buf []byte, biasSec uint64, timescales map[uint32]uint32) {
	i := 0
	for i+8 <= len(buf) {
		size := int(uint32(buf[i])<<24 | uint32(buf[i+1])<<16 | uint32(buf[i+2])<<8 | uint32(buf[i+3]))
		boxType := string(buf[i+4 : i+8])
		if size < 8 || i+size > len(buf) {
			return
		}
		if boxType == "moof" {
			patchTrafTfdtBias(buf[i+8:i+size], biasSec, timescales)
		}
		i += size
	}
}

func patchTrafTfdtBias(moof []byte, biasSec uint64, timescales map[uint32]uint32) {
	i := 0
	for i+8 <= len(moof) {
		size := int(uint32(moof[i])<<24 | uint32(moof[i+1])<<16 | uint32(moof[i+2])<<8 | uint32(moof[i+3]))
		boxType := string(moof[i+4 : i+8])
		if size < 8 || i+size > len(moof) {
			return
		}
		if boxType == "traf" {
			addTfdtBiasToTraf(moof[i+8:i+size], biasSec, timescales)
		}
		i += size
	}
}

func addTfdtBiasToTraf(traf []byte, biasSec uint64, timescales map[uint32]uint32) {
	var trackID uint32
	tfdtOffset := -1
	tfdtVersion := uint8(0)
	i := 0
	for i+8 <= len(traf) {
		size := int(uint32(traf[i])<<24 | uint32(traf[i+1])<<16 | uint32(traf[i+2])<<8 | uint32(traf[i+3]))
		boxType := string(traf[i+4 : i+8])
		if size < 8 || i+size > len(traf) {
			return
		}
		switch boxType {
		case "tfhd":
			if i+8+8 <= len(traf) {
				trackID = uint32(traf[i+12])<<24 | uint32(traf[i+13])<<16 | uint32(traf[i+14])<<8 | uint32(traf[i+15])
			}
		case "tfdt":
			tfdtOffset = i
			tfdtVersion = traf[i+8]
		}
		i += size
	}
	if tfdtOffset < 0 || trackID == 0 {
		return
	}
	ts, ok := timescales[trackID]
	if !ok || ts == 0 {
		return
	}
	add := biasSec * uint64(ts)
	if tfdtVersion == 1 {
		cur := uint64(traf[tfdtOffset+12])<<56 |
			uint64(traf[tfdtOffset+13])<<48 |
			uint64(traf[tfdtOffset+14])<<40 |
			uint64(traf[tfdtOffset+15])<<32 |
			uint64(traf[tfdtOffset+16])<<24 |
			uint64(traf[tfdtOffset+17])<<16 |
			uint64(traf[tfdtOffset+18])<<8 |
			uint64(traf[tfdtOffset+19])
		bmdt := cur + add
		traf[tfdtOffset+12] = byte(bmdt >> 56)
		traf[tfdtOffset+13] = byte(bmdt >> 48)
		traf[tfdtOffset+14] = byte(bmdt >> 40)
		traf[tfdtOffset+15] = byte(bmdt >> 32)
		traf[tfdtOffset+16] = byte(bmdt >> 24)
		traf[tfdtOffset+17] = byte(bmdt >> 16)
		traf[tfdtOffset+18] = byte(bmdt >> 8)
		traf[tfdtOffset+19] = byte(bmdt)
	} else {
		cur := uint32(traf[tfdtOffset+12])<<24 |
			uint32(traf[tfdtOffset+13])<<16 |
			uint32(traf[tfdtOffset+14])<<8 |
			uint32(traf[tfdtOffset+15])
		bmdt := cur + uint32(add)
		traf[tfdtOffset+12] = byte(bmdt >> 24)
		traf[tfdtOffset+13] = byte(bmdt >> 16)
		traf[tfdtOffset+14] = byte(bmdt >> 8)
		traf[tfdtOffset+15] = byte(bmdt)
	}
}

// parseInitTimescales walks an init.mp4 in memory and pulls each
// track's (track_ID, timescale) from its mdhd box. Used by the
// window installer so it can patch tfdt's bmdt with the right
// per-track timescale.
func parseInitTimescales(init []byte) map[uint32]uint32 {
	out := map[uint32]uint32{}
	walkChildren(init, func(typ string, body []byte) {
		if typ != "moov" {
			return
		}
		walkChildren(body, func(typ2 string, trak []byte) {
			if typ2 != "trak" {
				return
			}
			var trackID uint32
			var ts uint32
			walkChildren(trak, func(typ3 string, sub []byte) {
				switch typ3 {
				case "tkhd":
					if len(sub) < 24 {
						return
					}
					v := sub[0]
					off := 4 + 8
					if v == 1 {
						off = 4 + 16
					}
					if len(sub) >= off+4 {
						trackID = uint32(sub[off])<<24 | uint32(sub[off+1])<<16 | uint32(sub[off+2])<<8 | uint32(sub[off+3])
					}
				case "mdia":
					walkChildren(sub, func(typ4 string, mdia []byte) {
						if typ4 != "mdhd" || len(mdia) < 20 {
							return
						}
						v := mdia[0]
						off := 4 + 8
						if v == 1 {
							off = 4 + 16
						}
						if len(mdia) >= off+4 {
							ts = uint32(mdia[off])<<24 | uint32(mdia[off+1])<<16 | uint32(mdia[off+2])<<8 | uint32(mdia[off+3])
						}
					})
				}
			})
			if trackID != 0 && ts != 0 {
				out[trackID] = ts
			}
		})
	})
	return out
}

func walkChildren(buf []byte, fn func(typ string, body []byte)) {
	i := 0
	for i+8 <= len(buf) {
		size := int(uint32(buf[i])<<24 | uint32(buf[i+1])<<16 | uint32(buf[i+2])<<8 | uint32(buf[i+3]))
		if size < 8 || i+size > len(buf) {
			return
		}
		typ := string(buf[i+4 : i+8])
		fn(typ, buf[i+8:i+size])
		i += size
	}
}

// ffmpegSlots is the global concurrency cap for ffmpeg invocations.
// Each libx264 1080p run holds ~400-700 MB; with the 2 GiB pod limit
// (and 4 GiB after the deployment bump) running more than a handful
// in parallel OOM-kills the container. A user scrubbing rapidly fans
// out 8+ window requests in seconds — without a cap the pod dies and
// every in-flight player session 502s.
//
// Capacity defaults to FFMPEG_MAX_CONCURRENT (or 3 if unset). Each
// runFFmpeg / runFFmpegWithStdout call acquires before Start and
// releases after Wait. Acquisition is context-aware so a cancelled
// HTTP request doesn't get stuck waiting forever on a full pool.
var ffmpegSlots chan struct{}

// warmFFmpegSlots is a SEPARATE concurrency cap dedicated to background
// warm work (pre-warmed window 0 from Master, plus the explicit /prewarm
// endpoint used by the Zap pager). Without this, a warm goroutine and
// a real request would queue on the same semaphore — under load the
// warm starves the real request, so the user waits longer than they
// would have if the warm had never run.
//
// Capacity defaults to FFMPEG_WARM_MAX_CONCURRENT (or 2 if unset).
// Smaller than the main pool on purpose: warms are best-effort, and
// keeping the warm pool small means the main pool is never starved
// for the real-request slots that drive user-visible latency.
var warmFFmpegSlots chan struct{}

// ctxKey is a private context-key type so we don't collide with anyone
// else's context values.
type ctxKey int

const ctxKeyWarm ctxKey = 1

// withWarmContext marks a context as belonging to a warm goroutine.
// runFFmpeg checks for this marker and routes the acquisition to
// warmFFmpegSlots instead of ffmpegSlots. Warm callers MUST set this
// — otherwise their ffmpeg invocation queues on the real-request pool
// and the whole point of the split (real requests never wait behind
// best-effort warms) is defeated.
func withWarmContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyWarm, true)
}

func isWarmContext(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyWarm).(bool)
	return v
}

func init() {
	n := 3
	if v := os.Getenv("FFMPEG_MAX_CONCURRENT"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	ffmpegSlots = make(chan struct{}, n)

	wn := 2
	if v := os.Getenv("FFMPEG_WARM_MAX_CONCURRENT"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			wn = parsed
		}
	}
	warmFFmpegSlots = make(chan struct{}, wn)
}

// acquireFFmpegSlot blocks until a slot is available or ctx is done.
// Returns a release function the caller MUST call (defer release()).
//
// Routes warm goroutines (ctx marked via withWarmContext) to the
// smaller warmFFmpegSlots pool so real-request transcodes never wait
// behind best-effort warms.
//
// Every media root beside the first adds a place to a pool, and the runs that
// read one root (input) hold at most as many as the pool has
// (storage.Place).
func acquireFFmpegSlot(ctx context.Context, input string) (release func(), err error) {
	pool, name := ffmpegSlots, "ffmpeg"
	if isWarmContext(ctx) {
		pool, name = warmFFmpegSlots, "warm ffmpeg"
	}
	return storage.Place(ctx, name, pool, input)
}

// inputOf is the file ffmpeg's arguments name as its input (-i), of a concat:
// list the first one; "" for none.
func inputOf(args []string) string {
	i := slices.Index(args, "-i")
	if i < 0 || i+1 == len(args) || strings.HasPrefix(args[i+1], "pipe:") {
		return ""
	}
	if list, ok := strings.CutPrefix(args[i+1], "concat:"); ok {
		first, _, _ := strings.Cut(list, "|")
		return first
	}
	return args[i+1]
}

// runFFmpeg executes ffmpeg with the given args, logging its stderr as
// it arrives (prefixed with label). Used by the windowed transcoders and
// the passthrough path. Gated by ffmpegSlots so concurrent window
// requests can't OOM-kill the pod.
//
// It returns the tail of stderr — with -loglevel warning, the lines that
// say why a run failed or came up short — and on a failure an error
// carrying the same tail, so the line that logs the failed request names
// the cause ("ffmpeg: exit status 1: Unknown encoder 'libfdk_aac'")
// instead of a bare exit status. A run that says the storage failed a read
// has failed (errStorageRead), whatever its exit status (cutshort.go).
func (h *HLSHandler) runFFmpeg(ctx context.Context, args []string, label string) (string, error) {
	return h.runFFmpegHeard(ctx, args, label, &toolMessages{})
}

// runFFmpegHeard is runFFmpeg with said watching the run's messages, for a
// caller that asks it while the run goes on.
func (h *HLSHandler) runFFmpegHeard(ctx context.Context, args []string, label string, said *toolMessages) (string, error) {
	input := inputOf(args)
	release, err := acquireFFmpegSlot(ctx, input)
	if err != nil {
		return "", fmt.Errorf("ffmpeg slot wait: %w", err)
	}
	defer release()
	tail := &tailBuffer{max: stderrTailBytes}
	cmd := exec.CommandContext(ctx, h.FFmpegBin, args...)
	// A writer, not StderrPipe: Wait returns only after all of stderr has
	// been copied, so the tail is complete (with a pipe, Wait closes it
	// while the reader may still be draining — losing the last lines,
	// which are the ones that matter).
	cmd.Stderr = io.MultiWriter(said, stderrLog(label), tail)
	if err := storage.Run(ctx, cmd, input, nil); err != nil {
		// A run the storage failed a read of is that failure, however it
		// ended (cutshort.go).
		if serr := said.err(); serr != nil {
			err = fmt.Errorf("%w: %w", serr, err)
		}
		if t := tail.String(); t != "" {
			return t, fmt.Errorf("ffmpeg: %w: %s", err, t)
		}
		return "", fmt.Errorf("ffmpeg: %w", err)
	}
	if err := said.err(); err != nil {
		return tail.String(), fmt.Errorf("ffmpeg exited 0: %w", err)
	}
	return tail.String(), nil
}

// stderrTailBytes bounds the stderr kept per ffmpeg run for errors and
// logs: the fatal line and a few warnings before it.
const stderrTailBytes = 1024

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max     int
	buf     []byte
	partial bool // buf starts mid-line: the front was dropped there
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.partial = !isLineBreak(rune(t.buf[over-1]))
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func isLineBreak(r rune) bool { return r == '\n' || r == '\r' }

// String is the tail on one line of at most max bytes: its last
// non-empty lines, trimmed, joined with " | ". A line whose start was
// dropped goes too.
func (t *tailBuffer) String() string {
	s := string(t.buf)
	if t.partial {
		if i := strings.IndexFunc(s, isLineBreak); i >= 0 {
			s = s[i+1:]
		}
	}
	lines := strings.FieldsFunc(s, isLineBreak)
	out := lines[:0]
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	s = strings.Join(out, " | ")
	for len(s) > t.max && len(out) > 1 {
		out = out[1:]
		s = strings.Join(out, " | ")
	}
	return s
}

// stderrLog is an io.Writer logging each chunk of ffmpeg stderr with
// label.
type stderrLog string

func (label stderrLog) Write(p []byte) (int, error) {
	log.Printf("ffmpeg %s: %s", string(label), strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func statOK(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Size() > 0
}

// AudioPlaylist returns the audio-only media playlist for one source
// audio track. Same shape as the video Playlist: VOD, fixed
// segmentSec segments, #EXT-X-MAP to init.mp4.
func (h *HLSHandler) AudioPlaylist(w http.ResponseWriter, r *http.Request) {
	audioStr := chi.URLParam(r, "audioIdx")
	audioIdx, err := strconv.Atoi(audioStr)
	if err != nil || audioIdx < 0 {
		http.Error(w, "bad audio index", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	gridPlaylist(w, r, src)
}

// gridPlaylist writes the media playlist of an audio rendition of src on the
// 6 s grid: floor(d/6) segments and a tail over 0.5 s.
func gridPlaylist(w http.ResponseWriter, r *http.Request, src *source) {
	durSec := float64(src.probe.DurationMs) / 1000.0
	if durSec <= 0 {
		http.Error(w, "source has no duration", http.StatusBadGateway)
		return
	}
	q := r.URL.RawQuery
	if q != "" {
		q = "?" + q
	}
	segCount := int(durSec / float64(segmentSec))
	tail := durSec - float64(segCount*segmentSec)
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:7\n")
	sb.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segmentSec))
	sb.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	sb.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"init.mp4%s\"\n", q))
	for n := 0; n < segCount; n++ {
		sb.WriteString(fmt.Sprintf("#EXTINF:%d.000,\n%d.m4s%s\n", segmentSec, n, q))
	}
	if tail > 0.5 {
		sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%d.m4s%s\n", tail, segCount, q))
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(sb.String()))
}

// AudioInitSegment serves the audio init.mp4 for one source audio
// track. Produced by the same window 0 invocation that emits the audio
// segments, mirroring the video init/segment alignment guarantee.
func (h *HLSHandler) AudioInitSegment(w http.ResponseWriter, r *http.Request) {
	audioStr := chi.URLParam(r, "audioIdx")
	audioIdx, err := strconv.Atoi(audioStr)
	if err != nil || audioIdx < 0 {
		http.Error(w, "bad audio index", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	if h.pinned(r) {
		h.serveLiveAudio(w, r, src, audioIdx, -1)
		return
	}
	if err := h.ensureAudioWindow(r.Context(), src, audioIdx, 0, 0); err != nil {
		log.Printf("hls audio init %s/%d: %v", src.key, audioIdx, err)
		windowError(w, err, "audio init")
		return
	}
	h.serveCached(w, r, h.cachePath(src.key, "audio-"+audioStr, "init"), "video/mp4")
}

// AudioSegment serves one audio segment. Windowed transcode: a cache
// miss runs one ffmpeg for the whole containing window so the AAC
// frame boundaries inside the window line up without overlap.
func (h *HLSHandler) AudioSegment(w http.ResponseWriter, r *http.Request) {
	audioStr := chi.URLParam(r, "audioIdx")
	segStr := chi.URLParam(r, "seg")
	audioIdx, err := strconv.Atoi(audioStr)
	if err != nil || audioIdx < 0 {
		http.Error(w, "bad audio index", http.StatusBadRequest)
		return
	}
	seg, err := strconv.Atoi(segStr)
	if err != nil || seg < 0 {
		http.Error(w, "bad segment number", http.StatusBadRequest)
		return
	}
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return
	}
	if h.pinned(r) {
		h.serveLiveAudio(w, r, src, audioIdx, seg)
		return
	}
	if probe := src.probe; probe != nil && probe.DurationMs > 0 {
		total := float64(probe.DurationMs) / 1000.0
		if float64(seg*segmentSec) >= total {
			http.Error(w, "segment past end", http.StatusNotFound)
			return
		}
	}
	windowIdx := seg / windowSize
	if err := h.ensureAudioWindow(r.Context(), src, audioIdx, windowIdx, seg); err != nil {
		log.Printf("hls audio seg %s/%d/%d (win %d): %v", src.key, audioIdx, seg, windowIdx, err)
		windowError(w, err, "audio segment")
		return
	}
	cachePath := h.cachePath(src.key, "audio-"+audioStr, strconv.Itoa(seg))
	if _, err := os.Stat(cachePath); err != nil {
		http.Error(w, "segment unavailable", http.StatusNotFound)
		return
	}
	h.serveCached(w, r, cachePath, "video/iso.segment")
	if h.Live.shadowing() {
		if src.fromPackage() {
			h.shadowPackageAudio(src, audioIdx, seg)
		} else {
			h.shadowAudio(src, audioIdx, seg)
		}
	}
}

// scaleTargetHeight extracts the target height from a "scale=-2:<h>"
// expression (the only shape used in QualityLadder). Returns 0 when the
// expression isn't of that form so the caller leaves the rung untouched.
func scaleTargetHeight(scale string) int {
	const pfx = "scale=-2:"
	if !strings.HasPrefix(scale, pfx) {
		return 0
	}
	if h, err := strconv.Atoi(scale[len(pfx):]); err == nil {
		return h
	}
	return 0
}

// videoEncoderArgs is the shared video encoding config — every segment
// + the init must produce identical codec parameters or MSE silently
// drops the append (no error, just an empty buffered range). Pinning
// profile, level, and color space is what lets us advertise a single
// codec string in the master playlist (avc1.640028 = H.264 High @
// Level 4.0 in BT.709 SDR) that browsers actually recognise.
//
// Two encoder paths:
//   - libx264 (CPU). Default when nvenc is not available. Slow but
//     portable. The filter chain explicitly tonemaps HDR via zscale +
//     hable; SDR sources keep the chain simple to avoid "no path
//     between colorspaces" errors on rips without explicit matrix
//     tags.
//   - h264_nvenc (GPU). Reads CUDA-decoded frames straight off the
//     device (caller must add `-hwaccel cuda -hwaccel_output_format
//     cuda` on the input side), scales on-device via scale_cuda, and
//     encodes via NVENC. ~10× faster on 1080p HEVC than libx264. HDR
//     tonemapping is intentionally skipped here — libplacebo on CUDA
//     is touchy with the bundled ffmpeg build and the source pool
//     skews heavily SDR; if a HDR source lands here it'll just look
//     desaturated, which beats failing to play.
//
// The frame size comes from transcodeGeometry, the same numbers the
// master playlist advertises.
func videoEncoderArgs(ql Quality, preset string, isHDR, useNvenc bool, nvencPreset, nvencCQ string, srcW, srcH, maxHeight int) []string {
	g := transcodeGeometry(ql, srcW, srcH, maxHeight)
	if useNvenc {
		// nv12 is NVENC's native 8-bit pixel format. Forcing the
		// post-scale frame into nv12 also downconverts 10-bit HEVC
		// input (yuv420p10le) to 8-bit so h264_nvenc can encode it
		// — h264 profile=high doesn't support 10-bit. yuv420p hits
		// "Impossible to convert" because scale_cuda outputs CUDA
		// frames and libavfilter auto-inserts a SW scaler that
		// can't read them.
		var vf string
		switch {
		case g.scaleH > 0:
			vf = fmt.Sprintf("scale_cuda=-2:%d:format=nv12", g.scaleH)
		case g.fitW > 0:
			vf = fmt.Sprintf("scale_cuda=%d:%d:format=nv12", g.fitW, g.fitH)
		default:
			// Source ≤1080p — no resize, just the format conversion.
			// scale_cuda needs w/h params; iw:ih = "input width
			// and height" = passthrough.
			vf = "scale_cuda=iw:ih:format=nv12"
		}
		return []string{
			"-vf", vf,
			"-c:v", "h264_nvenc",
			"-preset", nvencPreset,
			"-rc:v", "vbr",
			"-cq", nvencCQ,
			"-profile:v", "high",
			"-level:v", "4.0",
			"-b_ref_mode", "middle",
			"-spatial_aq", "1",
			"-rc-lookahead", "20",
			// -forced-idr 1 makes h264_nvenc honour the
			// -force_key_frames expression below. Without it NVENC
			// inserts IDRs on its own ~10 s schedule (GOP/keyint
			// driven), the HLS muxer splits at NVENC's IDR cadence
			// instead of the requested segmentSec, and a 60 s
			// window yields 6 ≈10.4 s segments rather than 10 × 6 s
			// — so any segment index ≥ 6 of a window 404s because
			// the file simply doesn't exist on disk. (Matches the
			// "force_key_frames + output_ts_offset interaction"
			// known issue called out in commit bb81aa9.)
			"-forced-idr", "1",
			"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSec),
		}
	}
	vf := "format=yuv420p"
	if isHDR {
		vf = "zscale=transfer=linear:npl=100,format=gbrpf32le,tonemap=tonemap=hable:desat=0,zscale=primaries=709:transfer=709:matrix=709:range=tv,format=yuv420p"
	}
	switch {
	case g.scaleH > 0:
		vf = fmt.Sprintf("scale=-2:%d,", g.scaleH) + vf
	case g.fitW > 0:
		vf = fmt.Sprintf("scale=%d:%d,", g.fitW, g.fitH) + vf
	}
	return []string{
		"-vf", vf,
		"-c:v", "libx264",
		"-preset", preset,
		"-tune", "zerolatency",
		"-crf", ql.CRF,
		"-profile:v", "high",
		"-level:v", "4.0",
		"-pix_fmt", "yuv420p",
		"-color_primaries", "bt709",
		"-color_trc", "bt709",
		"-colorspace", "bt709",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSec),
	}
}

// videoRange maps a source's transfer function to the HLS EXT-X-STREAM-INF
// VIDEO-RANGE attribute (RFC 8216bis §4.4.4.2): smpte2084 -> PQ (HDR10),
// arib-std-b67 -> HLG; everything else (including a nil probe) -> SDR. The
// on-the-fly master omitted this, so a passed-through HDR HEVC variant was
// mis-signalled as SDR and HDR displays never engaged HDR mode. A transcoded
// variant is always tagged SDR by the caller (its output is BT.709 H.264).
func videoRange(p *Probe) string {
	if p == nil {
		return "SDR"
	}
	switch strings.ToLower(p.ColorTransfer) {
	case "smpte2084":
		return "PQ"
	case "arib-std-b67":
		return "HLG"
	default:
		return "SDR"
	}
}

// ensureCached writes the output of `produce` to cachePath atomically
// (via a `.tmp` rename) and dedupes concurrent producers for the same
// path. If the file already exists and is non-empty, returns
// immediately. Otherwise, the FIRST caller to take the per-path mutex
// runs the producer; subsequent callers wait, then find the cached
// file ready.
func (h *HLSHandler) ensureCached(ctx context.Context, cachePath string, produce func(io.Writer) error) error {
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	mu := h.lockFor(cachePath)
	mu.Lock()
	defer mu.Unlock()
	// Re-check after acquiring lock — another caller may have written.
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		return nil
	}
	tmp := cachePath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := produce(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (h *HLSHandler) lockFor(key string) *sync.Mutex {
	mu, _ := h.segmentLocks.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func (h *HLSHandler) cachePath(itemID, quality, leaf string) string {
	// SHA-1 the item id so filesystem-unsafe characters can't escape.
	hash := sha1.Sum([]byte(itemID))
	id := hex.EncodeToString(hash[:8])
	return filepath.Join(h.CacheDir, id, quality, leaf+".bin")
}

func (h *HLSHandler) serveCached(w http.ResponseWriter, r *http.Request, path, ctype string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "cache read", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	// Aggressive caching — segments are immutable by content.
	w.Header().Set("Cache-Control", "public, max-age=3600, immutable")
	w.Header().Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	_, _ = io.Copy(w, f)
}

// StartCacheSweeper deletes cached HLS files older than maxAge every
// `every` interval. Cheap time-based eviction — fine for the current
// scale; a per-pod LRU is overkill at one user.
func (h *HLSHandler) StartCacheSweeper(ctx context.Context, every, maxAge time.Duration) {
	t := time.NewTicker(every)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				h.sweep(maxAge)
			}
		}
	}()
}

func (h *HLSHandler) sweep(maxAge time.Duration) {
	h.windowFails.prune()
	h.Packages.prune()
	h.sweepIndexes()
	cutoff := time.Now().Add(-maxAge)
	pruneServeCaches(cutoff)
	indexes := h.indexDir()
	_ = filepath.Walk(h.CacheDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() && path == indexes {
			return filepath.SkipDir // the stream copy's indexes: kept as long as they are used
		}
		if err != nil || info.IsDir() {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
		return nil
	})
}
