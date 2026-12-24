package play

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// The muxed stream copy (copy/) is offered only where it plays, and what is
// offered of an original is that original's. Needs the ffmpeg and ffprobe on
// $PATH; the clips are small.

// ffmpegClip makes name of ffmpeg's arguments in a fresh media root.
func ffmpegClip(t *testing.T, ffmpeg, name string, args ...string) (root, file string) {
	t.Helper()
	root = t.TempDir()
	file = filepath.Join(root, name)
	makeClip(t, ffmpeg, file, args...)
	return root, file
}

func makeClip(t *testing.T, ffmpeg, file string, args ...string) {
	t.Helper()
	run(t, ffmpeg, append(append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, args...), "-y", file)...)
}

// testPicture and testTone are inputs of seconds of picture and of sound.
func testPicture(seconds, rate int) []string {
	return []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=" + itoa(rate) + ":duration=" + itoa(seconds)}
}

func testTone(seconds int) []string {
	return []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + itoa(seconds)}
}

var x264Clip = []string{"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "veryfast", "-bf", "2", "-sc_threshold", "0",
	"-g", "48", "-keyint_min", "48", "-c:a", "aac", "-ac", "2"}

// plainClip is 14 s of H.264 and AAC in the container of name.
func plainClip(t *testing.T, ffmpeg, name string) (root, file string) {
	t.Helper()
	return ffmpegClip(t, ffmpeg, name, slices.Concat(testPicture(14, 24), testTone(14), x264Clip)...)
}

func needEncoders(t *testing.T, ffmpeg string, names ...string) {
	t.Helper()
	enc := allEncoders(t, ffmpeg)
	for _, n := range names {
		if !enc[n] {
			t.Skip("this ffmpeg has no " + n)
		}
	}
}

// settlePlans waits for the plan a master asked for.
func settlePlans(t *testing.T, h *HLSHandler) {
	t.Helper()
	waitProductions(t, h)
	h.copyWork.Wait()
	h.streamIndexes.jobs.Wait()
}

// copyOffered asks for a master twice, the plan the first asked for made
// between them, and returns the URI of the copy the second offers ("" none).
func copyOffered(t *testing.T, h *HLSHandler) string {
	t.Helper()
	// A warm the master starts must not outlive the test's folders.
	inPlaceWarms(t)
	const master = "/api/play/i1/master.m3u8?caps=avc,hvc,aac"
	get(h, master)
	settlePlans(t, h)
	w := get(h, master)
	settlePlans(t, h)
	if w.Code != 200 {
		t.Fatalf("master: %d %q", w.Code, w.Body)
	}
	_, variants := copyMaster(w.Body.String())
	for _, v := range variants {
		if strings.HasPrefix(v["uri"], "copy/") {
			return v["uri"]
		}
	}
	if !strings.Contains(w.Body.String(), "\nhigh/index.m3u8") {
		t.Errorf("neither the copy nor the ladder:\n%s", w.Body)
	}
	return ""
}

