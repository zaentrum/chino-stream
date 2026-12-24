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

// Stream-copy passthrough for legacy on-demand items whose codecs are
// already browser-compatible. ffmpeg still runs, but with `-c copy` —
// no re-encode, just container repackaging into CMAF segments. CPU
// cost drops by ~95 % vs the libx264 transcode rung, and the bytes
// the browser decodes are the source bytes verbatim.
//
// Segment boundaries align with source IDRs: a one-time `ffprobe
// -skip_frame nokey` enumerates keyframe positions and we group them
// into ≥ passTargetSec chunks. Plan + segments are cached on disk just
// like the transcode pipeline, so warm hits are pure file IO.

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

// loadOrBuildPlan returns the cached segment plan for itemID, building
// one via ffprobe on a miss. The plan is small (~few KB per movie) so
// we just JSON-encode it next to the segment cache.
func (h *HLSHandler) loadOrBuildPlan(ctx context.Context, itemID, src string) (*passPlan, error) {
	return h.loadOrBuildPlanAt(ctx, itemID, src, 0)
}

// loadOrBuildPlanAt is loadOrBuildPlan reading an original without sample
// tables through at rate bytes/s for its keyframes, its ffprobe at the
// lowest CPU priority (0: as fast as it goes).
func (h *HLSHandler) loadOrBuildPlanAt(ctx context.Context, itemID, src string, rate int64) (*passPlan, error) {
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
	plan, err := buildPassPlan(ctx, h.FFprobeBin, src, rate)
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

// buildPassPlan enumerates the video keyframes in src and groups them
// into segments of ≥ passTargetSec. The final segment runs to EOF.
//
// Keyframe extraction prefers the in-memory mp4ff path which reads the
// MP4 stss + stts boxes directly (~100 ms for a 4 GB remux). ffprobe
// fallback exists for non-MP4 containers but the on-demand /copy/ path
// is only viable when ffmpeg can stream-copy from the source, so in
// practice nearly everything that lands here is .mp4 / .m4v / .mov.
func buildPassPlan(ctx context.Context, ffprobeBin, src string, rate int64) (*passPlan, error) {
	durMs, err := probeDurationMs(ctx, ffprobeBin, src)
	if err != nil {
		return nil, fmt.Errorf("probe duration: %w", err)
	}
	kf, err := keyframesViaMp4ff(src)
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
	}
	if len(kf) == 0 {
		return nil, fmt.Errorf("source has no detectable keyframes")
	}
	segs, _ := groupKeyframes(kf, durMs)
	return &passPlan{DurationMs: durMs, Segments: segs}, nil
}

