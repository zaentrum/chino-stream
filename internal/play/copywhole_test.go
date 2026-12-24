package play

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every segment of the muxed stream copy (copy/) of a whole clip, against the
// plan its playlist states and against the original's own packets, per
// container. Needs the ffmpeg and ffprobe on $PATH; the clips are a few
// seconds at 160x90.

// madeClip is an original a test makes.
type madeClip struct {
	name          string // its file name: the container
	video, audio  string // encoders ("" audio: none)
	keyframesAt   string // where its keyframes are forced, "" every 2 s
	late          float64
	seconds       int
	audioSeconds  int // 0: seconds
	movflags      string
	onlyOpenGOPHs bool
	leading       bool    // HEVC: 11 pictures lead each keyframe, not 3 at most
	trim          float64 // cut off its start by stream copy: an edit list
	clock         int     // the seconds its timestamps start at
}

func (c madeClip) make(t *testing.T, ffmpeg string) (root, file string) {
	t.Helper()
	enc := allEncoders(t, ffmpeg)
	if !enc[c.video] || c.audio != "" && !enc[c.audio] {
		t.Skip("this ffmpeg has no " + c.video + " or " + c.audio)
	}
	root = t.TempDir()
	file = filepath.Join(root, c.name)
	dur, adur := strconv.Itoa(c.seconds), strconv.Itoa(c.seconds)
	if c.audioSeconds > 0 {
		adur = strconv.Itoa(c.audioSeconds)
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	if c.late > 0 {
		args = append(args, "-itsoffset", strconv.FormatFloat(c.late, 'f', -1, 64))
	}
	args = append(args, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24000/1001:duration="+dur)
	maps := []string{"-map", "0:v"}
	if c.audio != "" {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+adur)
		maps = append(maps, "-map", "1:a")
	}
	args = append(append(args, maps...), "-c:v", c.video, "-pix_fmt", "yuv420p")
	switch c.video {
	case "libx264":
		args = append(args, "-preset", "veryfast", "-bf", "2", "-sc_threshold", "0")
	case "libx265":
		open := "0"
		if c.onlyOpenGOPHs {
			open = "1"
		}
		bframes := "bframes=3"
		if c.leading {
			// 11 B pictures and a P: a keyframe every 48 has 11 before it.
			bframes = "bframes=11:b-adapt=0:rc-lookahead=20"
		}
		args = append(args, "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params",
			"scenecut=0:"+bframes+":open-gop="+open+":log-level=error")
	}
	if c.keyframesAt != "" {
		args = append(args, "-g", "1000", "-keyint_min", "1000", "-force_key_frames", c.keyframesAt)
	} else {
		args = append(args, "-g", "48", "-keyint_min", "48")
	}
	if c.audio != "" {
		args = append(args, "-c:a", c.audio, "-ac", "2")
	}
	if c.movflags != "" {
		args = append(args, "-movflags", c.movflags)
	}
	if c.clock > 0 {
		args = append(args, "-output_ts_offset", strconv.Itoa(c.clock))
	}
	run(t, ffmpeg, append(args, "-y", file)...)
	if c.trim > 0 {
		whole := file
		file = filepath.Join(root, "cut-"+c.name)
		run(t, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-ss", strconv.FormatFloat(c.trim, 'f', -1, 64),
			"-i", whole, "-map", "0", "-c", "copy", file)
	}
	return root, file
}

// pkt is one packet as ffprobe shows it.
type pkt struct {
	pts, dts float64
	key      bool
	hash     string
}

// packetsOf are the packets of a file by codec type ("video", "audio").
func packetsOf(t *testing.T, ffprobe, file string) map[string][]pkt {
	t.Helper()
	out := run(t, ffprobe, "-v", "error", "-show_data_hash", "md5", "-show_entries",
		"packet=codec_type,pts_time,dts_time,flags,data_hash", "-of", "json", file)
	var got struct {
		Packets []struct {
			Type  string `json:"codec_type"`
			PTS   string `json:"pts_time"`
			DTS   string `json:"dts_time"`
			Flags string `json:"flags"`
			Hash  string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	res := map[string][]pkt{}
	for _, p := range got.Packets {
		pts, err := strconv.ParseFloat(p.PTS, 64)
		if err != nil {
			t.Fatalf("%s: a packet without a time: %+v", file, p)
		}
		dts, _ := strconv.ParseFloat(p.DTS, 64)
		res[p.Type] = append(res[p.Type], pkt{pts, dts, strings.HasPrefix(p.Flags, "K"), p.Hash})
	}
	return res
}

// copyKept says whether the cache keeps leaf of a copy of the item i1.
func copyKept(h *HLSHandler, leaf string) bool {
	found, _ := filepath.Glob(h.cachePath("i1", "copy-"+copyPipelineVersion+"-*", leaf))
	return len(found) > 0
}

// plannedSegment is a segment as a media playlist states it.
type plannedSegment struct {
	uri        string
	start, dur float64
}

func plannedSegments(t *testing.T, playlist string) []plannedSegment {
	t.Helper()
	var out []plannedSegment
	at, dur := 0.0, 0.0
	for _, l := range strings.Split(playlist, "\n") {
		if v, ok := strings.CutPrefix(l, "#EXTINF:"); ok {
			dur, _ = strconv.ParseFloat(strings.TrimSuffix(v, ","), 64)
		} else if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, plannedSegment{l, at, dur})
			at += dur
		}
	}
	return out
}

// checkWholeCopy plays copy/ of file through h and compares it with the plan
// and with the original's packets (as ffmpeg copies them whole into an MP4:
// ADTS AAC and Annex B video rewritten as MP4 has them, HEVC as hvc1, for
// which newer ffmpeg takes the parameter sets out of the samples).
func checkWholeCopy(t *testing.T, h *HLSHandler, ffmpeg, ffprobe, file string) {
	t.Helper()
	ref := filepath.Join(t.TempDir(), "ref.mp4")
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-i", file, "-map", "0:v:0", "-map", "0:a:0?",
		"-c", "copy", "-strict", "-2"}
	codec := run(t, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", file)
	if strings.Contains(string(codec), "hevc") {
		args = append(args, "-tag:v", "hvc1")
	}
	run(t, ffmpeg, append(args, ref)...)
	want := packetsOf(t, ffprobe, ref)
	// Of an original whose start an edit list cuts off inside a group of
	// pictures, the copy starts at the first keyframe after the cut, from, both
	// tracks: what the source presents from there on is compared, its picture
	// within the part of a frame ffmpeg moves it onto the cut by.
	cut, from, near := strings.HasPrefix(filepath.Base(file), "cut-"), 0.0, 0.002
	if cut {
		near = 0.005
	}
	// half is half a frame of the sound: the copy's starts with the frame whose
	// middle is at from or after it.
	const half = 0.012
	shown := func(typ string, ps []pkt) (out []pkt) {
		for _, p := range ps {
			if !cut || p.pts >= from-near || typ == "audio" && p.pts >= from-half {
				out = append(out, p)
			}
		}
		return out
	}

	pl := get(h, "/api/play/i1/copy/index.m3u8")
	if pl.Code != 200 {
		t.Fatalf("playlist: %d %q", pl.Code, pl.Body)
	}
	plan := plannedSegments(t, pl.Body.String())
	if len(plan) < 2 {
		t.Fatalf("%d segments planned: %s", len(plan), pl.Body)
	}
	init := get(h, "/api/play/i1/copy/init.mp4")
	if init.Code != 200 {
		t.Fatalf("init: %d %q", init.Code, init.Body)
	}
	joined := append([]byte(nil), init.Body.Bytes()...)
	const frame = 0.05
	total := map[string]int{}
	// A player that seeks: the last and a middle segment before the others.
	for _, i := range []int{len(plan) - 1, len(plan) / 2} {
		if w := get(h, "/api/play/i1/copy/"+plan[i].uri); w.Code != 200 {
			t.Fatalf("segment %d asked first: %d %q", i, w.Code, w.Body)
		}
	}
	if cut {
		w := get(h, "/api/play/i1/copy/"+plan[0].uri)
		v := packetsOf(t, ffprobe, writeTemp(t, "seg.mp4", append(append([]byte(nil), init.Body.Bytes()...), w.Body.Bytes()...)))["video"]
		if len(v) == 0 || v[0].pts <= 0 || v[0].pts > maxStartGap {
			t.Fatalf("the copy of a cut start starts with %+v", v[:min(1, len(v))])
		}
		from = v[0].pts
	}
	for i, s := range plan {
		w := get(h, "/api/play/i1/copy/"+s.uri)
		if w.Code != 200 {
			t.Fatalf("segment %d: %d %q", i, w.Code, w.Body)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=3600, immutable" {
			t.Errorf("segment %d of a healthy source: Cache-Control %q", i, cc)
		}
		joined = append(joined, w.Body.Bytes()...)
		got := packetsOf(t, ffprobe, writeTemp(t, "seg.mp4", append(append([]byte(nil), init.Body.Bytes()...), w.Body.Bytes()...)))
		end := s.start + s.dur
		v := got["video"]
		if len(v) == 0 {
			t.Errorf("segment %d (%.3f s from %.3f): no video", i, s.dur, s.start)
			continue
		}
		if !v[0].key {
			t.Errorf("segment %d does not start with a keyframe", i)
		}
		if i > 0 && math.Abs(v[0].pts-s.start) > frame {
			t.Errorf("segment %d starts at %.3f, the plan says %.3f", i, v[0].pts, s.start)
		}
		for typ, ps := range got {
			total[typ] += len(shown(typ, ps))
			for _, p := range ps {
				if i > 0 && p.pts < s.start-frame && !(typ == "video" && p.dts >= v[0].dts) ||
					i < len(plan)-1 && p.pts >= end+frame {
					t.Errorf("segment %d (%.3f–%.3f): a %s packet at %.3f", i, s.start, end, typ, p.pts)
					break
				}
			}
		}
		if i < len(plan)-1 && i > 0 {
			n := 0
			for _, p := range want["video"] {
				if p.pts >= s.start-frame/2 && p.pts < end-frame/2 {
					n++
				}
			}
			if len(v) < n-3 || len(v) > n+3 {
				t.Errorf("segment %d: %d video packets, the source has %d in %.3f–%.3f", i, len(v), n, s.start, end)
			}
		}
	}
	file2 := writeTemp(t, "copy.mp4", joined)
	got := packetsOf(t, ffprobe, file2)
	for typ, src := range want {
		src, joined := shown(typ, src), shown(typ, got[typ])
		if len(joined) != len(src) || total[typ] != len(src) {
			t.Errorf("%s: %d packets joined, %d over the segments, %d in the source", typ, len(joined), total[typ], len(src))
		}
		for i := 0; i < min(len(src), len(joined)); i++ {
			g := joined[i]
			if g.hash != src[i].hash {
				t.Errorf("%s packet %d (at %.3f) is not the source's (at %.3f): a gap or an overlap", typ, i, g.pts, src[i].pts)
				break
			}
			if math.Abs(g.pts-src[i].pts) > near {
				t.Errorf("%s packet %d at %.4f, in the source at %.4f", typ, i, g.pts, src[i].pts)
				break
			}
		}
	}
	// Both tracks decode from the init and the segments alone.
	decode := exec.Command(ffprobe, "-v", "error", "-count_frames", "-show_entries",
		"stream=codec_type,nb_read_frames,nb_read_packets", "-of", "csv=p=0", file2)
	said := &bytes.Buffer{}
	decode.Stderr = said
	counted, err := decode.Output()
	if err != nil || said.Len() > 0 {
		t.Errorf("decoding the joined segments: %v %s", err, said)
	}
	for _, l := range strings.Fields(string(counted)) {
		f := strings.Split(l, ",")
		frames, _ := strconv.Atoi(f[1])
		if packets, _ := strconv.Atoi(f[2]); frames < packets/2 || frames == 0 {
			t.Errorf("%s: %d frames decoded of %d packets", f[0], frames, packets)
		}
	}
	boxTiling(t, file2, "v:0")
	if len(want["audio"]) > 0 {
		// Matroska stamps its sound in whole milliseconds, and ffmpeg
		// smooths them from where its run began: two runs' decode times meet
		// within one (48 ticks of 48 kHz).
		slack := uint64(0)
		if strings.HasSuffix(file, ".mkv") {
			slack = 48
		}
		boxTilingWithin(t, file2, "a:0", slack)
	}
}

func wholeCopyClips() map[string]madeClip {
	uneven := "0,2.5,7.3,8,14.6,15,21"
	return map[string]madeClip{
		"mp4, index first":        {name: "a.mp4", video: "libx264", audio: "aac", seconds: 20, movflags: "+faststart"},
		"mp4, index last, uneven": {name: "b.mp4", video: "libx264", audio: "aac", keyframesAt: uneven, seconds: 24},
		"mp4, picture late":       {name: "c.mp4", video: "libx264", audio: "aac", late: 1.5, seconds: 20},
		"mp4, sound longer":       {name: "d.mp4", video: "libx264", audio: "aac", seconds: 18, audioSeconds: 23},
		"mp4, sound shorter":      {name: "e.mp4", video: "libx264", audio: "aac", seconds: 20, audioSeconds: 15},
		"mp4, HEVC open GOP":      {name: "f.mp4", video: "libx265", audio: "aac", seconds: 20, onlyOpenGOPHs: true},
		// The pictures that lead the next keyframe are decoded after it, so
		// each segment ends near half a second short of the plan, whole.
		"mp4, HEVC, no sound":     {name: "l.mp4", video: "libx265", seconds: 20, onlyOpenGOPHs: true, leading: true},
		"mp4, AC-3":               {name: "g.mp4", video: "libx264", audio: "ac3", seconds: 20},
		"mp4, fragmented":         {name: "i.mp4", video: "libx264", audio: "aac", seconds: 20, movflags: "+frag_keyframe+empty_moov"},
		"mp4, start cut off":      {name: "k.mp4", video: "libx264", audio: "aac", seconds: 23, trim: 3},
		"mp4, MP3":                {name: "j.mp4", video: "libx264", audio: "libmp3lame", seconds: 20},
		"mp4, no sound":           {name: "h.mp4", video: "libx264", seconds: 20},
		"mkv":                     {name: "a.mkv", video: "libx264", audio: "aac", seconds: 20},
		"mkv, uneven, E-AC-3":     {name: "b.mkv", video: "libx264", audio: "eac3", keyframesAt: uneven, seconds: 24},
		"mkv, HEVC, picture late": {name: "c.mkv", video: "libx265", audio: "aac", late: 1.5, seconds: 20},
		"ts":                      {name: "a.ts", video: "libx264", audio: "aac", seconds: 20},
		"ts, uneven":              {name: "b.ts", video: "libx264", audio: "aac", keyframesAt: uneven, seconds: 24},
		"ts, clock far from 0":    {name: "i.ts", video: "libx264", audio: "aac", seconds: 20, clock: 80000},
		"ts, clock wrapping":      {name: "j.ts", video: "libx264", audio: "aac", seconds: 20, clock: 95430},
		"ts, picture late":        {name: "c.ts", video: "libx264", audio: "aac", late: 1.5, seconds: 20},
		"ts, HEVC open GOP":       {name: "d.ts", video: "libx265", audio: "aac", seconds: 20, onlyOpenGOPHs: true},
		"ts, AC-3, sound longer":  {name: "e.ts", video: "libx264", audio: "ac3", seconds: 18, audioSeconds: 23},
		"ts, E-AC-3, shorter":     {name: "f.ts", video: "libx264", audio: "eac3", seconds: 20, audioSeconds: 15},
		"ts, MP3":                 {name: "g.ts", video: "libx264", audio: "libmp3lame", seconds: 20},
		"ts, MP2":                 {name: "h.ts", video: "libx264", audio: "mp2", seconds: 20},
	}
}

// The plan of an MPEG-TS original is made in the background once a master
// asks for it: it too counts from the source's start.
func TestAPlanMadeInTheBackgroundCopiesWhole(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	root, file := wholeCopyClips()["ts, picture late"].make(t, ffmpeg)
	h := copyHandler(t, root, file, ffmpeg, ffprobe)
	inPlaceWarms(t)
	if w := get(h, "/api/play/i1/master.m3u8?caps=avc,aac"); w.Code != 200 {
		t.Fatalf("master: %d %q", w.Code, w.Body)
	}
	waitProductions(t, h)
	h.copyWork.Wait()
	h.streamIndexes.jobs.Wait()
	if !copyKept(h, "plan") {
		t.Fatal("the master had no plan made")
	}
	checkWholeCopy(t, h, ffmpeg, ffprobe, file)
}

// countingFFmpeg is ffmpeg, each run of it counted in the file it returns.
func countingFFmpeg(t *testing.T, ffmpeg string) (bin, runs string) {
	t.Helper()
	runs = filepath.Join(t.TempDir(), "runs")
	if err := os.WriteFile(runs, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return fakeBin(t, "ffmpeg", "echo run >> '"+runs+"'\nexec '"+ffmpeg+"' \"$@\""), runs
}

// Every segment of every clip holds what the plan says; it is kept, so that
// asking for it again runs no ffmpeg; and an MP4's copy never runs it.
func TestEveryCopiedSegmentHoldsWhatThePlanSays(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for name, clip := range wholeCopyClips() {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := clip.make(t, ffmpeg)
			t.Cleanup(func() { _ = os.Remove(file) })
			bin, runs := countingFFmpeg(t, ffmpeg)
			h := copyHandler(t, root, file, bin, ffprobe)
			checkWholeCopy(t, h, ffmpeg, ffprobe, file)
			first := lines(t, runs)
			if strings.HasSuffix(file, ".mp4") && first != 0 {
				t.Errorf("an MP4's copy ran ffmpeg %d times", first)
			}
			pl := get(h, "/api/play/i1/copy/index.m3u8")
			for _, s := range plannedSegments(t, pl.Body.String()) {
				if cc := get(h, "/api/play/i1/copy/"+s.uri).Header().Get("Cache-Control"); cc != "public, max-age=3600, immutable" {
					t.Errorf("%s: Cache-Control %q", s.uri, cc)
				}
			}
			get(h, "/api/play/i1/copy/init.mp4")
			if again := lines(t, runs); again != first {
				t.Errorf("asked again, ffmpeg ran %d more times", again-first)
			}
		})
	}
}

