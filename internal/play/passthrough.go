package play

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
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
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/metrics"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// Stream-copy passthrough for on-demand items whose codecs are already
// browser-compatible: nothing is re-encoded, the video and the first audio
// track are repackaged into CMAF segments of one rendition, so the bytes the
// browser decodes are the source bytes.
//
// The plan groups the source's keyframes into segments of at least
// passTargetSec, its times the presentation from the source's start. Segment
// n holds the video from its keyframe to the next one's, in decode order, and
// the audio presented in that span. An MP4 is cut in Go from its sample
// tables (remuxcopy.go); any other container by copying a range around the
// segment with ffmpeg and cutting that the same way (copycut.go). ffmpeg
// cannot cut a segment out by itself: its copy ends each track by decode time,
// keeps what it read before the keyframe asked for, and puts a segment's
// place in time in its own run's header, not in the segment.

// passTargetSec is the target minimum segment duration. The last
// keyframe before this threshold rolls into the previous segment;
// the next keyframe starts a new one. Actual segment durations are
// therefore source-GOP-dependent — typically 6–10 s.
const passTargetSec = 6.0

type passSegment struct {
	StartSec float64 `json:"start"`
	DurSec   float64 `json:"dur"`
}

type passPlan struct {
	DurationMs int64         `json:"duration_ms"`
	Segments   []passSegment `json:"segments"`
}

// copyStamp names a version of an original: its size and modification time,
// the time in whole seconds, so that a share mounted again with another
// precision ends no session.
func copyStamp(st os.FileInfo) string {
	return strconv.FormatInt(st.Size(), 36) + "-" + strconv.FormatInt(st.ModTime().Unix(), 36)
}

// copyNamespace is the cache folder of the stream copy of the original at
// file, and the stamp in its name: a replaced original is served nothing made
// of the old one.
func copyNamespace(file string) (ns, stamp string, err error) {
	st, err := statMedia(file)
	if err != nil {
		return "", "", err
	}
	stamp = copyStamp(st)
	return "copy-" + copyPipelineVersion + "-" + stamp, stamp, nil
}

// loadOrBuildPlan returns the cached segment plan of src, building one on a
// miss. The plan is small (~few KB per movie) so we just JSON-encode it next
// to the segment cache.
func (h *HLSHandler) loadOrBuildPlan(ctx context.Context, src *source) (*passPlan, error) {
	// Counted here, before the work may be left: with no key it runs once.
	h.lateWork.Add(1)
	return storage.Once(ctx, src.file, "", func(ctx context.Context) (*passPlan, error) {
		defer h.lateWork.Done()
		return h.loadOrBuildPlanAt(ctx, src, 0)
	})
}

// loadOrBuildPlanAt is loadOrBuildPlan reading an original without sample
// tables through at rate bytes/s for its keyframes, its ffprobe at the lowest
// CPU priority (0: as fast as it goes). A plan is kept only of a copy whose
// start can be made (tryCopy).
func (h *HLSHandler) loadOrBuildPlanAt(ctx context.Context, src *source, rate int64) (*passPlan, error) {
	ns, _, err := copyNamespace(src.file)
	if err != nil {
		return nil, err
	}
	itemID, planPath := src.key, h.cachePath(src.key, ns, "plan")
	if b, err := os.ReadFile(planPath); err == nil {
		var p passPlan
		if json.Unmarshal(b, &p) == nil && len(p.Segments) > 0 {
			return &p, nil
		}
	}
	mu := h.lockFor("copyplan/" + itemID)
	mu.Lock()
	defer mu.Unlock()
	if b, err := os.ReadFile(planPath); err == nil {
		var p passPlan
		if json.Unmarshal(b, &p) == nil && len(p.Segments) > 0 {
			return &p, nil
		}
	}
	// A plan kept with the persisted indexes (an MPEG-TS original's, whose
	// item folder the cache's sweep dropped) is not made again.
	if dir := h.indexDir(); dir != "" {
		if st, err := statMedia(src.file); err == nil {
			if p, ok := readPersistedPlan(dir, src.file, st); ok && p.Failed == "" {
				if b, err := json.MarshalIndent(p.Plan, "", "  "); err == nil {
					_ = writeFileAtomic(planPath, b)
				}
				return p.Plan, nil
			}
		}
	}
	plan, err := buildPassPlan(ctx, h.FFprobeBin, src.file, rate, src.probe.StartTimeNs)
	if err != nil {
		return nil, err
	}
	if err := h.tryCopy(ctx, src, plan, ns); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
		return nil, err
	}
	b, _ := json.MarshalIndent(plan, "", "  ")
	if err := os.WriteFile(planPath, b, 0o644); err != nil {
		return nil, err
	}
	return plan, nil
}

