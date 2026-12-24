package play

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
)

// cutClip is a video rendition as the packager writes one of an MP4 cut
// without converting, made of a numbered clip: its first `hidden` pictures
// last one tick each, directly before the first shown one.
type cutClip struct {
	codec    string // "libx264" | "libx265"
	num, den int    // pictures a second
	hidden   int
	shown    int
	gop      int
	width    int // 192 unless set
	ticks    int // at least this many ticks a second; hiddenTimescale unless set
}

// scale is the rendition's timescale, a multiple of c.num.
func (c cutClip) scale() (perNum int) {
	return (max(c.ticks, hiddenTimescale) + c.num - 1) / c.num
}

// trim is the start of the first window's filters for c.
func (c cutClip) trim() string {
	return fmt.Sprintf("trim=start_pts=%d,setpts=PTS-STARTPTS,", c.hidden)
}

// numbered is the raw gray-in-yuv420p pictures of count frames, each with its
// number in twelve blocks across its top.
func numbered(count, w, h int) []byte {
	var b bytes.Buffer
	block := w / 16
	chroma := bytes.Repeat([]byte{128}, w*h/2)
	for n := range count {
		top := bytes.Repeat([]byte{96}, w)
		for bit := range 12 {
			v := byte(16)
			if n>>bit&1 == 1 {
				v = 235
			}
			copy(top[bit*block:], bytes.Repeat([]byte{v}, block))
		}
		below := bytes.Repeat([]byte{96}, w)
		copy(below[(n*3)%(w-block):], bytes.Repeat([]byte{180}, block))
		for y := range h {
			if y < h/8 {
				b.Write(top)
			} else {
				b.Write(below)
			}
		}
		b.Write(chroma)
	}
	return b.Bytes()
}

// stage writes the rendition into root/hls/v0 and returns it as a source.
func (c cutClip) stage(t *testing.T, ffmpeg, root string) *source {
	t.Helper()
	w := c.width
	if w == 0 {
		w = 192
	}
	h := w * 9 / 16 / 2 * 2
	dir := filepath.Join(root, "hls", "v0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rate := fmt.Sprintf("%d/%d", c.num, c.den)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "-s", fmt.Sprintf("%dx%d", w, h), "-r", rate, "-i", "pipe:0",
		"-c:v", c.codec, "-preset", "ultrafast"}
	if c.codec == "libx265" {
		args = append(args, "-tag:v", "hvc1", "-x265-params",
			fmt.Sprintf("keyint=%d:min-keyint=%d:scenecut=0:bframes=3:b-adapt=0:open-gop=0:log-level=error", c.gop, c.gop))
	} else {
		args = append(args, "-bf", "2", "-b_strategy", "0", "-g", strconv.Itoa(c.gop), "-keyint_min", strconv.Itoa(c.gop), "-sc_threshold", "0")
	}
	args = append(args, "-f", "hls", "-hls_segment_type", "fmp4", "-hls_time", "2", "-hls_playlist_type", "vod",
		"-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", filepath.Join(dir, "seg-%d.m4s"),
		filepath.Join(dir, "playlist.m3u8"))
	cmd := exec.Command(ffmpeg, args...)
	cmd.Stdin = bytes.NewReader(numbered(c.hidden+c.shown, w, h))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("this ffmpeg makes no %s rendition: %v: %s", c.codec, err, out)
	}
	c.hide(t, dir)
	probe := Probe{Container: "hls", VideoCodec: "h264", Width: w, Height: h,
		DurationMs: int64(c.shown) * 1000 * int64(c.den) / int64(c.num)}
	mf := &pkgmanifest.Manifest{}
	mf.Renditions.Video = []pkgmanifest.VideoRendition{{ID: "v0", Dir: "hls/v0", FrameRate: rate, Width: w, Height: h}}
	return &source{key: "cut", pkg: &pkgDir{dir: root, record: recordManifest}, mf: mf, probe: &probe}
}

