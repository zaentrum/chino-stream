package play

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// What ffmpeg says, at exit code 0, of a read the storage failed.
const demuxError = "[in#0/matroska,webm @ 0x1] Error during demuxing: Input/output error"

// A read the storage failed is told by the message's end: what ffmpeg says of
// bad data, of a cut file, or of a file whose name holds such words, is not.
func TestStorageMessages(t *testing.T) {
	for _, s := range []string{
		demuxError,
		"[in#0/mpegts @ 0x1] Error during demuxing: Stale file handle",
		"[in#0/mov,mp4,m4a,3gp,3g2,mj2 @ 0x1] Error during demuxing: Connection timed out",
		"[in#0/matroska,webm @ 0x1] Error during demuxing: Transport endpoint is not connected",
		"[vist#0:0/h264 @ 0x1] Task finished with error code: -5 (Input/output error)",
		"Error retrieving a packet from demuxer: Host is down",
		"/media/a.ts: No route to host",
		"/media/a.ts: Network is down",
		"/media/a.ts: Network is unreachable",
		"/media/a.ts: Connection reset by peer",
		"[in#0/matroska,webm @ 0x1] Error during demuxing: Remote I/O error",
		"[in#0/matroska,webm @ 0x1] Error during demuxing: Software caused connection abort",
		"[in#0/matroska,webm @ 0x1] Error during demuxing: Link has been severed",
		// Lines longer than what is kept of one, the second cut as its end
		// arrives: the end is what is kept.
		"/media/" + strings.Repeat("a", 3*maxMessage) + ": Input/output error",
		"/media/" + strings.Repeat("a", 2*maxMessage-len("/media/")-len(": Input/output error")+6) + ": Input/output error",
	} {
		m := &toolMessages{}
		// Written in pieces, the last line not yet ended.
		for i := 0; i < len(s); i += 7 {
			_, _ = m.Write([]byte(s[i:min(i+7, len(s))]))
		}
		if err := m.err(); !errors.Is(err, errStorageRead) || !storageError(err) {
			t.Errorf("%q: %v, want a storage failure", s, err)
		}
		_, _ = m.Write([]byte("\n[h264 @ 0x1] error while decoding MB 8 2\n"))
		if err := m.err(); err == nil {
			t.Errorf("%q: forgotten after the next line", s)
		}
	}
	m := &toolMessages{}
	_, _ = m.Write([]byte(strings.Join([]string{
		"[matroska,webm @ 0x1] File ended prematurely",
		"[matroska,webm @ 0x1] Read error at pos. 123456 (0x1e240)",
		"[mov,mp4,m4a,3gp,3g2,mj2 @ 0x1] stream 1, offset 0x1: partial file",
		"[in#0/mov,mp4,m4a,3gp,3g2,mj2 @ 0x1] corrupt input packet in stream 0",
		"[h264 @ 0x1] Invalid NAL unit size (1 > 2).",
		"[mpegts @ 0x1] max resync size reached, could not find sync byte",
		"Error opening input: Invalid data found when processing input",
		"/media/Host is down.mkv: Invalid data found when processing input",
		"Error opening input file /media/Input/output error.mkv.",
		"[matroska,webm @ 0x1] Unsupported encoding type in /media/Connection timed out (1999)/a.mkv",
		"/media/Part 2: Host is down.mkv: Invalid data found when processing input",
		"[matroska,webm @ 0x1] Unsupported encoding type in /media/Alarm (Connection timed out) 2/a.mkv",
	}, "\n")))
	if err := m.err(); err != nil {
		t.Errorf("bad data and file names: %v, want nothing", err)
	}
}

// failingFile is a source whose reads of the bytes from from to until fail, as
// a storage that fails.
type failingFile struct {
	f           *os.File
	from, until int64
}

func (f failingFile) eio() error {
	return &fs.PathError{Op: "read", Path: f.f.Name(), Err: syscall.EIO}
}

// readable is how much of p a read at the byte at may fill: none within the
// failing bytes, up to them before.
func (f failingFile) readable(p []byte, at int64) []byte {
	switch {
	case at >= f.until:
		return p
	case at >= f.from:
		return nil
	}
	return p[:min(int64(len(p)), f.from-at)]
}

func (f failingFile) Read(p []byte) (int, error) {
	at, err := f.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	q := f.readable(p, at)
	if q == nil {
		return 0, f.eio()
	}
	return f.f.Read(q)
}

func (f failingFile) ReadAt(p []byte, off int64) (int, error) {
	q := f.readable(p, off)
	if q == nil {
		return 0, f.eio()
	}
	n, err := f.f.ReadAt(q, off)
	if err == nil && n < len(p) {
		err = f.eio()
	}
	return n, err
}

func (f failingFile) Seek(offset int64, whence int) (int64, error) { return f.f.Seek(offset, whence) }
func (f failingFile) Close() error                                 { return f.f.Close() }
func (f failingFile) Stat() (os.FileInfo, error)                   { return f.f.Stat() }

// failStorage fails the server's own reads of src from the share at of it on,
// until the returned heal is called.
func failStorage(t *testing.T, src string, at float64) (heal func()) {
	t.Helper()
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	return failBytes(t, src, int64(at*float64(st.Size())), math.MaxInt64)
}

// failBytes fails them from the byte from to until.
func failBytes(t *testing.T, src string, from, until int64) (heal func()) {
	t.Helper()
	was := openSource
	heal = func() { openSource = was }
	t.Cleanup(heal)
	openSource = func(path string) (sourceFile, error) {
		f, err := os.Open(path)
		if err != nil || path != src {
			return f, err
		}
		return failingFile{f, from, until}, nil
	}
	return heal
}

