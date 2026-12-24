package play

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"
)

// The stream copy of an original mp4ff cannot read (MPEG-TS and the like).
// ffmpeg copies a range around a segment into an MP4 of the source's own
// timestamps — ADTS AAC and Annex B video rewritten as MP4 has them — and the
// segment is cut out of that as the Go remux cuts it out of an MP4: from its
// keyframe to the next one's.

const (
	// cutPreroll is how long before a segment's keyframe the copy starts: a
	// seek in a file without an index lands near its mark, not on it.
	cutPreroll = 4.0
	// cutWidePreroll is the second try, when the keyframe was not reached.
	cutWidePreroll = 30.0
	// cutPostroll is how far past the next keyframe the copy goes on: it
	// holds that keyframe, and the sound interleaved behind it.
	cutPostroll = 2.0
	// keyframeSlack is how far a keyframe of a copy may be from its time in
	// the plan: less than a frame at 30 a second.
	keyframeSlack = 0.025
	// cutClock is where a copied range's timestamps put the source's start.
	// ffmpeg refuses an end at or below 0, and a transport stream whose clock
	// wraps soon after its start is read from below 0.
	cutClock = 1000
)

// copiedRange is a range of a source copied into an MP4: its index, and the
// movie header of the copy. close removes it.
type copiedRange struct {
	ix    *copyIndex
	moov  *mp4.MoovBox
	file  *os.File
	close func()
}

// copyRange copies the video and the first audio track of src from `from` to
// `to` (seconds from its start; to < 0: to its end) into an MP4 beside near.
func (h *HLSHandler) copyRange(ctx context.Context, src *source, from, to float64, near, label string) (*copiedRange, error) {
	if err := os.MkdirAll(filepath.Dir(near), 0o755); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(near), "passcut-")
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(dir)
		}
	}()
	out := filepath.Join(dir, "range.mp4")
	origin := float64(src.probe.StartTimeNs) / 1e9
	sec := func(s float64) string { return strconv.FormatFloat(s, 'f', 6, 64) }
	// -copyts keeps the timestamps, the source's moved to cutClock
	// (-itsoffset); the seek is a time of the source's own (-seek_timestamp),
	// the end one of the copy's.
	args := []string{"-nostdin", "-y", "-hide_banner", "-loglevel", "warning", "-copyts"}
	if from > 0 {
		args = append(args, "-seek_timestamp", "1", "-ss", sec(origin+from))
	}
	args = append(args, "-itsoffset", sec(cutClock-origin), "-i", src.file, "-map", "0:v:0", "-map", "0:a:0?", "-c", "copy")
	if videoFamily(src.probe.VideoCodec) == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}
	if to >= 0 {
		args = append(args, "-to", sec(cutClock+to))
	}
	args = append(args, "-movie_timescale", "90000", "-f", "mp4", out)
	if _, err := h.runFFmpeg(ctx, args, label+" "+filepath.Base(src.file)); err != nil {
		return nil, err
	}
	ix, moov, err := readCopyTracks(out, cutClock*int64(time.Second))
	if err != nil {
		return nil, fmt.Errorf("the copied range: %w", err)
	}
	f, err := os.Open(out)
	if err != nil {
		return nil, err
	}
	done = true
	return &copiedRange{ix: ix, moov: moov, file: f, close: func() {
		_ = f.Close()
		_ = os.RemoveAll(dir)
	}}, nil
}

// keyframeAt is the video sample of ix that is the keyframe presented at the
// time at, -1 when it holds none.
func keyframeAt(ix *copyIndex, at float64) int {
	times, samples := ix.video.keyframes()
	for i, t := range times {
		if math.Abs(t-at) <= keyframeSlack {
			return samples[i]
		}
	}
	return -1
}

// setMedia makes media the media time of the init's edit for t's samples,
// their presentation as it was.
func (t *copyTrack) setMedia(media int64) {
	t.base, t.media = t.base-t.media+media, media
}