// editMoov rewrites by edit the movie header of the MP4 at file, which ffmpeg
// put behind its media.
func editMoov(t *testing.T, file string, edit func(*mp4.MoovBox)) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(b, []byte("moov")) - 4
	box, err := mp4.DecodeBox(uint64(i), bytes.NewReader(b[i:]))
	if err != nil {
		t.Fatal(err)
	}
	moov, ok := box.(*mp4.MoovBox)
	if !ok || int(moov.Size()) != len(b)-i {
		t.Fatal("the movie header is not the file's last box")
	}
	edit(moov)
	var w bytes.Buffer
	if err := moov.Encode(&w); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, append(b[:i:i], w.Bytes()...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A stream copy that would not play is not offered, and its routes fail: the
// title takes the ladder.
func TestACopyThatWouldNotPlayIsNotOffered(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	refresh := slices.Concat(testPicture(14, 24), testTone(14), x264Clip, []string{"-x264-params", "intra-refresh=1:keyint=48"})
	oneKeyframe := slices.Concat(testPicture(70, 1), testTone(70), x264Clip, []string{"-g", "1000", "-keyint_min", "1000"})
	lateSound := slices.Concat(testPicture(18, 24), []string{"-itsoffset", "10"}, testTone(8), x264Clip)
	// Segments of 6 s: two of them, one not the last, have no sound.
	earlyEnd := slices.Concat(testPicture(24, 24), testTone(10), x264Clip)
	made := func(name string, args []string) func(t *testing.T) (string, string) {
		return func(t *testing.T) (string, string) { return ffmpegClip(t, ffmpeg, name, args...) }
	}
	patched := func(edit func(*mp4.MoovBox)) func(t *testing.T) (string, string) {
		return func(t *testing.T) (string, string) {
			root, file := plainClip(t, ffmpeg, "a.mp4")
			editMoov(t, file, edit)
			return root, file
		}
	}
	for name, clip := range map[string]func(t *testing.T) (root, file string){
		// Cut off its start by stream copy, keyframes every 2 s and every 10 s.
		"edit a frame inside a GOP":      cutStart(t, ffmpeg, "0.042"),
		"edit 1 s before a keyframe":     cutStart(t, ffmpeg, "3"),
		"edit 7 s before a keyframe":     cutStart(t, ffmpeg, "3", "-g", "240", "-keyint_min", "240"),
		"periodic intra refresh, mp4":    made("a.mp4", refresh),
		"periodic intra refresh, ts":     made("a.ts", refresh),
		"periodic intra refresh, mkv":    made("a.mkv", refresh),
		"one keyframe in 70 s, mp4":      made("a.mp4", oneKeyframe),
		"one keyframe in 70 s, ts":       made("a.ts", oneKeyframe),
		"sound 10 s late, ts":            made("a.ts", lateSound),
		"sound 10 s late, mkv":           made("a.mkv", lateSound),
		"sound that stops early, mp4":    made("a.mp4", earlyEnd),
		"sound that stops early, ts":     made("a.ts", earlyEnd),
		"a sound track without stsd":     patched(dropSampleDescriptions),
		"ten million samples claimed":    patched(claimSamples),
		"a second sample description":    patched(useSecondDescription),
		"a second edit of media":         patched(editTwice),
		"an edit that changes the speed": patched(editAtHalfSpeed),
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := clip(t)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			// An MP4 is refused from its index, at once: ffmpeg is not set to
			// planning a copy of it.
			if probe := mustProbe(t, ffprobe, file); isoBMFF(probe.Container) {
				src, caps := &source{key: "i1", file: file, probe: probe}, ParseCaps("avc,hvc,aac")
				if planStreams(probe, caps).muxed {
					if p := h.planOnTheFly(t.Context(), src, caps, ""); p.mode != "transcode" || p.fallback != "plan" {
						t.Errorf("planned as %s, fallback %q", p.mode, p.fallback)
					}
				}
			}
			// No master names copy/ of a Matroska original: its routes answer.
			if !strings.HasSuffix(file, ".mkv") {
				if uri := copyOffered(t, h); uri != "" {
					t.Errorf("the master offers %s", uri)
				}
			}
			if w := get(h, "/api/play/i1/copy/index.m3u8"); w.Code != http.StatusBadGateway {
				t.Errorf("the copy's playlist: %d %q", w.Code, w.Body)
			}
			// Refused, not failed: it is not tried again before the file changes.
			// Of a TS whose sound starts late ffmpeg cannot write the header at
			// all: that is a failure.
			if name == "sound 10 s late, ts" {
				return
			}
			src := &source{key: "i1", file: file, probe: mustProbe(t, ffprobe, file)}
			var err error
			if isoBMFF(src.probe.Container) {
				_, err = loadCopyIndex(file, src.probe.DurationMs, src.probe.StartTimeNs)
			} else {
				_, err = h.loadOrBuildPlan(t.Context(), src)
			}
			if !errors.Is(err, errCopyRefused) {
				t.Errorf("not a refusal: %v", err)
			}
		})
	}
	// The same clips without the fault are offered; so are sound that stops
	// within the last segment, and in an MP4 sound that starts late.
	healthy := map[string]func(t *testing.T) (root, file string){
		"a.mp4":                      func(t *testing.T) (string, string) { return plainClip(t, ffmpeg, "a.mp4") },
		"a.ts":                       func(t *testing.T) (string, string) { return plainClip(t, ffmpeg, "a.ts") },
		"sound that stops late, mp4": made("a.mp4", slices.Concat(testPicture(24, 24), testTone(20), x264Clip)),
		"sound that stops late, ts":  made("a.ts", slices.Concat(testPicture(24, 24), testTone(20), x264Clip)),
		"sound 10 s late, mp4":       made("a.mp4", lateSound),
		"cut at a keyframe, mp4":     cutStart(t, ffmpeg, "4"),
	}
	for name, clip := range healthy {
		t.Run("offered: "+name, func(t *testing.T) {
			captureLog(t)
			root, file := clip(t)
			if uri := copyOffered(t, copyHandler(t, root, file, ffmpeg, ffprobe)); uri == "" {
				t.Error("no copy offered")
			}
		})
	}
}