// keepPlanFor makes the plan and the init of the copy of the file as it was
// (was) those of the file as it is, none of its segments: an original that
// reads short with no word of it, its size and date the same to the server.
func keepPlanFor(t *testing.T, h *HLSHandler, was os.FileInfo, file string) {
	t.Helper()
	ns, _, err := copyNamespace(file)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Dir(h.cachePath("i1", "copy-"+copyPipelineVersion+"-"+copyStamp(was), "plan"))
	segments, err := filepath.Glob(filepath.Join(old, "[0-9]*"))
	if err != nil || len(segments) == 0 {
		t.Fatalf("no segment was made with the plan: %v", err)
	}
	for _, s := range segments {
		if err := os.Remove(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(old, filepath.Dir(h.cachePath("i1", ns, "plan"))); err != nil {
		t.Fatal(err)
	}
}

// A source that goes bad after its plan was made: the segment the file ends in
// is served and not kept, the ones before it are.
func TestACopiedSegmentOfACutSourceIsServedAndNotKept(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for name, clip := range map[string]madeClip{
		"mp4": {name: "a.mp4", video: "libx264", audio: "aac", seconds: 24, movflags: "+faststart"},
		"ts":  {name: "a.ts", video: "libx264", audio: "aac", seconds: 24},
		"mkv": {name: "a.mkv", video: "libx264", audio: "aac", seconds: 24},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := clip.make(t, ffmpeg)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			pl := get(h, "/api/play/i1/copy/index.m3u8")
			plan := plannedSegments(t, pl.Body.String())
			if len(plan) != 4 {
				t.Fatalf("%d segments: %s", len(plan), pl.Body)
			}
			st, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			// The file ends in its second segment.
			if err := os.Truncate(file, st.Size()*3/8); err != nil {
				t.Fatal(err)
			}
			// An MP4's plan is its index, made anew; the other containers'
			// is kept as for a file that reads short with no word of it.
			if name != "mp4" {
				keepPlanFor(t, h, st, file)
			}
			for i, want := range []struct {
				cc   string
				kept bool
			}{{"public, max-age=3600, immutable", true}, {"no-store", false}} {
				w := get(h, "/api/play/i1/copy/"+plan[i].uri)
				if w.Code != 200 || w.Header().Get("Cache-Control") != want.cc {
					t.Errorf("segment %d: %d, Cache-Control %q; want %q", i, w.Code, w.Header().Get("Cache-Control"), want.cc)
				}
				if got := copyKept(h, strconv.Itoa(i)); got != want.kept {
					t.Errorf("segment %d kept: %v", i, got)
				}
			}
			if w := get(h, "/api/play/i1/copy/"+plan[2].uri); w.Code != http.StatusBadGateway {
				t.Errorf("a segment past the file's end: %d, want 502", w.Code)
			}
		})
	}
}