// buildPassPlan enumerates the video keyframes in src, which starts at
// originNs, and groups them into segments of ≥ passTargetSec. The first
// segment starts at 0, the last runs to EOF.
//
// Keyframe extraction prefers the in-memory mp4ff path which reads the
// MP4 sample tables directly (~100 ms for a 4 GB remux). ffprobe is the
// fallback for every other container.
func buildPassPlan(ctx context.Context, ffprobeBin, src string, rate, originNs int64) (*passPlan, error) {
	durMs, err := probeDurationMs(ctx, ffprobeBin, src)
	if err != nil {
		return nil, fmt.Errorf("probe duration: %w", err)
	}
	kf, err := keyframesViaMp4ff(src, originNs)
	if storageError(err) {
		// ffprobe would read what it can and say nothing.
		return nil, fmt.Errorf("keyframes: %w", err)
	}
	// sizes[i] is the video from keyframe i to the next one, in bytes.
	var sizes []int64
	if err != nil {
		log.Printf("mp4ff keyframes %s: %v — falling back to ffprobe", filepath.Base(src), err)
		listed, err := listKeyframes(ctx, ffprobeBin, src, rate)
		if err != nil {
			return nil, fmt.Errorf("probe keyframes: %w", err)
		}
		kf = nil
		for _, k := range listed {
			kf = append(kf, k.at-float64(originNs)/1e9)
			sizes = append(sizes, k.bytes)
		}
	}
	if len(kf) == 0 {
		return nil, fmt.Errorf("source has no detectable keyframes")
	}
	segs, starts := groupKeyframes(kf, durMs)
	for n, s := range segs {
		if s.DurSec > maxCopySegmentSec {
			return nil, refuseCopy("segment %d is %.0f s long", n, s.DurSec)
		}
		if sizes == nil {
			continue
		}
		from, to := starts[n], len(sizes)
		if n == 0 {
			from = 0
		}
		if n+1 < len(starts) {
			to = starts[n+1]
		}
		var size int64
		for _, b := range sizes[from:to] {
			size += b
		}
		if size > maxCopySegmentBytes {
			return nil, refuseCopy("segment %d is %d MB", n, size>>20)
		}
	}
	return &passPlan{DurationMs: durMs, Segments: segs}, nil
}

// groupKeyframes groups the keyframe times kf (seconds from the source's
// start, ascending, at least one) into the plan's segments: each from a
// keyframe to the first one at least passTargetSec after it, the first from 0,
// the last to the end of a source of durMs. starts holds each segment's
// keyframe, an index of kf. The Go remux of the stream copy groups its
// keyframes alike (remuxcopy.go).
func groupKeyframes(kf []float64, durMs int64) (segs []passSegment, starts []int) {
	durSec := float64(durMs) / 1000.0
	segs = make([]passSegment, 0, len(kf)/2+1)
	// Of keyframes before the start, the last: an edit list starts there.
	first := 0
	for first+1 < len(kf) && kf[first+1] <= 0 {
		first++
	}
	lastStart, lastIdx := kf[first], first
	for i := first + 1; i < len(kf); i++ {
		if kf[i]-lastStart >= passTargetSec {
			segs = append(segs, passSegment{StartSec: lastStart, DurSec: kf[i] - lastStart})
			starts = append(starts, lastIdx)
			lastStart, lastIdx = kf[i], i
		}
	}
	if durSec > lastStart+0.001 {
		segs = append(segs, passSegment{StartSec: lastStart, DurSec: durSec - lastStart})
		starts = append(starts, lastIdx)
	}
	if len(segs) > 0 {
		segs[0] = passSegment{DurSec: segs[0].StartSec + segs[0].DurSec}
	}
	return segs, starts
}