// cutStart makes a plain MP4, args added to its encoding, with its start cut
// off at ss by stream copy: an edit list.
func cutStart(t *testing.T, ffmpeg, ss string, args ...string) func(t *testing.T) (root, file string) {
	return func(t *testing.T) (string, string) {
		root, whole := ffmpegClip(t, ffmpeg, "whole.mp4", slices.Concat(testPicture(14, 24), testTone(14), x264Clip, args)...)
		file := filepath.Join(root, "a.mp4")
		makeClip(t, ffmpeg, file, "-ss", ss, "-i", whole, "-map", "0", "-c", "copy")
		return root, file
	}
}

// The edit that only takes the delay of B pictures off the start, as ffmpeg and
// an ordinary WEB-DL MP4 have it, is no start inside a group of pictures: the
// copy is offered.
func TestTheEditOfBPicturesIsOffered(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	for name, bframes := range map[string][]string{"2 B pictures": {"-bf", "2"}, "3 B pictures, a pyramid": {"-bf", "3", "-b-pyramid", "normal"}} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := ffmpegClip(t, ffmpeg, "a.mp4", slices.Concat(testPicture(14, 24), testTone(14), x264Clip, bframes)...)
			mf, err := mp4.ReadMP4File(file)
			if err != nil {
				t.Fatal(err)
			}
			vt, _ := copyTraks(mf.Moov)
			if _, media := editOffsets(vt, mf.Moov.Mvhd.Timescale); media <= 0 {
				t.Fatalf("this ffmpeg writes no edit for its B pictures: %d", media)
			}
			if copyOffered(t, copyHandler(t, root, file, ffmpeg, ffprobe)) == "" {
				t.Error("no copy offered")
			}
		})
	}
}

func dropSampleDescriptions(moov *mp4.MoovBox) {
	stbl := moov.Traks[1].Mdia.Minf.Stbl
	stbl.Children = slices.DeleteFunc(stbl.Children, func(c mp4.Box) bool { return c.Type() == "stsd" })
	stbl.Stsd = nil
}

func claimSamples(moov *mp4.MoovBox) {
	stsz := moov.Traks[0].Mdia.Minf.Stbl.Stsz
	stsz.SampleUniformSize, stsz.SampleNumber, stsz.SampleSize = 1, 10_000_000, nil
}

func useSecondDescription(moov *mp4.MoovBox) {
	moov.Traks[1].Mdia.Minf.Stbl.Stsc.SetSingleSampleDescriptionID(2)
}

func editTwice(moov *mp4.MoovBox) {
	elst := moov.Traks[0].Edts.Elst[0]
	elst.Entries = append(elst.Entries, elst.Entries[len(elst.Entries)-1])
}

func editAtHalfSpeed(moov *mp4.MoovBox) {
	elst := moov.Traks[0].Edts.Elst[0]
	elst.Entries[len(elst.Entries)-1].MediaRateInteger = 0
	elst.Entries[len(elst.Entries)-1].MediaRateFraction = 1 << 14
}