// headMedia is the media time the init's edit needs for t so that its first
// sample, of the head of the source, does not decode before 0.
func (t *copyTrack) headMedia() int64 {
	return max(0, t.media-t.base-t.samples[0].dts)
}

// ensurePassthroughInit makes the init of the copy ffmpeg makes of src, whose
// plan is plan, be at initPath: the sample entries of the copy of its first
// segment's range, each track with the edit every segment is written for.
func (h *HLSHandler) ensurePassthroughInit(ctx context.Context, src *source, plan *passPlan, initPath string) error {
	if statOK(initPath) {
		return nil
	}
	mu := h.lockFor("copyinit/" + initPath)
	mu.Lock()
	defer mu.Unlock()
	if statOK(initPath) {
		return nil
	}
	to := -1.0
	if len(plan.Segments) > 1 {
		to = plan.Segments[0].DurSec + cutPostroll
	}
	head, err := h.copyRange(ctx, src, 0, to, initPath, "passthrough-init")
	if err != nil {
		return err
	}
	defer head.close()
	head.ix.video.setMedia(head.ix.video.headMedia())
	if a := head.ix.audio; a != nil {
		a.setMedia(a.headMedia())
	}
	vt, at := copyTraks(head.moov)
	// Of a track with no packet in the range ffmpeg writes no track at all.
	if len(src.probe.AudioTracks) > 0 && head.ix.audio == nil {
		return refuseCopy("the sound starts after the first segment")
	}
	init, err := copyInit(head.moov, vt, at, head.ix.video, head.ix.audio)
	if err != nil {
		return err
	}
	return writeFileAtomic(initPath, init)
}

// initMedia are the media times of the edits of the video and the audio track
// of the init at path.
func initMedia(path string) (video, audio int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	mf, err := mp4.DecodeFile(f)
	if err != nil {
		return 0, 0, err
	}
	if mf.Moov == nil {
		return 0, 0, errors.New("the init has no movie header")
	}
	vt, at := copyTraks(mf.Moov)
	if vt != nil {
		_, video = editOffsets(vt, 0)
	}
	if at != nil {
		_, audio = editOffsets(at, 0)
	}
	return video, audio, nil
}

// cutSegment writes to w plan segment seg of the copy of src with ffmpeg, its
// cache folder ns.
func (h *HLSHandler) cutSegment(ctx context.Context, src *source, plan *passPlan, seg int, ns string, w io.Writer) (madeCopy, error) {
	initPath := h.cachePath(src.key, ns, "init")
	if err := h.ensurePassthroughInit(ctx, src, plan, initPath); err != nil {
		return madeCopy{}, fmt.Errorf("init: %w", err)
	}
	videoMedia, audioMedia, err := initMedia(initPath)
	if err != nil {
		return madeCopy{}, fmt.Errorf("init: %w", err)
	}
	s := plan.Segments[seg]
	last := seg == len(plan.Segments)-1
	to := -1.0
	if !last {
		to = s.StartSec + s.DurSec + cutPostroll
	}
	for _, preroll := range []float64{cutPreroll, cutWidePreroll, math.Inf(1)} {
		from := 0.0
		if seg > 0 {
			from = max(0, s.StartSec-preroll)
		}
		made, err := func() (madeCopy, error) {
			r, err := h.copyRange(ctx, src, from, to, initPath, "passthrough seg "+strconv.Itoa(seg))
			if err != nil {
				return madeCopy{}, err
			}
			defer r.close()
			ix := r.ix
			v0, a0 := 0, 0
			if seg > 0 {
				if v0 = keyframeAt(ix, s.StartSec); v0 < 0 {
					return madeCopy{}, errNoKeyframe
				}
				a0 = ix.audioAt(ix.video.presentation(v0))
			}
			v1 := len(ix.video.samples)
			a1 := 0
			if ix.audio != nil {
				a1 = len(ix.audio.samples)
			}
			cut := false
			if !last {
				if k := keyframeAt(ix, s.StartSec+s.DurSec); k > v0 {
					v1, a1 = k, ix.audioAt(ix.video.presentation(k))
				} else {
					cut = true
				}
			}
			ix.video.setMedia(videoMedia)
			if ix.audio != nil {
				ix.audio.setMedia(audioMedia)
			}
			// Of H.264 a segment starts with an I picture: a recovery point of
			// a periodic intra refresh is none, and shows garbage from there.
			predicted := false
			if seg > 0 && videoFamily(src.probe.VideoCodec) == "h264" {
				intra, err := startsIntra(r.file, ix.video.samples[v0])
				if err != nil {
					return madeCopy{}, err
				}
				predicted = !intra
			}
			made, err := ix.fragment(r.file, w, seg, v0, v1, a0, a1)
			made.cut, made.predicted = made.cut || cut, predicted
			made.silent = len(src.probe.AudioTracks) > 0 && (ix.audio == nil || a1 <= a0)
			return made, err
		}()
		if !errors.Is(err, errNoKeyframe) || from == 0 {
			return made, err
		}
	}
	return madeCopy{}, errNoKeyframe
}