// groupKeyframes groups the keyframe times kf (seconds, ascending, at least
// one) into the plan's segments: each from a keyframe to the first one at
// least passTargetSec after it, the last to the end of a source of durMs.
// starts holds each segment's keyframe, an index of kf. The Go remux of the
// stream copy groups its keyframes alike (remuxcopy.go).
func groupKeyframes(kf []float64, durMs int64) (segs []passSegment, starts []int) {
	durSec := float64(durMs) / 1000.0
	segs = make([]passSegment, 0, len(kf)/2+1)
	lastStart, lastIdx := kf[0], 0
	for i := 1; i < len(kf); i++ {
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
	return segs, starts
}

// keyframesViaMp4ff reads keyframe timestamps from the MP4 sample
// tables directly: stss lists the 1-based sample numbers that are
// keyframes, stts gives a run-length-encoded sample-to-duration table,
// mdhd carries the track timescale. DecModeLazyMdat tells mp4ff to
// skip reading the mdat payload (which is the entire video bitstream —
// gigabytes), so this finishes in O(moov size) instead of O(file size).
// On a 4 GB HEVC remux this runs in ~100 ms vs ~20 s for the ffprobe
// -show_packets path.
func keyframesViaMp4ff(src string) ([]float64, error) {
	f, err := openSource(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	mf, err := mp4.DecodeFile(f, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return nil, fmt.Errorf("mp4 decode: %w", err)
	}
	if mf.Moov == nil {
		return nil, errors.New("no moov")
	}
	for _, trak := range mf.Moov.Traks {
		if trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		if trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
			continue
		}
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Stss == nil {
			return nil, errors.New("video track has no stss (every frame would be a sync sample — fragmented MP4?)")
		}
		if stbl.Stts == nil || trak.Mdia.Mdhd == nil {
			return nil, errors.New("missing stts/mdhd")
		}
		ts := float64(trak.Mdia.Mdhd.Timescale)
		if ts == 0 {
			return nil, errors.New("zero timescale")
		}
		// Build cumulative time table: sampleStart[i] = total ticks
		// up to and including the start of sample i (0-based).
		// stts SampleCount[k] consecutive samples share SampleDelta[k].
		var totalSamples uint32
		for _, c := range stbl.Stts.SampleCount {
			totalSamples += c
		}
		sampleStart := make([]uint64, totalSamples)
		var cum uint64
		idx := uint32(0)
		for k := 0; k < len(stbl.Stts.SampleCount); k++ {
			count := stbl.Stts.SampleCount[k]
			delta := uint64(stbl.Stts.SampleTimeDelta[k])
			for i := uint32(0); i < count; i++ {
				sampleStart[idx] = cum
				cum += delta
				idx++
			}
		}
		out := make([]float64, 0, len(stbl.Stss.SampleNumber))
		for _, sn := range stbl.Stss.SampleNumber {
			si := int(sn) - 1 // stss is 1-based
			if si < 0 || si >= len(sampleStart) {
				continue
			}
			out = append(out, float64(sampleStart[si])/ts)
		}
		if len(out) == 0 {
			return nil, errors.New("stss empty")
		}
		return out, nil
	}
	return nil, errors.New("no video track")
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

// PassthroughPlaylist serves the single-rendition media playlist for a
// stream-copy passthrough. EXTINF durations come from the source's
// actual IDR spacing because -c copy can't re-time samples.
func (h *HLSHandler) PassthroughPlaylist(w http.ResponseWriter, r *http.Request) {
	src := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	var plan *passPlan
	var err error
	if h.pinned(r) {
		// The Go remux's plan: the same keyframes, grouped alike.
		var ix *copyIndex
		if ix, err = loadCopyIndex(src.file, src.probe.DurationMs); err == nil {
			plan = ix.plan
		}
	} else {
		plan, err = h.loadOrBuildPlan(r.Context(), itemID, src.file)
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

// PassthroughInit serves the CMAF init segment for the copy rendition.
// Produced once by a tiny ffmpeg run (-t 0.05 -c copy) that emits a
// valid init.mp4 with codec configs derived from the source's avcC /
// esds boxes.
func (h *HLSHandler) PassthroughInit(w http.ResponseWriter, r *http.Request) {
	src := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID := src.key
	if h.pinned(r) {
		initPath, err := h.liveCopyInit(r.Context(), src)
		if err != nil {
			log.Printf("passthrough init %s (live): %v", itemID, err)
			http.Error(w, "init failed", http.StatusBadGateway)
			return
		}
		h.serveCached(w, r, initPath, "video/mp4")
		return
	}
	initPath := h.cachePath(itemID, "copy-"+copyPipelineVersion, "init")
	if err := h.ensurePassthroughInit(r.Context(), src.file, initPath); err != nil {
		log.Printf("passthrough init %s: %v", itemID, err)
		http.Error(w, "init failed", http.StatusBadGateway)
		return
	}
	h.serveCached(w, r, initPath, "video/mp4")
}

// liveCopyInit makes the init of the Go remux of the stream copy of src be in
// the cache ("copy-lw1"), and returns its path.
func (h *HLSHandler) liveCopyInit(ctx context.Context, src *source) (string, error) {
	path := h.cachePath(src.key, "copy"+liveSuffix, "init")
	err := h.ensureCached(ctx, path, func(w io.Writer) error {
		ix, err := loadCopyIndex(src.file, src.probe.DurationMs)
		if err != nil {
			return err
		}
		_, err = w.Write(ix.init)
		return err
	})
	countRemux("copy-init", err)
	return path, err
}

// liveCopySegment makes plan segment seg of the Go remux of the stream copy of
// src be in the cache, and returns its path.
func (h *HLSHandler) liveCopySegment(ctx context.Context, src *source, ix *copyIndex, seg int) (string, error) {
	path := h.cachePath(src.key, "copy"+liveSuffix, strconv.Itoa(seg))
	err := h.ensureCached(ctx, path, func(w io.Writer) error {
		t0 := time.Now()
		b, err := ix.segment(seg)
		if err != nil {
			return err
		}
		if seg < len(ix.plan.Segments) {
			metrics.ObserveSegment("copy", time.Since(t0), ix.plan.Segments[seg].DurSec)
		}
		_, err = w.Write(b)
		return err
	})
	countRemux("copy-segment", err)
	return path, err
}

func (h *HLSHandler) ensurePassthroughInit(ctx context.Context, src, initPath string) error {
	if statOK(initPath) {
		return nil
	}
	mu := h.lockFor("copyinit/" + initPath)
	mu.Lock()
	defer mu.Unlock()
	if statOK(initPath) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(initPath), 0o755); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(initPath), "passinit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	// True passthrough: -c copy on both tracks. The caller (Master)
	// only routes here when the dispatch decided the audio is also
	// browser-OK at the client's reported channel count; multichannel
	// AAC and AC-3/EAC-3/DTS sources are remux, which takes the window
	// transcoder instead (video re-encoded too, see Master).
	args := []string{
		"-y", "-hide_banner", "-loglevel", "warning",
		"-ss", "0",
		"-i", src,
		"-t", "0.05",
		"-map", "0:v:0", "-map", "0:a:0",
		"-c", "copy",
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_time", "6",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(tmpDir, "seg_%d.m4s"),
		filepath.Join(tmpDir, "playlist.m3u8"),
	}
	if _, err := h.runFFmpeg(ctx, args, "passthrough-init "+filepath.Base(src)); err != nil {
		return err
	}
	produced := filepath.Join(tmpDir, "init.mp4")
	if !statOK(produced) {
		return fmt.Errorf("ffmpeg produced no init.mp4 for %s", src)
	}
	return os.Rename(produced, initPath)
}

// PassthroughSegment serves segment N from the plan. Cache miss runs
// one ffmpeg with -ss/-t/-c copy targeting that segment's exact
// keyframe range — no encoding work, just demuxing + repackaging.
func (h *HLSHandler) PassthroughSegment(w http.ResponseWriter, r *http.Request) {
	itemID := chi.URLParam(r, "itemId")
	segStr := chi.URLParam(r, "seg")
	seg, err := strconv.Atoi(segStr)
	if err != nil || seg < 0 {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	src := h.copySource(w, r)
	if src == nil {
		return
	}
	itemID = src.key
	if h.pinned(r) {
		ix, err := loadCopyIndex(src.file, src.probe.DurationMs)
		if err != nil {
			log.Printf("passthrough plan %s (live): %v", itemID, err)
			http.Error(w, "plan failed", http.StatusBadGateway)
			return
		}
		if seg >= len(ix.plan.Segments) {
			http.Error(w, "segment past end", http.StatusNotFound)
			return
		}
		path, err := h.liveCopySegment(r.Context(), src, ix, seg)
		if err != nil {
			log.Printf("passthrough seg %s/%d (live): %v", itemID, seg, err)
			http.Error(w, "segment failed", http.StatusBadGateway)
			return
		}
		h.serveCached(w, r, path, "video/iso.segment")
		return
	}
	plan, err := h.loadOrBuildPlan(r.Context(), itemID, src.file)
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
	short, err := h.ensurePassthroughSegment(r.Context(), itemID, src.file, plan, seg, cachePath)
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
	if h.Live.shadowing() {
		h.shadowCopy(src, seg)
	}
}

// ensurePassthroughSegment makes plan segment seg be at cachePath. One that
// is not the plan's last and comes out shorter than planned is returned
// instead, and not kept: it is the source's (bad data, a cut file) or what a
// failed read left of it that ffmpeg said nothing of.
func (h *HLSHandler) ensurePassthroughSegment(ctx context.Context, itemID, src string, plan *passPlan, seg int,
	cachePath string) (short []byte, err error) {
	if statOK(cachePath) {
		return nil, nil
	}
	mu := h.lockFor(fmt.Sprintf("copyseg/%s/%d", itemID, seg))
	mu.Lock()
	defer mu.Unlock()
	if statOK(cachePath) {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(cachePath), fmt.Sprintf("passseg%d-", seg))
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	s := plan.Segments[seg]
	// -copyts preserves source PTS in the muxer output, so the
	// segment's tfdt carries the absolute source-time start instead
	// of resetting to 0. hls.js uses tfdt to anchor samples on the
	// timeline, so any imprecision in EXTINF (which inevitably drifts
	// with -c copy because the muxer can't trim mid-frame) doesn't
	// translate into visible boundary glitches.
	//
	// %.6f precision on -ss / -t: my keyframe timestamps come from
	// the source's stts box (rational ticks / timescale), so 3-decimal
	// rounding could land us ~1/2 ms off a keyframe edge and the
	// fast-seek would skip an entire GOP — the user's "cuts frames"
	// symptom.
	// True stream-copy on both tracks. Master only dispatches here
	// when the client's caps allow the source audio as-is (codec OK
	// AND ≤2ch OR aacmc opt-in). Sources that don't fit are remux and
	// go through the window transcoder, which re-encodes the video as
	// well as the audio (see the note in Master).
	args := []string{
		"-y", "-hide_banner", "-loglevel", "warning",
		"-copyts",
		"-ss", fmt.Sprintf("%.6f", s.StartSec),
		"-i", src,
		"-t", fmt.Sprintf("%.6f", s.DurSec),
		"-map", "0:v:0", "-map", "0:a:0",
		"-c", "copy",
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_time", fmt.Sprintf("%.6f", s.DurSec+10.0),
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(tmpDir, "seg_%d.m4s"),
		filepath.Join(tmpDir, "playlist.m3u8"),
	}
	t0 := time.Now()
	if _, err := h.runFFmpeg(ctx, args, fmt.Sprintf("passthrough seg %d %s", seg, filepath.Base(src))); err != nil {
		return nil, err
	}
	produced := filepath.Join(tmpDir, "seg_0.m4s")
	if !statOK(produced) {
		return nil, fmt.Errorf("ffmpeg produced no segment for seg %d", seg)
	}
	metrics.ObserveSegment("copy", time.Since(t0), s.DurSec)
	if seg < len(plan.Segments)-1 {
		init, err := os.ReadFile(filepath.Join(tmpDir, "init.mp4"))
		if err != nil {
			return nil, err
		}
		body, err := os.ReadFile(produced)
		if err != nil {
			return nil, err
		}
		if got := segmentSeconds(init, body); got < s.DurSec-lengthTolerance {
			log.Printf("passthrough seg %d %s: %.2f s of %.2f s, served and not kept", seg, filepath.Base(src), got, s.DurSec)
			return body, nil
		}
	}
	return nil, os.Rename(produced, cachePath)
}
