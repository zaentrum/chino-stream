package play

import (
	"bytes"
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
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/metrics"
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

// loadOrBuildPlan returns the cached segment plan of src, building one on a
// miss. The plan is small (~few KB per movie) so we just JSON-encode it next
// to the segment cache.
func (h *HLSHandler) loadOrBuildPlan(ctx context.Context, src *source) (*passPlan, error) {
	return h.loadOrBuildPlanAt(ctx, src.key, src.file, src.probe.StartTimeNs, 0)
}

// loadOrBuildPlanAt is loadOrBuildPlan of the file src of the item itemID,
// which starts at originNs, reading an original without sample tables through
// at rate bytes/s for its keyframes, its ffprobe at the lowest CPU priority
// (0: as fast as it goes).
func (h *HLSHandler) loadOrBuildPlanAt(ctx context.Context, itemID, src string, originNs, rate int64) (*passPlan, error) {
	planPath := h.cachePath(itemID, "copy-"+copyPipelineVersion, "plan")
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
		if st, err := os.Stat(src); err == nil {
			if p, ok := readPersistedPlan(dir, src, st); ok && p.Failed == "" {
				if b, err := json.MarshalIndent(p.Plan, "", "  "); err == nil {
					_ = writeFileAtomic(planPath, b)
				}
				return p.Plan, nil
			}
		}
	}
	plan, err := buildPassPlan(ctx, h.FFprobeBin, src, rate, originNs)
	if err != nil {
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
	if err != nil {
		log.Printf("mp4ff keyframes %s: %v — falling back to ffprobe", filepath.Base(src), err)
		kf, err = probeKeyframes(ctx, ffprobeBin, src, rate)
		if err != nil {
			return nil, fmt.Errorf("probe keyframes: %w", err)
		}
		for i := range kf {
			kf[i] -= float64(originNs) / 1e9
		}
	}
	if len(kf) == 0 {
		return nil, fmt.Errorf("source has no detectable keyframes")
	}
	segs, _ := groupKeyframes(kf, durMs)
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
	video, err := copyTrackOf(mf, vt, 1, originNs)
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
	cmd.Stderr = said
	out, err := cmd.Output()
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

// probeKeyframes lists the PTS of every keyframe in the primary video
// stream. `-skip_frame nokey` skips non-keyframe decode entirely so
// this scales O(keyframes) rather than O(frames) — a 2 h movie with
// 4 s GOP takes ~1 s on a fast disk.
//
// Field name note: ffmpeg ≤ 5.x exposed `pkt_pts_time`; ffmpeg 6.0
// renamed it to `pts_time` and dropped the alias. The current
// chino-stream image runs ffmpeg 7, so we use the modern name. CSV
// output may include a trailing comma on the first row when ffprobe
// attaches side-data fields, so we split on comma and parse the first
// token rather than the raw line.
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
func probeKeyframes(ctx context.Context, ffprobeBin, src string, rate int64) ([]float64, error) {
	kf, err := runKeyframes(ctx, ffprobeBin, src, rate, true)
	if rate > 0 || storageError(err) || err == nil && len(kf) > 0 {
		return kf, err
	}
	return runKeyframes(ctx, ffprobeBin, src, rate, false)
}

// runKeyframes is one ffprobe run of probeKeyframes, the file fed to it
// (piped) or named to it.
func runKeyframes(ctx context.Context, ffprobeBin, src string, rate int64, piped bool) ([]float64, error) {
	input := src
	var stdin io.Reader
	if piped {
		f, err := openSource(src)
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
		"-skip_frame", "nokey",
		"-show_entries", "frame=pts_time",
		"-of", "csv=p=0",
		input,
	)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	said := &toolMessages{}
	cmd.Stdout, cmd.Stderr = &stdout, io.MultiWriter(said, &stderr)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if rate > 0 {
		lowestPriority(cmd.Process.Pid)
	}
	// A failed read of the file fed to it is Wait's error when ffprobe
	// itself ended well; one ffprobe says it had is that failure, however
	// it ended.
	err := cmd.Wait()
	if serr := said.err(); serr != nil {
		return nil, serr
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := stdout.Bytes()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	kf := make([]float64, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || l == "N/A" {
			continue
		}
		if i := strings.IndexByte(l, ','); i >= 0 {
			l = l[:i]
		}
		v, err := strconv.ParseFloat(l, 64)
		if err == nil {
			kf = append(kf, v)
		}
	}
	return kf, nil
}

// copySource is the original the stream-copy request r reads: /copy/ needs
// the original's own bytes, so a package is never stream-copied (the master
// never points a client there for one) and answers 404.
func (h *HLSHandler) copySource(w http.ResponseWriter, r *http.Request) *source {
	src, err := h.requestSource(r)
	if err != nil {
		sourceError(w, err)
		return nil
	}
	if src.fromPackage() {
		http.Error(w, "stream copy needs the original", http.StatusNotFound)
		return nil
	}
	// The copy is the original's own picture: none over the limit.
	if !capsOf(r).fits(src.probe.Width, src.probe.Height) {
		refuseTaller(w)
		return nil
	}
	return src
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
	if pinned || transientCopyError(err) {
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
	src := h.copySource(w, r)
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
	src := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	initPath := h.cachePath(itemID, "copy-"+copyPipelineVersion, "init")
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

// madeCopy is a copy segment as it was made: its bytes, the time its last
// frame ends at, and whether the source gave less than the segment holds (bad
// data, a cut file).
type madeCopy struct {
	body []byte
	end  float64
	cut  bool
}

// PassthroughSegment serves segment N from the plan, made unless it is in the
// cache.
func (h *HLSHandler) PassthroughSegment(w http.ResponseWriter, r *http.Request) {
	seg, err := strconv.Atoi(chi.URLParam(r, "seg"))
	if err != nil || seg < 0 {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	src := h.copySource(w, r)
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
		http.Error(w, "plan failed", http.StatusBadGateway)
		return
	}
	if seg >= len(plan.Segments) {
		http.Error(w, "segment past end", http.StatusNotFound)
		return
	}
	cachePath := h.cachePath(itemID, "copy-"+copyPipelineVersion, strconv.Itoa(seg))
	short, err := h.ensurePassthroughSegment(r.Context(), itemID, plan, seg, cachePath, func(ctx context.Context) (madeCopy, error) {
		if ix != nil {
			made, err := ix.made(seg)
			countRemux("copy-segment", err)
			return made, err
		}
		return h.cutSegment(ctx, src, plan, seg)
	})
	if err != nil {
		log.Printf("passthrough seg %s/%d: %v", itemID, seg, err)
		http.Error(w, "segment failed", http.StatusBadGateway)
		return
	}
	if short != nil {
		// Not kept here, nor by the client: the next request makes it anew.
		w.Header().Set("Content-Type", "video/iso.segment")
		w.Header().Set("Content-Length", strconv.Itoa(len(short)))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(short)
		return
	}
	h.serveCached(w, r, cachePath, "video/iso.segment")
}

// ensurePassthroughSegment makes plan segment seg, made by build, be at
// cachePath. One that is not the plan's last, of which the source gave less,
// and that ends sooner than planned is returned instead, and not kept: it is
// the source's (bad data, a cut file) or what a failed read left of it that
// nothing said of.
func (h *HLSHandler) ensurePassthroughSegment(ctx context.Context, itemID string, plan *passPlan, seg int, cachePath string,
	build func(context.Context) (madeCopy, error)) (short []byte, err error) {
	if statOK(cachePath) {
		return nil, nil
	}
	mu := h.lockFor(fmt.Sprintf("copyseg/%s/%d", itemID, seg))
	mu.Lock()
	defer mu.Unlock()
	if statOK(cachePath) {
		return nil, nil
	}
	t0 := time.Now()
	made, err := build(ctx)
	if err != nil {
		return nil, err
	}
	s := plan.Segments[seg]
	metrics.ObserveSegment("copy", time.Since(t0), s.DurSec)
	if seg < len(plan.Segments)-1 && made.cut && made.end < s.StartSec+s.DurSec-lengthTolerance {
		log.Printf("passthrough seg %d %s: %.2f s of %.2f s, served and not kept", seg, itemID, made.end-s.StartSec, s.DurSec)
		return made.body, nil
	}
	return nil, writeFileAtomic(cachePath, made.body)
}