// A sample table is held against the bytes that are there before anything is
// made room for.
func TestAClaimedSampleCountCostsNoMemory(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	_, file := plainClip(t, ffmpeg, "a.mp4")
	editMoov(t, file, claimSamples)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := loadCopyIndex(file, 14_000, 0)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, errCopyRefused) {
		t.Errorf("error: %v", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 32<<20 {
		t.Errorf("%d MB allocated", got>>20)
	}
}

// A segment is written as it is read: here one of 64 MB, of a sparse file.
func TestASegmentIsNotHeldInMemory(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	video := &copyTrack{id: 1, timescale: 1}
	for i := range 64 {
		video.samples = append(video.samples, copySample{offset: int64(i) << 20, size: 1 << 20, dts: int64(i), dur: 1, sync: true})
	}
	ix := &copyIndex{video: video, size: 64 << 20}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = ix.fragment(f, io.Discard, 0, 0, len(video.samples), 0, 0)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 8<<20 {
		t.Errorf("%d MB allocated", got>>20)
	}
}

// Only the sample entries a browser takes in an init are copied.
func TestTheSampleEntriesTheCopyTakes(t *testing.T) {
	trak := func(entry mp4.Box) *mp4.TrakBox {
		return &mp4.TrakBox{Mdia: &mp4.MdiaBox{Minf: &mp4.MinfBox{Stbl: &mp4.StblBox{
			Stsd: &mp4.StsdBox{Children: []mp4.Box{entry}}}}}}
	}
	sound := func(name string) *mp4.TrakBox { return trak(mp4.NewAudioSampleEntryBox(name)) }
	picture := trak(mp4.NewVisualSampleEntryBox("avc1"))
	for _, name := range []string{"mp4a", "ac-3", "ec-3", "Opus", "fLaC"} {
		if err := playableEntries(picture, sound(name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"alac", ".mp3", "lpcm", "enca"} {
		if err := playableEntries(picture, sound(name)); !errors.Is(err, errCopyRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := playableEntries(trak(mp4.NewVisualSampleEntryBox("encv")), sound("mp4a")); !errors.Is(err, errCopyRefused) {
		t.Errorf("encrypted video: %v", err)
	}
}

// A plan is refused whose segments are too large to be one, by the sizes of an
// index or of a packet listing, whose keyframes it takes in the order they are
// presented.
func TestAPlanOfOversizedSegmentsIsRefused(t *testing.T) {
	track := func(sizes ...uint32) *copyTrack {
		tr := &copyTrack{timescale: 1}
		for i, s := range sizes {
			tr.samples = append(tr.samples, copySample{size: s, dts: int64(6 * i), dur: 6, sync: true})
		}
		return tr
	}
	for _, c := range []struct {
		name         string
		video, audio *copyTrack
		refused      bool
	}{
		{"small", track(1<<20, 1<<20), track(10, 10), false},
		{"the picture", track(1<<20, 257<<20), track(10, 10), true},
		{"picture and sound together", track(200<<20, 1), track(100<<20, 1), true},
	} {
		ix := &copyIndex{video: c.video, audio: c.audio, segStart: []int{0, 1},
			plan: &passPlan{Segments: []passSegment{{0, 6}, {6, 6}}}}
		if err := ix.boundedSegments(); errors.Is(err, errCopyRefused) != c.refused {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	_, file := mediaFile(t, "a.ts")
	if err := os.WriteFile(file, []byte("not a movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	listing := func(packets ...string) string {
		return fakeBin(t, "ffprobe", "case \"$*\" in\n*packet=*) printf '%s\\n' '"+strings.Join(packets, "' '")+"';;\n*) echo 20.0;;\nesac")
	}
	big := listing("pts_time=0.0|size=200000000|flags=K__", "pts_time=1.0|size=200000000|flags=___", "pts_time=8.0|size=9|flags=K__")
	if _, err := buildPassPlan(t.Context(), big, file, 0, 0); !errors.Is(err, errCopyRefused) {
		t.Errorf("a segment of 381 MB: %v", err)
	}
	unordered := listing("pts_time=0.0|size=9|flags=K__", "pts_time=14.0|size=9|flags=K__", "pts_time=7.0|size=9|flags=K__")
	plan, err := buildPassPlan(t.Context(), unordered, file, 0, 0)
	if err != nil || !slices.Equal(plan.Segments, []passSegment{{0, 7}, {7, 7}, {14, 6}}) {
		t.Errorf("plan %+v, %v", plan, err)
	}
}

// framesOf are the pictures file decodes to, by the millisecond each is
// presented at.
func framesOf(t *testing.T, ffmpeg, file string) map[int]string {
	t.Helper()
	out := run(t, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-copyts", "-i", file, "-map", "0:v:0",
		"-fps_mode", "passthrough", "-enc_time_base", "demux", "-f", "framemd5", "-")
	frames, tb := map[int]string{}, 0.0
	for _, l := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(l, "#tb 0: "); ok {
			num, den, _ := strings.Cut(strings.TrimSpace(v), "/")
			n, _ := strconv.ParseFloat(num, 64)
			d, _ := strconv.ParseFloat(den, 64)
			tb = n / d
		} else if f := strings.Split(l, ","); !strings.HasPrefix(l, "#") && len(f) >= 6 {
			pts, _ := strconv.ParseFloat(strings.TrimSpace(f[2]), 64)
			frames[int(math.Round(pts*tb*1000))] = strings.TrimSpace(f[5])
		}
	}
	return frames
}

// pictureAt is the picture of frames presented within 3 ms of ms.
func pictureAt(frames map[int]string, ms int) string {
	for d := 0; d <= 3; d++ {
		if h := frames[ms+d]; h != "" {
			return h
		}
		if h := frames[ms-d]; h != "" {
			return h
		}
	}
	return ""
}

// A player can start at every border of the copy of an open-GOP original,
// whose segments start with recovery points: the init and one segment decode,
// from its start on, to the pictures the original has there.
func TestEveryBorderOfAnOpenGOPCopyDecodes(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "libx265", "aac")
	h264 := []string{"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "veryfast", "-bf", "5", "-sc_threshold", "0",
		"-g", "48", "-keyint_min", "48", "-x264-params", "open-gop=1", "-c:a", "aac", "-ac", "2"}
	hevc := []string{"-pix_fmt", "yuv420p", "-c:v", "libx265", "-preset", "ultrafast", "-x265-params",
		"keyint=48:min-keyint=48:scenecut=0:bframes=3:open-gop=1:log-level=error", "-c:a", "aac", "-ac", "2"}
	for name, c := range map[string]struct {
		file string
		args []string
	}{
		"H.264 ts":  {"a.ts", h264},
		"H.264 mkv": {"a.mkv", h264},
		"H.264 mp4": {"a.mp4", h264},
		"HEVC ts":   {"a.ts", hevc},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := ffmpegClip(t, ffmpeg, c.file, slices.Concat(testPicture(26, 24), testTone(26), c.args)...)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			// No master names copy/ of a Matroska original: its routes answer.
			if c.file != "a.mkv" && copyOffered(t, h) == "" {
				t.Fatal("no copy offered")
			}
			ref := filepath.Join(t.TempDir(), "ref.mp4")
			// With the sound, so that both count from the source's start.
			makeClip(t, ffmpeg, ref, "-i", file, "-map", "0:v:0", "-map", "0:a:0", "-c", "copy")
			want := framesOf(t, ffmpeg, ref)
			pl := get(h, "/api/play/i1/copy/index.m3u8")
			plan := plannedSegments(t, pl.Body.String())
			if len(plan) < 4 {
				t.Fatalf("%d segments:\n%s", len(plan), pl.Body)
			}
			init := get(h, "/api/play/i1/copy/init.mp4")
			joined := append([]byte(nil), init.Body.Bytes()...)
			for i, s := range plan {
				w := get(h, "/api/play/i1/copy/"+s.uri)
				if init.Code != 200 || w.Code != 200 {
					t.Fatalf("segment %d: %d, init %d", i, w.Code, init.Code)
				}
				joined = append(joined, w.Body.Bytes()...)
				got := framesOf(t, ffmpeg, writeTemp(t, "seg.mp4", append(append([]byte(nil), init.Body.Bytes()...), w.Body.Bytes()...)))
				// The last pictures before the next border are in its segment.
				compared, wrong := 0, 0
				for ms, hash := range want {
					if at := float64(ms) / 1000; at >= s.start-0.01 && at < s.start+s.dur-0.3 {
						compared++
						if pictureAt(got, ms) != hash {
							wrong++
						}
					}
				}
				if compared < 40 || wrong > 0 {
					t.Errorf("segment %d alone: %d of %d pictures from %.3f are not the original's", i, wrong, compared, s.start)
				}
			}
			all := framesOf(t, ffmpeg, writeTemp(t, "copy.mp4", joined))
			wrong := 0
			for ms, hash := range want {
				if pictureAt(all, ms) != hash {
					wrong++
				}
			}
			if len(all) != len(want) || wrong > 0 {
				t.Errorf("joined: %d pictures for %d, %d of them wrong", len(all), len(want), wrong)
			}
		})
	}
}

// A plan whose borders are not in what ffmpeg copies for its segments is
// refused: here one of 7 s borders, of an original with a keyframe every 2 s.
func TestAPlanThatItsCopiedRangesDoNotHoldIsRefused(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := plainClip(t, ffmpeg, "a.ts")
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	src := &source{key: "i1", file: file, probe: mustProbe(t, ffprobe, file)}
	for _, c := range []struct {
		border  float64
		refused bool
	}{{6, false}, {7, true}} {
		plan := &passPlan{DurationMs: 14_000, Segments: []passSegment{{0, c.border}, {c.border, 14 - c.border}}}
		err := h.tryCopy(t.Context(), src, plan, "copy-try-"+itoa(int(c.border)))
		if errors.Is(err, errCopyRefused) != c.refused {
			t.Errorf("a border at %.0f s: %v", c.border, err)
		}
	}
}

// An MP4 of Dolby Vision's own sample entry is named by the codec a player
// knows.
func TestAnEntryNoPlayerKnowsIsNotNamed(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx265", "aac")
	captureLog(t)
	root, file := ffmpegClip(t, ffmpeg, "a.mp4", slices.Concat(testPicture(2, 24), testTone(2),
		[]string{"-pix_fmt", "yuv420p", "-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", "log-level=error",
			"-c:a", "aac", "-ac", "2"})...)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(b, []byte("hvc1"))
	copy(b[i:], "dvh1")
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	inPlaceWarms(t)
	master := get(h, "/api/play/i1/master.m3u8?caps=hvc,aac")
	_, variants := copyMaster(master.Body.String())
	if len(variants) != 1 || !strings.HasPrefix(variants[0]["uri"], "copy/") || variants[0]["CODECS"] != "hvc1.1.6.L120.B0,mp4a.40.2" {
		t.Errorf("master:\n%s", master.Body)
	}
}

// A QuickTime sound description is written as MP4 has it.
func TestAQuickTimeSoundDescriptionIsRewritten(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	for _, channels := range []string{"2", "6"} {
		t.Run(channels+" channels", func(t *testing.T) {
			captureLog(t)
			root, file := ffmpegClip(t, ffmpeg, "a.mov", slices.Concat(testPicture(8, 24), testTone(8), x264Clip, []string{"-ac", channels})...)
			entry := func(b []byte) *mp4.AudioSampleEntryBox {
				mf, err := mp4.DecodeFile(bytes.NewReader(b))
				if err != nil {
					t.Fatal(err)
				}
				_, at := copyTraks(mf.Moov)
				return at.Mdia.Minf.Stbl.Stsd.Children[0].(*mp4.AudioSampleEntryBox)
			}
			source, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if e := entry(source); e.QuickTimeVersion == 0 {
				t.Fatalf("this ffmpeg writes no QuickTime description of %s channels", channels)
			}
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			init := get(h, "/api/play/i1/copy/init.mp4")
			if init.Code != 200 {
				t.Fatalf("init: %d %q", init.Code, init.Body)
			}
			if e := entry(init.Body.Bytes()); e.QuickTimeVersion != 0 || e.Wave != nil || e.Esds == nil {
				t.Errorf("the init's mp4a: version %d, wave %v, esds %v", e.QuickTimeVersion, e.Wave != nil, e.Esds != nil)
			}
		})
	}
}

// An original replaced under the same name has its own copy: nothing kept of
// the old one is served for it, and a session opened on the old one is told so.
func TestAReplacedOriginalHasItsOwnCopy(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	for _, name := range []string{"a.mp4", "a.ts"} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := plainClip(t, ffmpeg, name)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			part := func(uri, leaf string) *bytes.Buffer {
				u, err := url.Parse(uri)
				if err != nil || u.Query().Get("o") == "" {
					t.Fatalf("the master's copy %q names no original", uri)
				}
				w := get(h, "/api/play/i1/copy/"+leaf+"?"+u.RawQuery)
				if w.Code != 200 {
					t.Fatalf("%s: %d %q", leaf, w.Code, w.Body)
				}
				return w.Body
			}
			old := copyOffered(t, h)
			init, seg := part(old, "init.mp4").Bytes(), part(old, "1.m4s").Bytes()

			makeClip(t, ffmpeg, file, slices.Concat(
				[]string{"-f", "lavfi", "-i", "testsrc2=size=192x108:rate=24:duration=14"}, testTone(14), x264Clip)...)
			u, _ := url.Parse(old)
			for _, leaf := range []string{"index.m3u8", "init.mp4", "0.m4s", "1.m4s"} {
				if w := get(h, "/api/play/i1/copy/"+leaf+"?"+u.RawQuery); w.Code != http.StatusGone {
					t.Errorf("the old session's %s: %d, want 410", leaf, w.Code)
				}
			}
			now := copyOffered(t, h)
			if now == old {
				t.Fatalf("the master's copy is %q as before", now)
			}
			init2, seg2 := part(now, "init.mp4").Bytes(), part(now, "1.m4s").Bytes()
			if bytes.Equal(init, init2) || bytes.Equal(seg, seg2) {
				t.Error("the old original's bytes are served for the new one")
			}
			whole := writeTemp(t, "seg.mp4", append(append([]byte(nil), init2...), seg2...))
			if size := run(t, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width", "-of", "csv=p=0", whole); !strings.HasPrefix(string(size), "192") {
				t.Errorf("width %q", size)
			}
		})
	}
}

// The stamp counts the modification time in whole seconds: what a share
// mounted again reports of the rest ends no session.
func TestTheStampCountsWholeSeconds(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := plainClip(t, ffmpeg, "a.mp4")
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	base := time.Unix(1_700_000_000, 0)
	setTime := func(at time.Time) {
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	setTime(base)
	_, stamp, err := copyNamespace(file)
	if err != nil {
		t.Fatal(err)
	}
	want := func(what string, code int) {
		for _, leaf := range []string{"index.m3u8", "init.mp4", "0.m4s"} {
			if w := get(h, "/api/play/i1/copy/"+leaf+"?o="+stamp); w.Code != code {
				t.Errorf("%s: %s %d, want %d", what, leaf, w.Code, code)
			}
		}
	}
	want("as it was", http.StatusOK)
	for _, later := range []time.Duration{100 * time.Nanosecond, 900 * time.Millisecond} {
		setTime(base.Add(later))
		want(later.String()+" later", http.StatusOK)
	}
	setTime(base.Add(time.Second))
	want("a second later", http.StatusGone)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// A box of nothing more.
	if err := os.WriteFile(file, append(b, 0, 0, 0, 8, 'f', 'r', 'e', 'e'), 0o644); err != nil {
		t.Fatal(err)
	}
	setTime(base)
	want("another size", http.StatusGone)
}

// A segment made before is served without the original's index being read.
func TestACachedCopyIsServedWithoutTheIndex(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := plainClip(t, ffmpeg, "a.mp4")
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	for _, leaf := range []string{"init.mp4", "0.m4s"} {
		if w := get(h, "/api/play/i1/copy/"+leaf); w.Code != 200 {
			t.Fatalf("%s: %d", leaf, w.Code)
		}
	}
	copyIndexes.mu.Lock()
	delete(copyIndexes.m, file)
	delete(copyIndexes.used, file)
	copyIndexes.mu.Unlock()
	failStorage(t, file, 0)
	for _, leaf := range []string{"init.mp4", "0.m4s"} {
		if w := get(h, "/api/play/i1/copy/"+leaf); w.Code != 200 {
			t.Errorf("%s of the cache: %d %q", leaf, w.Code, w.Body)
		}
	}
}

// A segment over a stretch of zeros is served and not kept.
func TestASegmentWithAHoleIsNotKept(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	for _, name := range []string{"a.mp4", "a.ts"} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := ffmpegClip(t, ffmpeg, name, slices.Concat(testPicture(24, 24), testTone(24), x264Clip)...)
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			clear(b[len(b)*55/100 : len(b)*65/100])
			if err := os.WriteFile(file, b, 0o644); err != nil {
				t.Fatal(err)
			}
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			pl := get(h, "/api/play/i1/copy/index.m3u8")
			holed := 0
			for i, s := range plannedSegments(t, pl.Body.String()) {
				w := get(h, "/api/play/i1/copy/"+s.uri)
				if w.Code != 200 {
					t.Fatalf("segment %d: %d %q", i, w.Code, w.Body)
				}
				kept := copyKept(h, itoa(i))
				switch cc := w.Header().Get("Cache-Control"); {
				case cc == "no-store" && !kept:
					holed++
				case cc != "public, max-age=3600, immutable" || !kept:
					t.Errorf("segment %d: Cache-Control %q, kept %v", i, cc, kept)
				}
			}
			if holed < 1 || holed > 2 {
				t.Errorf("%d segments served and not kept", holed)
			}
		})
	}
}