// sayingFFmpeg is a fake ffmpeg whose run does script, then says the storage
// failed a read while <state>/failing is there, and exits 0 either way. In
// script, $out is the folder of the output and $failing says whether it fails.
func sayingFFmpeg(t *testing.T, state, script string) string {
	t.Helper()
	return fakeBin(t, "ffmpeg", `
state='`+state+`'
failing=; [ -e "$state/failing" ] && failing=1
for last; do :; done
out=$(dirname "$last")
`+script+`
[ -z "$failing" ] || echo '`+demuxError+`' >&2
exit 0`)
}

func setFailing(t *testing.T, state string, failing bool) {
	t.Helper()
	path := filepath.Join(state, "failing")
	if !failing {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A subtitle cut by a failed read is answered 502, not to be kept by anyone,
// and made whole once the storage is back.
func TestASubtitleCutByTheStorageIsNotKept(t *testing.T) {
	captureLog(t)
	state := t.TempDir()
	setFailing(t, state, true)
	ffmpeg := sayingFFmpeg(t, state, `
printf 'WEBVTT\n\n00:01.000 --> 00:02.000\none\n\n'
[ -n "$failing" ] || printf '00:03.000 --> 00:04.000\ntwo\n\n'`)
	h := &Handler{FFmpegBin: ffmpeg, CacheDir: t.TempDir()}
	ask := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.serveSubtitleExtract(w, httptest.NewRequest(http.MethodGet, "/sub", nil), "/film.mkv", 0, "i1", "i1#sub:0")
		return w
	}

	w := ask()
	if w.Code != http.StatusBadGateway || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("cut: %d, Cache-Control %q; want 502, no-store", w.Code, w.Header().Get("Cache-Control"))
	}
	if left, _ := filepath.Glob(filepath.Join(h.CacheDir, "*", "*", "*")); len(left) != 0 {
		t.Errorf("kept of a cut subtitle: %v", left)
	}

	setFailing(t, state, false)
	if w := ask(); w.Code != 200 || strings.Count(w.Body.String(), "-->") != 2 {
		t.Errorf("storage back: %d %q, want both cues", w.Code, w.Body)
	}
}

// copiedMP4 is an MP4 as ffmpeg copies a range of a source into: init's video
// track with one keyframe after another from the source's start (cutClock),
// lasting secs, each one's data the tag.
func copiedMP4(t *testing.T, init []byte, tag string, secs ...float64) []byte {
	t.Helper()
	mf, err := mp4.DecodeFile(bytes.NewReader(init))
	if err != nil {
		t.Fatal(err)
	}
	trak, _ := copyTraks(mf.Moov)
	_, media := editOffsets(trak, 0)
	frag, err := mp4.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	timescale := float64(trak.Mdia.Mdhd.Timescale)
	at := uint64(media) + uint64(cutClock*timescale)
	for _, s := range secs {
		dur := uint32(math.Round(s * timescale))
		frag.AddFullSample(mp4.FullSample{Data: []byte(tag), DecodeTime: at,
			Sample: mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: dur, Size: uint32(len(tag))}})
		at += uint64(dur)
	}
	seg := mp4.NewMediaSegment()
	seg.AddFragment(frag)
	buf := bytes.NewBuffer(append([]byte(nil), init...))
	if err := seg.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// copySetup is a handler with a plan of three 6 s segments of an MP4 mp4ff