// Keyframes an edit list puts before the source's start, however many: the
// plan starts at 0 with the last of them.
func TestThePlanOfKeyframesBeforeTheStart(t *testing.T) {
	segs, starts := groupKeyframes([]float64{-10, -3, 1, 5, 8, 14}, 20_000)
	want := []passSegment{{0, 5}, {5, 9}, {14, 6}}
	if !slices.Equal(segs, want) || !slices.Equal(starts, []int{1, 3, 5}) {
		t.Errorf("segments %v starting at %v, want %v at [1 3 5]", segs, starts, want)
	}
}

// A player told another quality loads another master at the same position:
// the copy and the ladder's rung count from the same start, so the picture and
// the sound begin and end within a frame of each other on both.
func TestTheCopyAndTheLadderShareATimeline(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for _, name := range []string{"mp4, index first", "ts", "mkv"} {
		clip := wholeCopyClips()[name]
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := clip.make(t, ffmpeg)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			span := map[string][2]float64{}
			for _, route := range []string{"copy", "medium", "audio/0"} {
				pl := get(h, "/api/play/i1/"+route+"/index.m3u8?q=medium")
				init := get(h, "/api/play/i1/"+route+"/init.mp4?q=medium")
				if pl.Code != 200 || init.Code != 200 {
					t.Fatalf("%s: playlist %d, init %d", route, pl.Code, init.Code)
				}
				joined := append([]byte(nil), init.Body.Bytes()...)
				for _, s := range plannedSegments(t, pl.Body.String()) {
					w := get(h, "/api/play/i1/"+route+"/"+s.uri)
					if w.Code != 200 {
						t.Fatalf("%s %s: %d %q", route, s.uri, w.Code, w.Body)
					}
					joined = append(joined, w.Body.Bytes()...)
				}
				for typ, ps := range packetsOf(t, ffprobe, writeTemp(t, "j.mp4", joined)) {
					first, last := ps[0].pts, ps[0].pts
					for _, p := range ps {
						first, last = min(first, p.pts), max(last, p.pts)
					}
					if route == "copy" {
						typ = "copy " + typ
					}
					span[typ] = [2]float64{first, last}
				}
			}
			for _, typ := range []string{"video", "audio"} {
				c, l := span["copy "+typ], span[typ]
				if math.Abs(c[0]-l[0]) > 0.05 || math.Abs(c[1]-l[1]) > 0.05 {
					t.Errorf("%s: the copy from %.3f to %.3f, the ladder from %.3f to %.3f", typ, c[0], c[1], l[0], l[1])
				}
			}
		})
	}
}