// The last segment of a cut file is no more kept than another.
func TestTheLastSegmentOfACutFileIsNotKept(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := ffmpegClip(t, ffmpeg, "a.mp4",
		slices.Concat(testPicture(24, 24), testTone(24), x264Clip, []string{"-movflags", "+faststart"})...)
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, st.Size()*85/100); err != nil {
		t.Fatal(err)
	}
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	w := get(h, "/api/play/i1/copy/3.m4s")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || copyKept(h, "3") {
		t.Errorf("the last segment: %d, Cache-Control %q, kept %v", w.Code, w.Header().Get("Cache-Control"), copyKept(h, "3"))
	}
}

// failingOnce is an original whose first open reads fail from the byte from.
func failingOnce(t *testing.T, src string, from int64) {
	t.Helper()
	was, opened := openSource, false
	t.Cleanup(func() { openSource = was })
	openSource = func(path string) (sourceFile, error) {
		f, err := os.Open(path)
		if err != nil || path != src || opened {
			return f, err
		}
		opened = true
		return failingFile{f, from, math.MaxInt64}, nil
	}
}

// A read the storage failed leaves an MP4's copy to the Go remux: ffmpeg does
// not take it over in the middle of a session.
func TestAFailedReadIsNotFFmpegsCue(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := plainClip(t, ffmpeg, "a.mp4")
	bin, runs := countingFFmpeg(t, ffmpeg)
	h := copyHandler(t, root, file, bin, ffprobe)
	failingOnce(t, file, 0)
	if w := get(h, "/api/play/i1/copy/index.m3u8"); w.Code != http.StatusBadGateway {
		t.Errorf("the storage failing: %d", w.Code)
	}
	if n := lines(t, runs); n != 0 {
		t.Errorf("ffmpeg ran %d times", n)
	}
	if w := get(h, "/api/play/i1/copy/index.m3u8"); w.Code != 200 || lines(t, runs) != 0 {
		t.Errorf("the storage back: %d, ffmpeg ran %d times", w.Code, lines(t, runs))
	}
}