// keyframesViaMp4ff reads the times an MP4's keyframes are presented at, from
// the source's start at originNs, out of its sample tables. DecModeLazyMdat
// tells mp4ff to skip reading the mdat payload (which is the entire video
// bitstream — gigabytes), so this finishes in O(moov size) instead of O(file
// size).
func keyframesViaMp4ff(src string, originNs int64) ([]float64, error) {
	f, err := openSource(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	mf, err := mp4.DecodeFile(f, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return nil, fmt.Errorf("mp4 decode: %w", err)
	}
	if mf.Moov == nil || mf.Moov.Mvhd == nil {
		return nil, errors.New("no moov")
	}
	vt, _ := copyTraks(mf.Moov)
	if vt == nil {
		return nil, errors.New("no video track")
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	video, err := copyTrackOf(mf, vt, 1, originNs, st.Size())
	if err != nil {
		return nil, err
	}
	kf, _ := video.keyframes()
	if len(kf) == 0 {
		return nil, errors.New("no keyframe")
	}
	return kf, nil
}

// probeDurationMs reads the format duration via a small ffprobe call.
func probeDurationMs(ctx context.Context, ffprobeBin, src string) (int64, error) {
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		src,
	)
	said := &toolMessages{}
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, said
	err := storage.Run(ctx, cmd, src, nil)
	out := stdout.Bytes()
	// A read the storage failed is that failure, however ffprobe ended.
	if serr := said.err(); serr != nil {
		return 0, serr
	}
	if err != nil {
		return 0, err
	}
	if err := endReadable(src); err != nil {
		return 0, err
	}
	var secs float64
	_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &secs)
	return int64(secs * 1000), nil
}

// listedKeyframe is a keyframe as the packet listing gives it: the time it is
// presented at, and the bytes of the video from it to the next one.
type listedKeyframe struct {
	at    float64
	bytes int64
}

// listKeyframes lists every keyframe of the primary video stream, in the
// order they are presented, from the flags of its packets: IDR pictures and
// recovery points of H.264, the random access pictures of HEVC. No picture is
// decoded (a decoder asked for keyframes only gives the IDR pictures of H.264
// alone, one in dozens of an open-GOP broadcast).
//
// ffprobe reads the file from its standard input: of a read the storage fails
// it lists the keyframes up to there and says nothing that tells it from bad
// data, so the server reads the file itself and a failed read is its error.
// An MP4 with its index behind its media lists nothing through a pipe: that
// one ffprobe reads by its path.
//
// With a rate (bytes/s), the file is fed at that rate, ffprobe at the lowest
// CPU priority: a background build that leaves the storage and the CPU to
// playback.
func listKeyframes(ctx context.Context, ffprobeBin, src string, rate int64) ([]listedKeyframe, error) {
	kf, err := runKeyframes(ctx, ffprobeBin, src, rate, true)
	if rate > 0 || storageError(err) || err == nil && len(kf) > 0 {
		return kf, err
	}
	return runKeyframes(ctx, ffprobeBin, src, rate, false)
}