// hide writes the times of the rendition at dir again: the first c.hidden
// pictures, in the order they are shown in, a tick each, the others after
// them, a picture apart. Decode times follow as the packager writes them: a
// tick apart up to the last hidden picture. An edit list takes off what
// keeps them from starting below 0.
func (c cutClip) hide(t *testing.T, dir string) {
	t.Helper()
	k := c.scale()
	scale, frame := uint32(c.num*k), int64(c.den*k)

	pl, err := readRendition(filepath.Join(dir, "playlist.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	type sample struct {
		trun *mp4.TrunBox
		i    int
		pts  int64 // the clip's
	}
	var all []sample
	var files []*mp4.File
	for _, sg := range pl.segments {
		f := decodeMP4(t, filepath.Join(dir, sg.uri))
		files = append(files, f)
		for _, s := range f.Segments {
			for _, frag := range s.Fragments {
				traf := frag.Moof.Traf
				next := int64(traf.Tfdt.BaseMediaDecodeTime())
				for _, trun := range traf.Truns {
					trun.AddSampleDefaultValues(traf.Tfhd, nil)
					for i, sm := range trun.Samples {
						all = append(all, sample{trun, i, next + int64(sm.CompositionTimeOffset)})
						next += int64(sm.Dur)
					}
				}
			}
		}
	}
	order := make([]int, len(all))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return int(all[a].pts - all[b].pts) })
	rank := make([]int, len(all))
	delay, last := 0, -1
	for r, i := range order {
		rank[i] = r
		delay = max(delay, i-r)
		if r < c.hidden {
			last = max(last, i)
		}
	}
	h := int64(c.hidden)
	dts := make([]int64, len(all)+1)
	for i := last + 1; i <= len(all); i++ {
		dts[i] = h + (int64(i)-h-int64(delay))*frame
	}
	for i := last; i >= 0; i-- {
		d := frame
		if rank[i] < c.hidden {
			d = 1
		}
		dts[i] = dts[i+1] - d
	}
	off := max(0, -dts[0])
	for i, s := range all {
		pts := int64(rank[i])
		if rank[i] >= c.hidden {
			pts = h + (int64(rank[i])-h)*frame
		}
		s.trun.Samples[s.i].Dur = uint32(dts[i+1] - dts[i])
		s.trun.Samples[s.i].CompositionTimeOffset = int32(pts - dts[i])
		s.trun.Flags |= mp4.TrunSampleDurationPresentFlag | mp4.TrunSampleCompositionTimeOffsetPresentFlag
		s.trun.Version = 1
	}
	at := 0
	// Where each segment is shown from, and where the last one ends: the
	// playlist's durations, as the packager writes them again.
	starts := []int64{}
	end := int64(0)
	for n, f := range files {
		var buf bytes.Buffer
		first := at
		for _, s := range f.Segments {
			if s.Styp != nil {
				if err := s.Styp.Encode(&buf); err != nil {
					t.Fatal(err)
				}
			}
			for _, frag := range s.Fragments {
				traf := frag.Moof.Traf
				traf.Tfdt.SetBaseMediaDecodeTime(uint64(dts[at] + off))
				for _, trun := range traf.Truns {
					at += int(trun.SampleCount())
				}
				if err := frag.Encode(&buf); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.WriteFile(filepath.Join(dir, pl.segments[n].uri), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		start := int64(math.MaxInt64)
		for i := first; i < at; i++ {
			pts := dts[i] + int64(all[i].trun.Samples[all[i].i].CompositionTimeOffset)
			start, end = min(start, pts), max(end, pts+frame)
		}
		starts = append(starts, start)
	}
	starts = append(starts, end)
	list := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:20\n#EXT-X-MAP:URI=%q\n", pl.init)
	for n, sg := range pl.segments {
		list += fmt.Sprintf("#EXTINF:%.3f,\n%s\n", float64(starts[n+1]-starts[n])/float64(scale), sg.uri)
	}
	playlist := filepath.Join(dir, "playlist.m3u8")
	if err := os.WriteFile(playlist, []byte(list+"#EXT-X-ENDLIST\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Read already above: written within the same tick of the clock it would
	// not be read again.
	renditions.Delete(playlist)

	init := decodeMP4(t, filepath.Join(dir, pl.init))
	trak := init.Moov.Trak
	trak.Mdia.Mdhd.Timescale = scale
	elst := &mp4.ElstBox{Entries: []mp4.ElstEntry{{MediaTime: off, MediaRateInteger: 1}}}
	trak.Children = slices.DeleteFunc(trak.Children, func(b mp4.Box) bool { return b.Type() == "edts" })
	trak.Edts = nil
	trak.AddChild(&mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}, Children: []mp4.Box{elst}})
	var buf bytes.Buffer
	for _, b := range init.Children {
		if err := b.Encode(&buf); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, pl.init), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeMP4(t *testing.T, path string) *mp4.File {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

var showinfoTime = regexp.MustCompile(`Parsed_showinfo.*pts_time:\s*([-0-9.]+)`)

// pictures are the numbers and times of the pictures of window 0 of the rung
// "high" of src, as the handler made it: its init and first n segments.
func pictures(t *testing.T, ffmpeg string, h *HLSHandler, src *source, n int) (numbers []int, times []float64) {
	t.Helper()
	ql := QualityLadder["high"]
	ns := videoCacheNamespace(src, "high", ql, 0)
	var joined []byte
	for _, leaf := range []string{"init", "0", "1", "2"}[:n+1] {
		b, err := os.ReadFile(h.cachePath(src.key, ns, leaf))
		if err != nil {
			t.Fatal(err)
		}
		joined = append(joined, b...)
	}
	path := filepath.Join(t.TempDir(), "made.mp4")
	if err := os.WriteFile(path, joined, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-nostats", "-loglevel", "info", "-copyts", "-i", path,
		"-vf", "scale=192:108,format=gray,showinfo", "-fps_mode", "passthrough", "-f", "rawvideo", "-")
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil {
		t.Fatalf("decode: %v\n%s", err, said.String())
	}
	for _, m := range showinfoTime.FindAllStringSubmatch(said.String(), -1) {
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatal(err)
		}
		times = append(times, v)
	}
	const size = 192 * 108
	for i := range out.Len() / size {
		number := 0
		for bit := range 12 {
			if out.Bytes()[i*size+6*192+bit*12+6] > 128 {
				number |= 1 << bit
			}
		}
		numbers = append(numbers, number)
	}
	if len(numbers) != len(times) {
		t.Fatalf("%d pictures, %d times", len(numbers), len(times))
	}
	return numbers, times
}

// A quality made while playing from a package of an MP4 cut without
// converting begins with the first picture after the cut, at the source's
// picture rate, and every picture is at its time.
func TestAWindowLeavesOutTheHiddenPictures(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	for name, c := range map[string]cutClip{
		"h264 23.976, 39 hidden": {codec: "libx264", num: 24000, den: 1001, hidden: 39, shown: 200, gop: 48},
		"h264 25, 1 hidden":      {codec: "libx264", num: 25, den: 1, hidden: 1, shown: 200, gop: 50},
		"h264 25, 249 hidden":    {codec: "libx264", num: 25, den: 1, hidden: 249, shown: 200, gop: 250},
		"h264 50, 499 hidden":    {codec: "libx264", num: 50, den: 1, hidden: 499, shown: 350, gop: 500},
		"hevc 25, 48 hidden":     {codec: "libx265", num: 25, den: 1, hidden: 48, shown: 200, gop: 50},
		"hevc 50, 99 hidden":     {codec: "libx265", num: 50, den: 1, hidden: 99, shown: 350, gop: 100},
		// A tick is a tenth of a microsecond here.
		"h264 25, 25 hidden, ten million ticks a second": {codec: "libx264", num: 25, den: 1, hidden: 25, shown: 200, gop: 50, ticks: 10_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			src := c.stage(t, ffmpeg, t.TempDir())
			// A tick each: the first shown picture is at as many ticks as
			// there are hidden ones.
			from, n, err := hiddenPictures(src.pkg.path("hls/v0"))
			if err != nil || n != c.hidden || from != int64(c.hidden) {
				t.Fatalf("hidden pictures: %d from %d, %v; want %d", n, from, err, c.hidden)
			}
			h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: ffmpeg, TranscodePreset: "ultrafast"}
			t.Cleanup(func() { waitProductions(t, h) })
			if err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, 1, 0); err != nil {
				t.Fatal(err)
			}
			numbers, times := pictures(t, ffmpeg, h, src, 1)
			period := float64(c.den) / float64(c.num)
			// Six seconds of pictures.
			if len(numbers) == 0 || times[len(times)-1] < 6-2*period {
				t.Fatalf("%d pictures up to %v", len(numbers), times)
			}
			for i := range numbers {
				if want := c.hidden + i; numbers[i] != want || times[i] < float64(i)*period-0.001 || times[i] > float64(i)*period+0.001 {
					t.Fatalf("picture %d is number %d at %.4f s, want number %d at %.4f s (first: %v)",
						i, numbers[i], times[i], want, float64(i)*period, numbers[:min(5, len(numbers))])
				}
			}
		})
	}
}