// An MP4's copy while the storage fails a read is answered 502, with nothing
// kept of it, neither the segment nor the file's index, and made once the
// storage is back.
func TestAnMP4CopyOfAFailingStorage(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for name, c := range map[string]struct {
		movflags string
		from     float64 // the share of the file from which reads fail
		indexed  bool    // before they do
		seg      string
	}{
		"under a segment": {"+faststart", 0.5, true, "3"},
		"under its index": {"", 0.9, false, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root, file := madeClip{name: "a.mp4", video: "libx264", audio: "aac", seconds: 24, movflags: c.movflags}.make(t, ffmpeg)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			if c.indexed {
				if w := get(h, "/api/play/i1/copy/index.m3u8"); w.Code != 200 {
					t.Fatalf("playlist: %d", w.Code)
				}
			}
			heal := failStorage(t, file, c.from)
			if w := get(h, "/api/play/i1/copy/"+c.seg+".m4s"); w.Code != http.StatusBadGateway {
				t.Errorf("the storage failing: %d, want 502", w.Code)
			}
			if copyKept(h, c.seg) {
				t.Error("a segment of it is in the cache")
			}
			heal()
			w := get(h, "/api/play/i1/copy/"+c.seg+".m4s")
			if w.Code != 200 || w.Header().Get("Cache-Control") != "public, max-age=3600, immutable" {
				t.Errorf("the storage back: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
			}
		})
	}
}