// runKeyframes is one ffprobe run of listKeyframes, the file fed to it
// (piped) or named to it.
func runKeyframes(ctx context.Context, ffprobeBin, src string, rate int64, piped bool) ([]listedKeyframe, error) {
	input, named := src, src
	var stdin io.Reader
	var fed sourceFile
	if piped {
		named = "" // fed by the server's own reads, which have the limit
		f, err := openSource(src)
		fed = f
		if err != nil {
			return nil, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		var from io.ReaderAt = f
		if rate > 0 {
			from = &rateReader{r: f, rate: rate, start: time.Now()}
		}
		stdin, input = io.NewSectionReader(from, 0, st.Size()), "pipe:0"
	}
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time,size,flags",
		"-of", "compact=p=0",
		input,
	)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	said := &toolMessages{}
	cmd.Stdout, cmd.Stderr = &stdout, io.MultiWriter(said, &stderr)
	// A failed read of the file fed to it is Run's error when ffprobe
	// itself ended well; one ffprobe says it had is that failure, however
	// it ended. A read that was given up is one whatever ffprobe made of
	// the end of its input.
	err := storage.Run(ctx, cmd, named, func(p *os.Process) {
		if rate > 0 {
			lowestPriority(p.Pid)
		}
	})
	if errors.Is(err, storage.ErrAway) {
		return nil, err
	}
	if away := gaveUp(fed); away != nil {
		return nil, away
	}
	if serr := said.err(); serr != nil {
		return nil, serr
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	// A line a packet: pts_time=1.400000|size=4096|flags=K__
	var kf []listedKeyframe
	for _, l := range strings.Split(stdout.String(), "\n") {
		var at, flags string
		var size int64
		for _, field := range strings.Split(strings.TrimSpace(l), "|") {
			switch name, v, _ := strings.Cut(field, "="); name {
			case "pts_time":
				at = v
			case "size":
				size, _ = strconv.ParseInt(v, 10, 64)
			case "flags":
				flags = v
			}
		}
		if v, err := strconv.ParseFloat(at, 64); err == nil && strings.HasPrefix(flags, "K") {
			kf = append(kf, listedKeyframe{at: v})
		}
		if len(kf) > 0 {
			kf[len(kf)-1].bytes += size
		}
	}
	slices.SortStableFunc(kf, func(a, b listedKeyframe) int { return cmp.Compare(a.at, b.at) })
	return kf, nil
}

// copySource is the original the stream-copy request r reads, and the cache
// folder of its copy: /copy/ needs the original's own bytes, so a package is
// never stream-copied (the master never points a client there for one) and
// answers 404. A session of an original since replaced (its o= the master's
// stamp of it) is answered 410: it has the old one's init, and loads the
// title again.
func (h *HLSHandler) copySource(w http.ResponseWriter, r *http.Request) (*source, string) {
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return nil, ""
	}
	if src.fromPackage() {
		http.Error(w, "stream copy needs the original", http.StatusNotFound)
		return nil, ""
	}
	// The copy is the original's own picture: none over the limit.
	if !capsOf(r).fits(src.probe.Width, src.probe.Height) {
		refuseTaller(w)
		return nil, ""
	}
	ns, stamp, err := copyNamespace(src.file)
	if err != nil {
		log.Printf("stream copy %s: %v", src.key, err)
		if answeredAway(w, err) {
			return nil, ""
		}
		http.Error(w, "source read failed", http.StatusBadGateway)
		return nil, ""
	}
	if of := r.URL.Query().Get("o"); of != "" && of != stamp {
		http.Error(w, "the original was replaced", http.StatusGone)
		return nil, ""
	}
	return src, ns
}

// goCopy is the index the Go remux copies the original of src from, nil when
// ffmpeg copies it: not an ISO media file, or one mp4ff cannot index — which a
// session pinned to the Go remux is not (liveSession), so that is its error.
// A read the storage failed is an error too: the two makers' segments are not
// mixed in one session over it.
func (h *HLSHandler) goCopy(src *source, pinned bool) (*copyIndex, error) {
	var ix *copyIndex
	err := errors.New("not an ISO media file")
	if isoBMFF(src.probe.Container) {
		ix, err = loadCopyIndex(src.file, src.probe.DurationMs, src.probe.StartTimeNs)
	}
	switch {
	case err == nil && len(ix.plan.Segments) > 0:
		return ix, nil
	case err == nil:
		err = errors.New("no segment in the plan")
	}
	// A refused one is not ffmpeg's either.
	if pinned || transientCopyError(err) || errors.Is(err, errCopyRefused) {
		return nil, err
	}
	return nil, nil
}