// The GPU's arguments get the same filters first and the same picture rate.
// NVENC itself runs in no test.
func TestAHiddenStartIsLeftOutForNVENCToo(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := cutClip{codec: "libx264", num: 25, den: 1, hidden: 39, shown: 100, gop: 50}
	src := clip.stage(t, ffmpeg, t.TempDir())
	state := t.TempDir()
	h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: windowFFmpeg(t, state, 0, 2, ""), TranscodePreset: "veryfast",
		UseNVENC: true, NVENCPreset: "p4", NVENCCQ: "23"}
	t.Cleanup(func() { waitProductions(t, h) })
	if err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	args := runWith(t, state, "0:v:0")
	if argAfter(args, "-c:v") != "h264_nvenc" || argAfter(args, "-vf") != clip.trim()+"scale_cuda=iw:ih:format=nv12" ||
		argAfter(args, "-r") != "25/1" || argAfter(args, "-ss") != "0" {
		t.Errorf("-c:v %q -vf %q -r %q -ss %q", argAfter(args, "-c:v"), argAfter(args, "-vf"), argAfter(args, "-r"), argAfter(args, "-ss"))
	}
}

// The other windows of such a package are made as before: their input does
// not read the first segment.
func TestOnlyTheFirstWindowLeavesOutHiddenPictures(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := cutClip{codec: "libx264", num: 25, den: 1, hidden: 39, shown: 1800, gop: 50}
	src := clip.stage(t, ffmpeg, t.TempDir())
	state := t.TempDir()
	h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: windowFFmpeg(t, state, 0, 10, ""), TranscodePreset: "veryfast"}
	t.Cleanup(func() { waitProductions(t, h) })
	for window, want := range []struct{ ss, vf, rate string }{
		{"0", clip.trim() + "format=yuv420p", "25/1"},
		{"60", "format=yuv420p", ""},
	} {
		if err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], window, window*windowSize, 0); err != nil {
			t.Fatal(err)
		}
		args := runWith(t, state, "0:v:0")
		if argAfter(args, "-ss") != want.ss || argAfter(args, "-vf") != want.vf || argAfter(args, "-r") != want.rate ||
			argAfter(args, "-output_ts_offset") != itoa(window*60) {
			t.Errorf("window %d: -ss %q -vf %q -r %q -output_ts_offset %q", window, argAfter(args, "-ss"),
				argAfter(args, "-vf"), argAfter(args, "-r"), argAfter(args, "-output_ts_offset"))
		}
	}
}