// The master names the video of the copy by the sample entry its init has: of
// an MP4 hev1 as hev1, and the H.264 profile and level the file has; of an
// MPEG-TS, whose HEVC ffmpeg copies as hvc1, that.
func TestTheMasterNamesTheCopiedVideoAsItsInitDoes(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	enc := allEncoders(t, ffmpeg)
	if !enc["libx264"] || !enc["libx265"] || !enc["aac"] {
		t.Skip("this ffmpeg has no libx264, libx265 or aac")
	}
	for name, c := range map[string]struct {
		file  string
		video []string
		caps  string
		want  *regexp.Regexp
	}{
		"H.264 main 3.0": {"film.mp4", []string{"libx264", "-preset", "veryfast", "-profile:v", "main", "-level", "3.0"}, "avc",
			regexp.MustCompile(`^avc1\.4D[0-9A-F]{2}1E$`)},
		"HEVC hev1": {"film.mp4", []string{"libx265", "-preset", "ultrafast", "-tag:v", "hev1", "-x265-params", "log-level=error"}, "hvc",
			regexp.MustCompile(`^hev1\.`)},
		"HEVC hvc1 10-bit": {"film.mp4", []string{"libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error"}, "hvc",
			regexp.MustCompile(`^hvc1\.2\.`)},
		"HEVC MPEG-TS": {"film.ts", []string{"libx265", "-preset", "ultrafast", "-x265-params", "log-level=error"}, "hvc",
			regexp.MustCompile(`^hvc1\.`)},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			root := t.TempDir()
			file := filepath.Join(root, c.file)
			args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=2",
				"-f", "lavfi", "-i", "sine=duration=2", "-pix_fmt", "yuv420p", "-c:v"}
			run(t, ffmpeg, append(append(args, c.video...), "-c:a", "aac", "-ac", "2", file)...)
			h := copyHandler(t, root, file, ffmpeg, ffprobe)
			// An MPEG-TS's master names the copy once its plan is made.
			if w := get(h, "/api/play/i1/copy/index.m3u8"); w.Code != 200 {
				t.Fatalf("playlist: %d", w.Code)
			}
			master := get(h, "/api/play/i1/master.m3u8?caps="+c.caps+",aac")
			_, variants := copyMaster(master.Body.String())
			_, stamp, err := copyNamespace(file)
			if err != nil {
				t.Fatal(err)
			}
			if len(variants) != 1 || variants[0]["uri"] != "copy/index.m3u8?caps="+c.caps+",aac&o="+stamp {
				t.Fatalf("master: %d %s", master.Code, master.Body)
			}
			video, audio, _ := strings.Cut(variants[0]["CODECS"], ",")
			if !c.want.MatchString(video) || audio != "mp4a.40.2" {
				t.Errorf("CODECS %q", variants[0]["CODECS"])
			}
			init := get(h, "/api/play/i1/copy/init.mp4?caps="+c.caps+",aac")
			if entry, _, _ := strings.Cut(video, "."); init.Code != 200 || !bytes.Contains(init.Body.Bytes(), []byte(entry)) {
				t.Errorf("the init (%d) has no %s entry", init.Code, video)
			}
		})
	}
}