// errNoKeyframe is a copied range without the keyframe its segment starts at.
var errNoKeyframe = errors.New("the segment's keyframe is not in the copied range")

// startsIntra says whether the H.264 sample s of f, its NAL units behind their
// lengths as an MP4 has them, is an IDR or an I picture.
func startsIntra(f io.ReaderAt, s copySample) (bool, error) {
	data := make([]byte, min(int64(s.size), 16<<20))
	if _, err := f.ReadAt(data, s.offset); err != nil {
		return false, fmt.Errorf("the first picture: %w", err)
	}
	for len(data) > 4 {
		n := min(int(binary.BigEndian.Uint32(data)), len(data)-4)
		if n < 1 {
			return false, nil
		}
		nalu := data[4 : 4+n]
		switch avc.GetNaluType(nalu[0]) {
		case avc.NALU_IDR:
			return true, nil
		case avc.NALU_NON_IDR:
			slice, err := avc.GetSliceTypeFromNALU(nalu)
			return err == nil && (slice == avc.SLICE_I || slice == avc.SLICE_SI), nil
		}
		data = data[4+n:]
	}
	return false, nil
}

// tryCopy makes the init, the first two segments and the one before the last
// of the copy ffmpeg makes of src by plan, in its cache folder ns: a copy they
// cannot be made of is not offered, nor one whose sound stops before the last
// segment (soundThroughout). A segment of a damaged source is made and not
// kept, as ever.
func (h *HLSHandler) tryCopy(ctx context.Context, src *source, plan *passPlan, ns string) error {
	if err := h.ensurePassthroughInit(ctx, src, plan, h.cachePath(src.key, ns, "init")); err != nil {
		return fmt.Errorf("init: %w", err)
	}
	last := len(plan.Segments) - 1
	tried := []int{0, min(1, last), max(0, last-1)}
	slices.Sort(tried)
	for _, seg := range slices.Compact(tried) {
		short, err := h.ensurePassthroughSegment(ctx, src.key, plan, seg, h.cachePath(src.key, ns, strconv.Itoa(seg)),
			func(ctx context.Context, w io.Writer) (madeCopy, error) {
				made, err := h.cutSegment(ctx, src, plan, seg, ns, w)
				switch {
				case err != nil:
				case made.predicted:
					err = refuseCopy("segment %d starts with a picture that needs others", seg)
				case made.cut && !made.holed:
					err = refuseCopy("segment %d is not all in the range copied for it", seg)
				case made.silent && !made.holed && seg > 0 && seg < last:
					err = refuseCopy("segment %d has no sound", seg)
				}
				return made, err
			})
		if err != nil {
			return fmt.Errorf("segment %d: %w", seg, err)
		}
		if short != "" {
			_ = os.Remove(short)
		}
	}
	return nil
}