// A first segment whose pictures can't be told apart, or that holds nothing
// but hidden ones, is given to ffmpeg as it was before: one run, no retry
// loop, no hang. A storage that fails the read is that failure.
func TestAFirstSegmentThatCannotBeReadOrShowsNothing(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := cutClip{codec: "libx264", num: 25, den: 1, hidden: 39, shown: 100, gop: 50}
	for name, spoil := range map[string]func(t *testing.T, seg string){
		"cut short": func(t *testing.T, seg string) {
			if err := os.Truncate(seg, 100); err != nil {
				t.Fatal(err)
			}
		},
		"not boxes": func(t *testing.T, seg string) {
			if err := os.WriteFile(seg, []byte("seg"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"gone": func(t *testing.T, seg string) {
			if err := os.Remove(seg); err != nil {
				t.Fatal(err)
			}
		},
		"nothing shown": func(t *testing.T, seg string) {
			f := decodeMP4(t, seg)
			var buf bytes.Buffer
			for _, s := range f.Segments {
				for _, frag := range s.Fragments {
					for _, trun := range frag.Moof.Traf.Truns {
						for i := range trun.Samples {
							trun.Samples[i].Dur = 1
						}
					}
					if err := frag.Encode(&buf); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.WriteFile(seg, buf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			src := clip.stage(t, ffmpeg, t.TempDir())
			spoil(t, src.pkg.path("hls/v0", "seg-0.m4s"))
			if _, n, err := hiddenPictures(src.pkg.path("hls/v0")); err == nil || n != 0 {
				t.Fatalf("hidden pictures: %d, %v", n, err)
			} else if name == "nothing shown" && !errors.Is(err, errNothingShown) {
				t.Errorf("error %v", err)
			}
			state := t.TempDir()
			h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: windowFFmpeg(t, state, 0, 2, ""), TranscodePreset: "veryfast"}
			if err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, 0, 0); err != nil {
				t.Fatal(err)
			}
			waitProductions(t, h)
			runs := ffmpegRuns(t, state)
			if len(runs) != 1 || argAfter(runs[0], "-vf") != "format=yuv420p" || slices.Contains(runs[0], "-r") {
				t.Errorf("runs %v", runs)
			}
		})
	}

	t.Run("storage away", func(t *testing.T) {
		src := clip.stage(t, ffmpeg, t.TempDir())
		open := openSource
		t.Cleanup(func() { openSource = open })
		openSource = func(path string) (sourceFile, error) {
			if strings.HasSuffix(path, "seg-0.m4s") {
				return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EIO}
			}
			return open(path)
		}
		state := t.TempDir()
		h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: windowFFmpeg(t, state, 0, 2, ""), TranscodePreset: "veryfast"}
		err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, 0, 0)
		if !errors.Is(err, errStorageRead) || len(ffmpegRuns(t, state)) != 0 {
			t.Errorf("error %v, %d ffmpeg runs", err, len(ffmpegRuns(t, state)))
		}
	})
}