// cannot read, whose fake ffmpeg copies <state>/full, the three of them, or,
// while <state>/short or <state>/failing is there, <state>/cut: 6 s and 3 s.
func copySetup(t *testing.T) (h *HLSHandler, state string) {
	t.Helper()
	state = t.TempDir()
	init, err := os.ReadFile(filepath.Join(mediaDir(t), "hls", "v0", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	for name, secs := range map[string][]float64{"cut": {6, 3}, "full": {6, 6, 6}} {
		if err := os.WriteFile(filepath.Join(state, name), copiedMP4(t, init, name, secs...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ffmpeg := sayingFFmpeg(t, state, `
if [ -e "$state/once" ]; then rm "$state/once"; cp "$state/cut" "$last"
elif [ -e "$state/short" ] || [ -n "$failing" ]; then cp "$state/cut" "$last"; else cp "$state/full" "$last"; fi`)
	root, src := mediaFile(t, "film.mp4")
	// Without sound, as the copies are.
	h = copyHandler(t, root, src, ffmpeg, probeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264",`+
		`"width":320,"height":180}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"600.0",`+
		`"bit_rate":"800000"}}`))
	ns, _, err := copyNamespace(src)
	if err != nil {
		t.Fatal(err)
	}
	plan := h.cachePath("i1", ns, "plan")
	if err := os.MkdirAll(filepath.Dir(plan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan, []byte(`{"duration_ms":18000,"segments":[{"start":0,"dur":6},{"start":6,"dur":6},`+
		`{"start":12,"dur":6}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return h, state
}

// A copied segment cut by a failed read is answered 502 and not kept, the
// plan's last one too; once the storage is back it is made whole.
func TestACopiedSegmentCutByTheStorageIsNotKept(t *testing.T) {
	captureLog(t)
	h, state := copySetup(t)
	for _, seg := range []string{"0", "2"} {
		setFailing(t, state, true)
		if w := get(h, "/api/play/i1/copy/"+seg+".m4s"); w.Code != http.StatusBadGateway {
			t.Errorf("segment %s cut: %d, want 502", seg, w.Code)
		}
		if copyKept(h, seg) {
			t.Errorf("segment %s cut by the storage is in the cache", seg)
		}
		setFailing(t, state, false)
		if w := get(h, "/api/play/i1/copy/"+seg+".m4s"); w.Code != 200 || !strings.HasSuffix(w.Body.String(), "full") {
			t.Errorf("segment %s, storage back: %d, want the whole one", seg, w.Code)
		}
	}
}

// A copied segment shorter than planned, of which ffmpeg says nothing, is
// served but kept by nobody, unless it is the plan's last.
func TestAShortCopiedSegmentIsServedAndNotKept(t *testing.T) {
	captureLog(t)
	h, state := copySetup(t)
	if err := os.WriteFile(filepath.Join(state, "short"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w := get(h, "/api/play/i1/copy/1.m4s")
	if w.Code != 200 || !strings.HasSuffix(w.Body.String(), "cut") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("short segment: %d, Cache-Control %q; want it served, no-store", w.Code, w.Header().Get("Cache-Control"))
	}
	if copyKept(h, "1") {
		t.Error("a short segment is in the cache")
	}
	init, err := os.ReadFile(filepath.Join(mediaDir(t), "hls", "v0", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "cut"), copiedMP4(t, init, "cut", 6, 6, 3), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := get(h, "/api/play/i1/copy/2.m4s"); w.Code != 200 ||
		w.Header().Get("Cache-Control") != "public, max-age=3600, immutable" {
		t.Errorf("the plan's last segment, short: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	if !copyKept(h, "2") {
		t.Error("the plan's last segment is not in the cache")
	}
}

// A copy of a range that does not hold the segment's keyframe (a seek that
// landed past it) is made again from further back.
func TestARangeWithoutTheKeyframeIsCopiedAgain(t *testing.T) {
	captureLog(t)
	h, state := copySetup(t)
	if w := get(h, "/api/play/i1/copy/init.mp4"); w.Code != 200 {
		t.Fatalf("init: %d", w.Code)
	}
	if err := os.WriteFile(filepath.Join(state, "once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if w := get(h, "/api/play/i1/copy/2.m4s"); w.Code != 200 || !strings.HasSuffix(w.Body.String(), "full") {
		t.Errorf("%d, want the segment of the second copy", w.Code)
	}
}

// windowSetup is a handler whose fake ffmpeg does script for a video window
// of a 60 s source, with $state/init and the segments $state/full and
// $state/cut (6 s and 3 s) to copy from.
func windowSetup(t *testing.T, script string) (h *HLSHandler, src *source, state string) {
	t.Helper()
	state = t.TempDir()
	initSrc := filepath.Join(mediaDir(t), "hls", "v0", "init.mp4")
	init, err := os.ReadFile(initSrc)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"init": init, "cut": fmp4Segment(t, init, 3, "cut"),
		"full": fmp4Segment(t, init, segmentSec, "full")} {
		if err := os.WriteFile(filepath.Join(state, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, file := mediaFile(t, "film.mkv")
	h = &HLSHandler{Catalog: fakeKatalog(t, file), MediaRoot: root, FFmpegBin: sayingFFmpeg(t, state, `
cp "$state/init" "$out/init.mp4"
`+script), CacheDir: t.TempDir()}
	t.Cleanup(func() { waitProductions(t, h) })
	return h, &source{key: "i1", file: file, probe: &Probe{VideoCodec: "hevc", Width: 1920, Height: 1080, DurationMs: 60_000}}, state
}

func (h *HLSHandler) wantWindow(t *testing.T, src *source, seg int) error {
	t.Helper()
	return h.ensureVideoWindow(context.Background(), src, "high", QualityLadder["high"], 0, seg, 0)
}

// Of a window a failed read cut, the whole segments before the cut are
// installed and the cut one is not: the request for it fails, and it is made
// once the storage is back.
func TestAWindowCutByTheStorage(t *testing.T) {
	captureLog(t)
	h, src, state := windowSetup(t, `
cp "$state/full" "$out/seg_0.m4s"; cp "$state/full" "$out/seg_1.m4s"
while [ ! -e "$state/go" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.01; done
if [ -n "$failing" ]; then cp "$state/cut" "$out/seg_2.m4s"; else cp "$state/full" "$out/seg_2.m4s"; fi`)
	setFailing(t, state, true)
	got := make(chan error, 1)
	go func() { got <- h.wantWindow(t, src, 2) }()
	// The storage fails once the two whole segments are installed.
	for deadline := time.Now().Add(10 * time.Second); !statOK(h.cachePath("i1", "high", "1")); {
		if time.Now().After(deadline) {
			t.Fatal("the whole segments are not installed while the run goes on")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(state, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := <-got
	if !errors.Is(err, errStorageRead) {
		t.Fatalf("the cut segment: %v, want the storage's failure", err)
	}
	w := httptest.NewRecorder()
	windowError(w, err, "segment")
	if w.Code != http.StatusBadGateway {
		t.Errorf("answered %d, want 502", w.Code)
	}
	waitProductions(t, h)
	if statOK(h.cachePath("i1", "high", "2")) {
		t.Error("the cut segment is in the cache")
	}
	if !statOK(h.cachePath("i1", "high", "1")) {
		t.Error("the whole segment before the cut is not in the cache")
	}
	setFailing(t, state, false)
	if err := h.wantWindow(t, src, 2); err != nil {
		t.Fatalf("storage back: %v", err)
	}
	if b, _ := os.ReadFile(h.cachePath("i1", "high", "2")); !strings.HasSuffix(string(b), "full") {
		t.Error("storage back: segment 2 is not the whole one")
	}
}

// A short segment is not installed while ffmpeg runs: it may be what a cut
// left, which the run has yet to say.
func TestAShortSegmentWaitsForTheRunToEnd(t *testing.T) {
	captureLog(t)
	h, src, state := windowSetup(t, `
cp "$state/cut" "$out/seg_0.m4s"
while [ ! -e "$state/go" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.01; done`)
	setFailing(t, state, true)
	got := make(chan error, 1)
	go func() { got <- h.wantWindow(t, src, 0) }()
	select {
	case err := <-got:
		t.Fatalf("answered with the run going on: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	for _, leaf := range []string{"0", "init"} {
		if statOK(h.cachePath("i1", "high", leaf)) {
			t.Errorf("%s installed while the run goes on", leaf)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-got; !errors.Is(err, errStorageRead) {
		t.Fatalf("after the run: %v, want the storage's failure", err)
	}
	if statOK(h.cachePath("i1", "high", "0")) {
		t.Error("the cut segment is in the cache")
	}
}

// Nothing more of a run is installed once it has said the storage failed,
// a segment of the full length neither.
func TestNothingIsInstalledAfterTheStorageFailed(t *testing.T) {
	captureLog(t)
	h, src, state := windowSetup(t, `
cp "$state/full" "$out/seg_0.m4s"
while [ ! -e "$state/first" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.01; done
echo '`+demuxError+`' >&2
sleep 0.3
cp "$state/full" "$out/seg_1.m4s"
sleep 0.3`)
	if err := h.wantWindow(t, src, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "first"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.wantWindow(t, src, 1); !errors.Is(err, errStorageRead) {
		t.Fatalf("segment 1: %v, want the storage's failure", err)
	}
	if statOK(h.cachePath("i1", "high", "1")) {
		t.Error("a segment written after the failure is in the cache")
	}
}

// A run that ends well and says nothing of the storage keeps its short
// segment: the last of a source, or one its picture or sound ends in.
func TestAShortSegmentOfAGoodRunIsKept(t *testing.T) {
	captureLog(t)
	h, src, _ := windowSetup(t, `cp "$state/full" "$out/seg_0.m4s"; cp "$state/cut" "$out/seg_1.m4s"`)
	if err := h.wantWindow(t, src, 1); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(h.cachePath("i1", "high", "1")); !strings.HasSuffix(string(b), "cut") {
		t.Error("the short segment of a good run is not in the cache")
	}
}

// A good run that made no segment still leaves its init.
func TestAGoodRunWithoutSegmentsLeavesItsInit(t *testing.T) {
	captureLog(t)
	h, src, _ := windowSetup(t, `:`)
	if err := h.wantWindow(t, src, 0); err == nil {
		t.Fatal("a segment out of a run that made none")
	}
	waitProductions(t, h)
	if !statOK(h.cachePath("i1", "high", "init")) {
		t.Error("the init of a good run is not in the cache")
	}
}

// The keyframes of a source the storage fails a read of are no list: ffprobe
// is fed by the server, whose failed read is the error.
func TestKeyframesOfAFailingStorage(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	src := filepath.Join(t.TempDir(), "film.mkv")
	run(t, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=40",
		"-c:v", "mpeg4", "-g", "50", src)
	whole, err := probeKeyframes(context.Background(), ffprobe, src, 0)
	if err != nil || len(whole) != 20 {
		t.Fatalf("healthy: %d keyframes, %v; want 20", len(whole), err)
	}
	for _, rate := range []int64{0, 64 << 20} {
		heal := failStorage(t, src, 0.5)
		kf, err := probeKeyframes(context.Background(), ffprobe, src, rate)
		if !storageError(err) {
			t.Errorf("rate %d: %d keyframes, %v; want the storage's failure", rate, len(kf), err)
		}
		heal()
	}
}

// An MP4 with its index behind its media lists nothing through a pipe: it is
// read by its path.
func TestKeyframesOfAnMP4WithItsIndexLast(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	src := filepath.Join(t.TempDir(), "film.mp4")
	run(t, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=40",
		"-c:v", "mpeg4", "-g", "50", src)
	kf, err := probeKeyframes(context.Background(), ffprobe, src, 0)
	if err != nil || len(kf) != 20 {
		t.Fatalf("%d keyframes, %v; want 20", len(kf), err)
	}
	// The index unreadable: mp4ff's failed read is the plan's error, ffprobe
	// is not asked to list what it can.
	failStorage(t, src, 0.5)
	if _, err := buildPassPlan(context.Background(), ffprobe, src, 0, 0); !storageError(err) ||
		!strings.HasPrefix(err.Error(), "keyframes: ") {
		t.Errorf("plan: %v, want the keyframes' storage failure", err)
	}
}

// ffprobe says nothing of a failed read at the end of a file, where it takes
// an MPEG-TS's duration from, and reports a shorter one: the server's own
// read there finds it. The probe is then one not to keep, and the duration
// of a plan, which is kept, is refused.
func TestADurationOfAFailingStorage(t *testing.T) {
	captureLog(t)
	_, src := mediaFile(t, "film.ts")
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	short := probeFFprobe(t, probeJSON("mpegts", "h264", 320, 180, "aac", 2, 800_000))
	plain := fakeBin(t, "ffprobe", `echo 6.061333`)
	if p, err := RunFFprobe(context.Background(), short, src); err != nil || p.unkept {
		t.Fatalf("healthy probe: %v, unkept %v", err, p.unkept)
	}
	if ms, err := probeDurationMs(context.Background(), plain, src); err != nil || ms != 6061 {
		t.Fatalf("healthy duration: %d, %v", ms, err)
	}
	failStorage(t, src, 0.9)
	if p, err := RunFFprobe(context.Background(), short, src); err != nil || !p.unkept {
		t.Errorf("probe: %v, unkept %v; want a probe that is not kept", err, p.unkept)
	}
	if ms, err := probeDurationMs(context.Background(), plain, src); !storageError(err) {
		t.Errorf("duration: %d, %v; want the storage's failure", ms, err)
	}
}

// Where the container states its duration, an end that cannot be read refuses
// nothing: the title plays up to there.
func TestAnUnreadableEndOfAContainerWithItsDuration(t *testing.T) {
	probing := probeFFprobe(t, probeJSON("matroska,webm", "h264", 320, 180, "aac", 2, 800_000))
	for _, name := range []string{"film.mkv", "film.MP4"} {
		_, src := mediaFile(t, name)
		if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
		failStorage(t, src, 0.5)
		if _, err := RunFFprobe(context.Background(), probing, src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A source the storage fails as it is probed is answered 502, as a failed run,
// which a player asks for again; and it is not remembered. ffprobe ends with
// exit code 1 of a storage that is away from the start.
func TestASourceTheStorageFailsIsAnswered502(t *testing.T) {
	captureLog(t)
	root, src := mediaFile(t, "film.mkv")
	state := t.TempDir()
	setFailing(t, state, true)
	ffprobe := fakeBin(t, "ffprobe", `
[ ! -e '`+state+`/failing' ] || { echo '`+src+`: Input/output error' >&2; exit 1; }
echo '`+probeJSON("matroska,webm", "mpeg2video", 320, 180, "aac", 2, 800_000)+`'`)
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir(), FFprobeBin: ffprobe}
	ph := &Handler{Catalog: h.Catalog, MediaRoot: root, CacheDir: h.CacheDir, FFprobeBin: ffprobe}
	for route, w := range map[string]*httptest.ResponseRecorder{
		"master.m3u8":     get(h, "/api/play/i1/master.m3u8"),
		"copy/index.m3u8": get(h, "/api/play/i1/copy/index.m3u8"),
		"info":            getPlay(ph, "/api/play/i1/info"),
	} {
		if w.Code != http.StatusBadGateway || w.Body.String() != "source read failed\n" {
			t.Errorf("%s: %d %q, want 502 source read failed", route, w.Code, w.Body)
		}
	}
	setFailing(t, state, false)
	if w := get(h, "/api/play/i1/master.m3u8"); w.Code != 200 {
		t.Errorf("storage back: %d %q", w.Code, w.Body)
	}
}

// ffprobe's own words of a failing storage fail its run at exit code 0.
func TestFFprobeSayingTheStorageFailed(t *testing.T) {
	_, src := mediaFile(t, "film.mkv")
	says := `echo '[matroska,webm @ 0x1] Error reading: Input/output error' >&2`
	listing := fakeBin(t, "ffprobe", "cat >/dev/null\nprintf 'pts_time=0.0|size=1|flags=K__\\npts_time=6.0|size=1|flags=K__\\n'\n"+says)
	if kf, err := probeKeyframes(context.Background(), listing, src, 0); !errors.Is(err, errStorageRead) {
		t.Errorf("keyframes: %v, %v", kf, err)
	}
	timing := fakeBin(t, "ffprobe", "echo 60.0\n"+says)
	if ms, err := probeDurationMs(context.Background(), timing, src); !errors.Is(err, errStorageRead) {
		t.Errorf("duration: %d, %v", ms, err)
	}
	probing := fakeBin(t, "ffprobe", `echo '{"streams":[],"format":{}}'`+"\n"+says)
	if _, err := RunFFprobe(context.Background(), probing, src); !errors.Is(err, errStorageRead) {
		t.Errorf("probe: %v", err)
	}
}

// A run of ffprobe that fails of a storage that fails says so as much as one
// that ends well: its failure is the storage's, and the keyframes are not
// listed again by the file's path.
func TestAFailedFFprobeSayingTheStorageFailed(t *testing.T) {
	_, src := mediaFile(t, "film.mkv")
	runs := filepath.Join(t.TempDir(), "runs")
	fails := func(words string) string {
		return fakeBin(t, "ffprobe", "cat >/dev/null\necho run >> '"+runs+"'\necho 'film.mkv: "+words+"' >&2\nexit 1")
	}
	for words, storage := range map[string]bool{"Input/output error": true, "Invalid data found when processing input": false} {
		bin := fails(words)
		if _, err := RunFFprobe(context.Background(), bin, src); err == nil || errors.Is(err, errStorageRead) != storage {
			t.Errorf("%s: probe: %v", words, err)
		}
		if _, err := probeDurationMs(context.Background(), bin, src); err == nil || errors.Is(err, errStorageRead) != storage {
			t.Errorf("%s: duration: %v", words, err)
		}
		if err := os.Remove(runs); err != nil {
			t.Fatal(err)
		}
		if _, err := probeKeyframes(context.Background(), bin, src, 0); err == nil || errors.Is(err, errStorageRead) != storage {
			t.Errorf("%s: keyframes: %v", words, err)
		}
		if want, got := map[bool]int{true: 1, false: 2}[storage], lines(t, runs); got != want {
			t.Errorf("%s: the keyframes were listed %d times, want %d", words, got, want)
		}
	}
}

// Of an MP4 whose index, at its end, the storage does not give, ffprobe says
// only that there is none: the server's own read of the end tells a storage
// that fails from a file that is damaged.
func TestAProbeThatFailsWithoutSayingWhy(t *testing.T) {
	_, src := mediaFile(t, "film.mp4")
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	says := "echo '[mov,mp4,m4a,3gp,3g2,mj2 @ 0x1] moov atom not found' >&2\nexit 1"
	bin := fakeBin(t, "ffprobe", says)
	if _, err := RunFFprobe(context.Background(), bin, src); err == nil || errors.Is(err, errStorageRead) {
		t.Errorf("a damaged file: %v", err)
	}
	failStorage(t, src, 0.5)
	if _, err := RunFFprobe(context.Background(), bin, src); !errors.Is(err, errStorageRead) {
		t.Errorf("the end unreadable: %v, want the storage's failure", err)
	}
	// A run that hung until it was killed is followed by no read of the
	// server's, which could hang as well.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := RunFFprobe(ctx, fakeBin(t, "ffprobe", "exec sleep 5"), src); err == nil || errors.Is(err, errStorageRead) {
		t.Errorf("a killed run: %v", err)
	}
}

// lines is how many lines the file at path has: a fake's runs.
func lines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// Each way a storage fails a read of the server's own is one, and a file that
// is not there or not to be read is none.
func TestStorageErrnos(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EIO, syscall.ESTALE, syscall.ENOTCONN, syscall.ETIMEDOUT,
		syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.ENETDOWN, syscall.ENETUNREACH, syscall.ECONNRESET,
		syscall.Errno(121), syscall.ECONNABORTED, syscall.ENOLINK} {
		if !storageError(&fs.PathError{Op: "read", Path: "f", Err: errno}) {
			t.Errorf("%d (%v) is not a storage failure", errno, errno)
		}
	}
	for _, errno := range []syscall.Errno{syscall.ENOENT, syscall.EACCES, syscall.EPERM, syscall.EISDIR} {
		if storageError(&fs.PathError{Op: "open", Path: "f", Err: errno}) {
			t.Errorf("%v is taken for a storage failure", errno)
		}
	}
}

// The end of a file is read where its duration comes from it, and there only:
// the last 256 KiB of it, and a file that cannot be opened for it counts.
func TestWhereTheEndIsRead(t *testing.T) {
	sized := func(name string) string {
		_, src := mediaFile(t, name)
		if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
		return src
	}
	for name, read := range map[string]bool{"a.mkv": false, "a.webm": false, "a.mp4": false, "a.m4v": false,
		"a.mov": false, "a.avi": false, "a.MKV": false, "a.ts": true, "a.m2ts": true, "a.mpg": true} {
		src := sized(name)
		failStorage(t, src, 0.5)
		if err := endReadable(src); storageError(err) != read || !read && err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Bad 200 KiB before the end, readable again after: the duration's
	// packets may lie that far in.
	src := sized("b.ts")
	failBytes(t, src, 1<<20-200<<10, 1<<20-100<<10)
	if err := endReadable(src); !errors.Is(err, errStorageRead) {
		t.Errorf("unreadable 200 KiB before the end: %v", err)
	}
	was := openSource
	t.Cleanup(func() { openSource = was })
	openSource = func(path string) (sourceFile, error) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
	}
	if err := endReadable(src); !errors.Is(err, errStorageRead) {
		t.Errorf("a file that cannot be opened: %v", err)
	}
}

// The background build of a plan reads the file at its rate, through the pipe,
// only: a listing of nothing is not tried again by the file's path.
func TestABackgroundListingIsNotTriedByPath(t *testing.T) {
	_, src := mediaFile(t, "film.mp4")
	for rate, want := range map[int64]int{64 << 20: 1, 0: 2} {
		runs := filepath.Join(t.TempDir(), "runs")
		listing := fakeBin(t, "ffprobe", "cat >/dev/null\necho run >> '"+runs+"'")
		if kf, err := probeKeyframes(context.Background(), listing, src, rate); err != nil || len(kf) != 0 {
			t.Fatalf("rate %d: %v, %v", rate, kf, err)
		}
		if got := lines(t, runs); got != want {
			t.Errorf("rate %d: %d runs, want %d", rate, got, want)
		}
	}
}

// installerSetup is the installer of a video window whose run has written its
// init and nothing else, counting what it says it installed.
func installerSetup(t *testing.T) (wi *windowInstaller, init []byte, installs *int) {
	t.Helper()
	init, err := os.ReadFile(filepath.Join(mediaDir(t), "hls", "v0", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	installs = new(int)
	wi = &windowInstaller{h: &HLSHandler{CacheDir: t.TempDir()}, tmpDir: t.TempDir(), key: "i1", quality: "high",
		said: &toolMessages{}, installed: func() { *installs++ }}
	writeRun(t, wi, "init.mp4", init)
	return wi, init, installs
}

func writeRun(t *testing.T, wi *windowInstaller, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wi.tmpDir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// While a run goes on, a segment as long as the grid's, a video or audio frame
// short of it included (5.964 s at 23.976 frames a second), is installed; a
// shorter one waits for the run to end, and is said to wait once.
func TestWhichSegmentsAreInstalledWhileTheRunGoesOn(t *testing.T) {
	for seconds, whole := range map[float64]bool{6: true, 5.964: true, 5.81: true, 5.7: false, 3: false} {
		wi, init, installs := installerSetup(t)
		writeRun(t, wi, "seg_0.m4s", fmp4Segment(t, init, seconds, "seg"))
		for range 3 {
			if err := wi.install(false); err != nil {
				t.Fatal(err)
			}
		}
		if got := statOK(wi.h.cachePath("i1", "high", "0")); got != whole {
			t.Errorf("%v s: installed %v, want %v", seconds, got, whole)
		}
		// The init and the segment, or the segment's wait alone.
		if want := map[bool]int{true: 2, false: 1}[whole]; *installs != want {
			t.Errorf("%v s: %d times said, want %d", seconds, *installs, want)
		}
	}
}

// An init ffmpeg is still writing names no track: the segment is not judged by
// it, and is installed once the init is whole.
func TestAHalfWrittenInit(t *testing.T) {
	wi, init, _ := installerSetup(t)
	writeRun(t, wi, "seg_0.m4s", fmp4Segment(t, init, segmentSec, "seg"))
	writeRun(t, wi, "init.mp4", init[:20])
	if err := wi.install(false); err != nil {
		t.Fatal(err)
	}
	if statOK(wi.h.cachePath("i1", "high", "0")) {
		t.Fatal("installed by half an init")
	}
	writeRun(t, wi, "init.mp4", init)
	if err := wi.install(false); err != nil {
		t.Fatal(err)
	}
	if !statOK(wi.h.cachePath("i1", "high", "0")) {
		t.Error("not installed once the init is whole")
	}
}

// A run whose first segment waits for its end goes on when the request that
// waits for it gives up: the next one finds it, and no run is started anew.
func TestAHeldSegmentKeepsItsRun(t *testing.T) {
	captureLog(t)
	h, src, state := windowSetup(t, `
echo run >> "$state/runs"
cp "$state/cut" "$out/seg_0.m4s"
echo x > "$state/wrote"
while [ ! -e "$state/go" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.01; done`)
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { got <- h.ensureVideoWindow(ctx, src, "high", QualityLadder["high"], 0, 0, 0) }()
	for deadline := time.Now().Add(10 * time.Second); !statOK(filepath.Join(state, "wrote")); {
		if time.Now().After(deadline) {
			t.Fatal("the run wrote no segment")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // the installer looks every installPoll
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("the request given up: %v", err)
	}
	if err := os.WriteFile(filepath.Join(state, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.wantWindow(t, src, 0); err != nil {
		t.Fatal(err)
	}
	if n := lines(t, filepath.Join(state, "runs")); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
}

// A copied segment a frame short of the plan is kept; one shorter is not.
func TestHowShortACopiedSegmentMayBe(t *testing.T) {
	captureLog(t)
	h, state := copySetup(t)
	init, err := os.ReadFile(filepath.Join(mediaDir(t), "hls", "v0", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "short"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for seg, c := range map[string]struct {
		secs []float64
		kept bool
	}{"0": {[]float64{5.9}, true}, "1": {[]float64{6, 5.7}, false}} {
		if err := os.WriteFile(filepath.Join(state, "cut"), copiedMP4(t, init, "cut", c.secs...), 0o644); err != nil {
			t.Fatal(err)
		}
		if w := get(h, "/api/play/i1/copy/"+seg+".m4s"); w.Code != 200 {
			t.Fatalf("segment %s: %d", seg, w.Code)
		}
		if got := copyKept(h, seg); got != c.kept {
			t.Errorf("%v s of 6: kept %v, want %v", c.secs[len(c.secs)-1], got, c.kept)
		}
	}
}

// A run the storage failed is not one of the window's: however long the outage,
// its requests are answered 502, never that the window is given up, and it is
// made as soon as the storage is back. ffmpeg's exit code does not matter.
func TestAStorageOutageIsNotCounted(t *testing.T) {
	for name, exit := range map[string]string{"exit code 0": "", "exit code 1": `
[ -z "$failing" ] || { echo '` + demuxError + `' >&2; exit 1; }`} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			h, src, state := windowSetup(t, exit+`
echo run >> "$state/runs"
if [ -n "$failing" ]; then cp "$state/cut" "$out/seg_0.m4s"; else cp "$state/full" "$out/seg_0.m4s"; fi`)
			now := time.Now()
			h.windowFails.now = func() time.Time { return now }
			setFailing(t, state, true)
			for i := range 2 * maxWindowAttempts {
				err := h.wantWindow(t, src, 0)
				w := httptest.NewRecorder()
				windowError(w, err, "segment")
				if !errors.Is(err, errStorageRead) || w.Code != http.StatusBadGateway {
					t.Fatalf("request %d: %d %v, want 502 of the storage", i, w.Code, err)
				}
				waitProductions(t, h)
				now = now.Add(storagePause)
			}
			setFailing(t, state, false)
			if err := h.wantWindow(t, src, 0); err != nil {
				t.Fatalf("storage back: %v", err)
			}
		})
	}
}

// The runs of a window the storage fails are storagePause apart, however fast
// its requests come.
func TestRunsOfAFailingStorageArePaused(t *testing.T) {
	captureLog(t)
	h, src, state := windowSetup(t, `
echo run >> "$state/runs"
cp "$state/cut" "$out/seg_0.m4s"`)
	setFailing(t, state, true)
	start := time.Now()
	for range 2 {
		if err := h.wantWindow(t, src, 0); !errors.Is(err, errStorageRead) {
			t.Fatalf("%v, want the storage's failure", err)
		}
		waitProductions(t, h)
	}
	if took := time.Since(start); took < storagePause {
		t.Errorf("two runs within %s", took)
	}
	if n := lines(t, filepath.Join(state, "runs")); n != 2 {
		t.Errorf("%d runs, want 2", n)
	}
	// The record of the pause is dropped once it is over.
	now := time.Now()
	h.windowFails.now = func() time.Time { return now }
	h.windowFails.storageFailed("i1/high/1")
	h.windowFails.prune()
	if h.windowFails.pause("i1/high/1") != storagePause {
		t.Error("a pause under way is forgotten")
	}
	now = now.Add(storagePause)
	h.windowFails.prune()
	if len(h.windowFails.unread) != 0 {
		t.Errorf("records of pauses long over: %v", h.windowFails.unread)
	}
}

// failStat fails the stat of the original src, as a storage that is away.
func failStat(t *testing.T, src string) {
	t.Helper()
	was := statSource
	t.Cleanup(func() { statSource = was })
	statSource = func(path string) (os.FileInfo, error) {
		if path == src {
			return nil, &fs.PathError{Op: "stat", Path: path, Err: syscall.EIO}
		}
		return was(path)
	}
}

// An original the storage cannot be asked about is not a missing one: with no
// package to play the answer is 502, which a player asks for again, and not
// the 404 that says the title was removed - one outside the media root the
// same, and one whose package cannot be read either.
func TestAnOriginalTheStorageCannotStatIsAnswered502(t *testing.T) {
	captureLog(t)
	root, src := mediaFile(t, "film.mkv")
	for _, file := range []string{src, "/elsewhere/film.mkv"} {
		failStat(t, file)
		h := &HLSHandler{Catalog: fakeKatalog(t, file), MediaRoot: root, CacheDir: t.TempDir()}
		if w := get(h, "/api/play/i1/master.m3u8"); w.Code != http.StatusBadGateway || w.Body.String() != "source read failed\n" {
			t.Errorf("%s: master: %d %q", file, w.Code, w.Body)
		}
	}
	ph := &Handler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir()}
	for _, route := range []string{"info", "subtitles/0.vtt"} {
		if w := getPlay(ph, "/api/play/i1/"+route); w.Code != http.StatusBadGateway || w.Body.String() != "source read failed\n" {
			t.Errorf("%s: %d %q", route, w.Code, w.Body)
		}
	}

	// With a package that can be read the title plays from it, as with no
	// original; with one that cannot, 502 still.
	l := stageLibrary(t)
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, Packages: l.packages, CacheDir: t.TempDir()}
	ph.Packages, ph.HLS = l.packages, h
	if w := get(h, "/api/play/"+libItem+"/master.m3u8?caps=avc,aac"); w.Code != 200 {
		t.Errorf("master from the package: %d %q", w.Code, w.Body)
	}
	if w := getPlay(ph, "/api/play/"+libItem+"/info?caps=avc,aac"); w.Code != 200 {
		t.Errorf("info from the package: %d %q", w.Code, w.Body)
	}
	gone := stageLibrary(t)
	for _, v := range []string{libNew, libOld} {
		if err := os.Remove(filepath.Join(gone.version(v), ".complete")); err != nil {
			t.Fatal(err)
		}
	}
	h.Packages, ph.Packages = gone.packages, gone.packages
	for name, w := range map[string]*httptest.ResponseRecorder{
		"master": get(h, "/api/play/"+libItem+"/master.m3u8?caps=avc,aac"),
		"info":   getPlay(ph, "/api/play/"+libItem+"/info?caps=avc,aac"),
	} {
		if w.Code != http.StatusBadGateway || w.Body.String() != "source read failed\n" {
			t.Errorf("%s, no package to read: %d %q", name, w.Code, w.Body)
		}
	}
}

// A probe the storage failed a read of the file's end under answers its
// request, the title playing as far as it was read, and is not kept.
func TestAProbeWithAnUnreadableEndIsNotKept(t *testing.T) {
	captureLog(t)
	root, src := mediaFile(t, "film.ts")
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir(),
		FFprobeBin: fakeBin(t, "ffprobe", "echo run >> '"+runs+"'\necho '"+
			probeJSON("mpegts", "mpeg2video", 320, 180, "aac", 2, 800_000)+"'")}
	heal := failStorage(t, src, 0.9)
	ask := func(want int) {
		t.Helper()
		if w := get(h, "/api/play/i1/master.m3u8"); w.Code != 200 {
			t.Fatalf("%d %q", w.Code, w.Body)
		}
		if got := lines(t, runs); got != want {
			t.Errorf("%d probes, want %d", got, want)
		}
	}
	ask(1)
	ask(2)
	heal()
	ask(3)
	ask(3)
}

// No answer names a file: the reason goes to the log.
func TestNoAnswerNamesAFile(t *testing.T) {
	captureLog(t)
	const file = "/srv/media/A Film/film.mkv"
	for _, c := range []struct {
		err  error
		want string
	}{
		{errNotPlayable, errNotPlayable.Error()},
		{errExtraNotFound, "extra not found"},
		{fmt.Errorf("asset path %q is %w %q", file, errOutsideRoots, "/srv/other"), outsideRootsAnswer},
		{&fs.PathError{Op: "stat", Path: file, Err: syscall.ENOENT}, "source unavailable"},
	} {
		w := httptest.NewRecorder()
		sourceError(w, c.err)
		if w.Code != http.StatusNotFound || w.Body.String() != c.want+"\n" {
			t.Errorf("%v: %d %q, want 404 %q", c.err, w.Code, w.Body, c.want)
		}
	}

	root, src := mediaFile(t, "film.mkv")
	bad := fakeBin(t, "ffprobe", "echo '"+src+": Invalid data found when processing input' >&2\nexit 1")
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir(), FFprobeBin: bad}
	if w := get(h, "/api/play/i1/master.m3u8"); w.Code != http.StatusNotFound || w.Body.String() != "source unavailable\n" {
		t.Errorf("master of a damaged file: %d %q", w.Code, w.Body)
	}
	ph := &Handler{Catalog: h.Catalog, MediaRoot: root, CacheDir: h.CacheDir, FFprobeBin: bad}
	if w := getPlay(ph, "/api/play/i1/info"); w.Code != http.StatusBadGateway || w.Body.String() != "probe failed\n" {
		t.Errorf("info of a damaged file: %d %q", w.Code, w.Body)
	}

	// A packaged file that cannot be read: a folder stands for one.
	dir := t.TempDir()
	for name, serve := range map[string]func(http.ResponseWriter, *http.Request){
		"a segment": func(w http.ResponseWriter, r *http.Request) {
			servePackagedStaticTimed(w, r, dir, nil, "video/iso.segment", "segment not found")
		},
		"an init asked by version": func(w http.ResponseWriter, r *http.Request) { serveInitSegment(w, r, dir, nil) },
	} {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest(http.MethodGet, "/x?init=1", nil))
		if w.Code != http.StatusInternalServerError || w.Body.String() != "read failed\n" {
			t.Errorf("%s: %d %q", name, w.Code, w.Body)
		}
	}
}