// copyPlan is the plan of the stream copy of src: the Go remux's ix, else the
// one kept or made for ffmpeg.
func (h *HLSHandler) copyPlan(ctx context.Context, src *source, ix *copyIndex) (*passPlan, error) {
	if ix != nil {
		return ix.plan, nil
	}
	return h.loadOrBuildPlan(ctx, src)
}

// PassthroughPlaylist serves the single-rendition media playlist for a
// stream-copy passthrough. EXTINF durations come from the source's
// actual keyframe spacing because a copy can't re-time samples.
func (h *HLSHandler) PassthroughPlaylist(w http.ResponseWriter, r *http.Request) {
	src, _ := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	var plan *passPlan
	ix, err := h.goCopy(src, h.pinned(r))
	if err == nil {
		plan, err = h.copyPlan(r.Context(), src, ix)
	}
	if err != nil {
		log.Printf("passthrough plan %s: %v", itemID, err)
		if answeredAway(w, err) {
			return
		}
		http.Error(w, "plan failed", http.StatusBadGateway)
		return
	}
	q := r.URL.RawQuery
	if q != "" {
		q = "?" + q
	}
	maxDur := 0
	var body strings.Builder
	body.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"init.mp4%s\"\n", q))
	for n, seg := range plan.Segments {
		if d := int(seg.DurSec) + 1; d > maxDur {
			maxDur = d
		}
		body.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%d.m4s%s\n", seg.DurSec, n, q))
	}
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:7\n")
	sb.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", maxDur))
	sb.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	sb.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	sb.WriteString(body.String())
	sb.WriteString("#EXT-X-ENDLIST\n")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(sb.String()))
}

// PassthroughInit serves the CMAF init segment for the copy rendition: the
// sample entries of the source's video and first audio track.
func (h *HLSHandler) PassthroughInit(w http.ResponseWriter, r *http.Request) {
	src, ns := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	initPath := h.cachePath(itemID, ns, "init")
	if statOK(initPath) {
		h.serveCached(w, r, initPath, "video/mp4")
		return
	}
	ix, err := h.goCopy(src, h.pinned(r))
	switch {
	case err != nil:
	case ix != nil:
		err = h.goCopyInit(r.Context(), ix, initPath)
	default:
		var plan *passPlan
		if plan, err = h.loadOrBuildPlan(r.Context(), src); err == nil {
			err = h.ensurePassthroughInit(r.Context(), src, plan, initPath)
		}
	}
	if err != nil {
		log.Printf("passthrough init %s: %v", itemID, err)
		if answeredAway(w, err) {
			return
		}
		http.Error(w, "init failed", http.StatusBadGateway)
		return
	}
	h.serveCached(w, r, initPath, "video/mp4")
}

// goCopyInit makes the init of the Go remux ix be in the cache at path.
func (h *HLSHandler) goCopyInit(ctx context.Context, ix *copyIndex, path string) error {
	err := h.ensureCached(ctx, path, func(w io.Writer) error {
		_, err := w.Write(ix.init)
		return err
	})
	countRemux("copy-init", err)
	return err
}

// madeCopy is what was written of a copy segment: the time its last frame ends
// at, whether the source gave less than the segment holds (bad data, a cut
// file) and whether what it gave has a hole. Of a copy ffmpeg made, predicted
// is a segment that does not start with a picture coded by itself, silent one
// without the original's sound.
type madeCopy struct {
	end       float64
	cut       bool
	holed     bool
	predicted bool
	silent    bool
}