// A master that offers the copy has its init made.
func TestTheMasterWarmsTheCopy(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	inPlaceWarms(t)
	root, file := plainClip(t, ffmpeg, "a.mp4")
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	if w := get(h, "/api/play/i1/master.m3u8?caps=avc,aac"); !strings.Contains(w.Body.String(), "\ncopy/index.m3u8") {
		t.Fatalf("master: %d %s", w.Code, w.Body)
	}
	settlePlans(t, h)
	if !copyKept(h, "init") {
		t.Error("no init was made")
	}
}

// The first segment holds what comes before the first keyframe too.
func TestTheFirstSegmentStartsAtTheFirstSample(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	captureLog(t)
	root, file := plainClip(t, ffmpeg, "a.mp4")
	// The first picture is not listed as a keyframe.
	editMoov(t, file, func(moov *mp4.MoovBox) {
		stss := moov.Traks[0].Mdia.Minf.Stbl.Stss
		stss.SampleNumber = stss.SampleNumber[1:]
	})
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	pl := get(h, "/api/play/i1/copy/index.m3u8")
	joined := append([]byte(nil), get(h, "/api/play/i1/copy/init.mp4").Body.Bytes()...)
	for _, s := range plannedSegments(t, pl.Body.String()) {
		joined = append(joined, get(h, "/api/play/i1/copy/"+s.uri).Body.Bytes()...)
	}
	got, want := packetsOf(t, ffprobe, writeTemp(t, "copy.mp4", joined))["video"], packetsOf(t, ffprobe, file)["video"]
	if len(got) != len(want) || got[0].hash != want[0].hash {
		t.Errorf("%d video packets for %d", len(got), len(want))
	}
}