// A rendition without such pictures has none found in it.
func TestARenditionWithoutHiddenPictures(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	for name, c := range map[string]cutClip{
		"23.976": {codec: "libx264", num: 24000, den: 1001, shown: 100, gop: 48},
		"25":     {codec: "libx264", num: 25, den: 1, shown: 100, gop: 50},
		"50":     {codec: "libx265", num: 50, den: 1, shown: 200, gop: 100},
	} {
		t.Run(name, func(t *testing.T) {
			src := c.stage(t, ffmpeg, t.TempDir())
			if _, n, err := hiddenPictures(src.pkg.path("hls/v0")); err != nil || n != 0 {
				t.Fatalf("hidden pictures: %d, %v", n, err)
			}
			state := t.TempDir()
			h := &HLSHandler{CacheDir: t.TempDir(), FFmpegBin: windowFFmpeg(t, state, 0, 2, ""), TranscodePreset: "veryfast"}
			t.Cleanup(func() { waitProductions(t, h) })
			if err := h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, 0, 0); err != nil {
				t.Fatal(err)
			}
			args := ffmpegRuns(t, state)[0]
			if argAfter(args, "-vf") != "format=yuv420p" || argAfter(args, "-ss") != "0" || slices.Contains(args, "-r") {
				t.Errorf("args %v", args)
			}
		})
	}
}