// PassthroughSegment serves segment N from the plan, made unless it is in the
// cache.
func (h *HLSHandler) PassthroughSegment(w http.ResponseWriter, r *http.Request) {
	seg, err := strconv.Atoi(chi.URLParam(r, "seg"))
	if err != nil || seg < 0 {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	src, ns := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	// A segment made before is served as it is, the original's index not read.
	cachePath := h.cachePath(itemID, ns, strconv.Itoa(seg))
	if statOK(cachePath) {
		h.serveCached(w, r, cachePath, "video/iso.segment")
		return
	}
	var plan *passPlan
	ix, err := h.goCopy(src, h.pinned(r))
	if err == nil {
		plan, err = h.copyPlan(r.Context(), src, ix)
	}
	if err != nil {
		log.Printf("passthrough plan %s: %v", itemID, err)
		if answeredAway(w, err) {
			return
		}
		http.Error(w, "plan failed", http.StatusBadGateway)
		return
	}
	if seg >= len(plan.Segments) {
		http.Error(w, "segment past end", http.StatusNotFound)
		return
	}
	// Refused, the request leaves it to be made for the next one.
	h.lateWork.Add(1)
	short, err := storage.Once(r.Context(), src.file, "", func(ctx context.Context) (string, error) {
		defer h.lateWork.Done()
		return h.ensurePassthroughSegment(ctx, itemID, plan, seg, cachePath, func(ctx context.Context, out io.Writer) (madeCopy, error) {
			if ix != nil {
				made, err := ix.made(seg, out)
				countRemux("copy-segment", err)
				return made, err
			}
			return h.cutSegment(ctx, src, plan, seg, ns, out)
		})
	})
	if err != nil {
		log.Printf("passthrough seg %s/%d: %v", itemID, seg, err)
		if answeredAway(w, err) {
			return
		}
		http.Error(w, "segment failed", http.StatusBadGateway)
		return
	}
	if short != "" {
		// Not kept here, nor by the client: the next request makes it anew.
		defer os.Remove(short)
		serveUnkept(w, short, "video/iso.segment")
		return
	}
	h.serveCached(w, r, cachePath, "video/iso.segment")
}

// serveUnkept serves the file at path as one no cache keeps.
func serveUnkept(w http.ResponseWriter, path, ctype string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "cache read", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}

// ensurePassthroughSegment makes plan segment seg, written by build, be at
// cachePath. One of which the source gave a hole, and one of which it gave
// less and that ends sooner than planned, is not kept: it is the source's (bad
// data, a cut file) or what a failed read left of it that nothing said of. Its
// file is returned, for the caller to serve and remove.
func (h *HLSHandler) ensurePassthroughSegment(ctx context.Context, itemID string, plan *passPlan, seg int, cachePath string,
	build func(context.Context, io.Writer) (madeCopy, error)) (short string, err error) {
	if statOK(cachePath) {
		return "", nil
	}
	mu := h.lockFor(fmt.Sprintf("copyseg/%s/%d", itemID, seg))
	mu.Lock()
	defer mu.Unlock()
	if statOK(cachePath) {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(cachePath), filepath.Base(cachePath)+".*.tmp")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
		if short == "" {
			// Kept, it has its own name by now.
			_ = os.Remove(f.Name())
		}
	}()
	t0 := time.Now()
	made, err := build(ctx, f)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	s := plan.Segments[seg]
	metrics.ObserveSegment("copy", time.Since(t0), s.DurSec)
	switch {
	case made.holed:
		log.Printf("passthrough seg %d %s: the source has a hole in it, served and not kept", seg, itemID)
		return f.Name(), nil
	case made.cut && made.end < s.StartSec+s.DurSec-lengthTolerance:
		log.Printf("passthrough seg %d %s: %.2f s of %.2f s, served and not kept", seg, itemID, made.end-s.StartSec, s.DurSec)
		return f.Name(), nil
	}
	return "", os.Rename(f.Name(), cachePath)
}