// An MP4 the reader cannot read is ffmpeg's to copy, and offered only once a
// plan has been tried: here none can be made.
func TestAnMP4TheReaderCannotReadIsNotOfferedUntried(t *testing.T) {
	captureLog(t)
	root, src := mediaFile(t, "film.mp4")
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, FFmpegBin: fakeBin(t, "ffmpeg", "exit 1"),
		FFprobeBin: probeFFprobe(t, probeJSON("mov,mp4,m4a,3gp,3g2,mj2", "h264", 1280, 720, "aac", 2, 2_000_000)), CacheDir: t.TempDir()}
	quiesce(t, h)
	if uri := copyOffered(t, h); uri != "" {
		t.Errorf("the master offers %s", uri)
	}
}

// An index does not copy from a file that is no longer the one indexed.
func TestAnIndexRefusesAChangedOriginal(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	_, file := plainClip(t, ffmpeg, "a.mp4")
	ix, err := loadCopyIndex(file, 14_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.made(0, io.Discard); err != nil {
		t.Fatal(err)
	}
	makeClip(t, ffmpeg, file, slices.Concat(testPicture(15, 24), testTone(15), x264Clip)...)
	if _, err := ix.made(0, io.Discard); !errors.Is(err, errOriginalChanged) {
		t.Errorf("error: %v", err)
	}
}

// An empty edit is in the movie's ticks: rounded to the nearest of the track's.
func TestAnEmptyEditRoundsToTheNearestTick(t *testing.T) {
	trak := &mp4.TrakBox{
		Mdia: &mp4.MdiaBox{Mdhd: &mp4.MdhdBox{Timescale: 15}},
		Edts: &mp4.EdtsBox{Elst: []*mp4.ElstBox{{Entries: []mp4.ElstEntry{{SegmentDuration: 1, MediaTime: -1}}}}},
	}
	if empty, media := editOffsets(trak, 10); empty != 2 || media != 0 {
		t.Errorf("empty %d, media %d; want 2 and 0", empty, media)
	}
}

// What a source's start puts before 0 is the edit's to cut: the decode times
// never go below 0.
func TestAStartAfterTheMediaIsMovedIntoTheEdit(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	needEncoders(t, ffmpeg, "libx264", "aac")
	_, file := plainClip(t, ffmpeg, "a.mp4")
	plain, _, err := readCopyTracks(file, 0)
	if err != nil {
		t.Fatal(err)
	}
	late, _, err := readCopyTracks(file, 1_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	for i, tr := range []*copyTrack{late.video, late.audio} {
		was := []*copyTrack{plain.video, plain.audio}[i]
		if tr.base != 0 {
			t.Errorf("track %d: base %d", tr.id, tr.base)
		}
		if got := was.presentation(0) - tr.presentation(0); math.Abs(got-1) > 0.001 {
			t.Errorf("track %d: moved by %.3f s, want 1", tr.id, got)
		}
	}
}
