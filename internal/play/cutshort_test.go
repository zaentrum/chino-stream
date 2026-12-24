package play

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

// failingFile is a source whose reads fail from the byte from on, as a
// storage that fails.
type failingFile struct {
	f    *os.File
	from int64
}

func (f failingFile) eio() error {
	return &fs.PathError{Op: "read", Path: f.f.Name(), Err: syscall.EIO}
}

func (f failingFile) Read(p []byte) (int, error) {
	at, err := f.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if at >= f.from {
		return 0, f.eio()
	}
	return f.f.Read(p[:min(int64(len(p)), f.from-at)])
}

func (f failingFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.from {
		return 0, f.eio()
	}
	n, err := f.f.ReadAt(p[:min(int64(len(p)), f.from-off)], off)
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
	was := openSource
	heal = func() { openSource = was }
	t.Cleanup(heal)
	openSource = func(path string) (sourceFile, error) {
		f, err := os.Open(path)
		if err != nil || path != src {
			return f, err
		}
		return failingFile{f, int64(at * float64(st.Size()))}, nil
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

// copySetup is a handler with a plan of three 6 s segments of an MP4, whose
// fake ffmpeg writes a segment of as many seconds as <state>/seconds says.
func copySetup(t *testing.T) (h *HLSHandler, state string) {
	t.Helper()
	state = t.TempDir()
	initSrc := filepath.Join(mediaDir(t), "hls", "v0", "init.mp4")
	init, err := os.ReadFile(initSrc)
	if err != nil {
		t.Fatal(err)
	}
	for name, seconds := range map[string]float64{"cut": 3, "full": 6} {
		if err := os.WriteFile(filepath.Join(state, name), fmp4Segment(t, init, seconds, name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ffmpeg := sayingFFmpeg(t, state, `
cp '`+initSrc+`' "$out/init.mp4"
if [ -e "$state/short" ] || [ -n "$failing" ]; then cp "$state/cut" "$out/seg_0.m4s"; else cp "$state/full" "$out/seg_0.m4s"; fi`)
	root, src := mediaFile(t, "film.mp4")
	h = copyHandler(t, root, src, ffmpeg,
		probeFFprobe(t, probeJSON("mov,mp4,m4a,3gp,3g2,mj2", "h264", 320, 180, "aac", 2, 800_000)))
	plan := h.cachePath("i1", "copy-"+copyPipelineVersion, "plan")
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
		if statOK(h.cachePath("i1", "copy-"+copyPipelineVersion, seg)) {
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
	if statOK(h.cachePath("i1", "copy-"+copyPipelineVersion, "1")) {
		t.Error("a short segment is in the cache")
	}
	if w := get(h, "/api/play/i1/copy/2.m4s"); w.Code != 200 ||
		w.Header().Get("Cache-Control") != "public, max-age=3600, immutable" {
		t.Errorf("the plan's last segment, short: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	if !statOK(h.cachePath("i1", "copy-"+copyPipelineVersion, "2")) {
		t.Error("the plan's last segment is not in the cache")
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
	if _, err := buildPassPlan(context.Background(), ffprobe, src, 0); !storageError(err) ||
		!strings.HasPrefix(err.Error(), "keyframes: ") {
		t.Errorf("plan: %v, want the keyframes' storage failure", err)
	}
}

// ffprobe says nothing of a failed read at the end of a file, where it takes
// an MPEG-TS's duration from, and reports a shorter one: the server's own
// read there fails the probe.
func TestADurationOfAFailingStorage(t *testing.T) {
	root, src := mediaFile(t, "film.ts")
	_ = root
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	short := probeFFprobe(t, probeJSON("mpegts", "h264", 320, 180, "aac", 2, 800_000))
	plain := fakeBin(t, "ffprobe", `echo 6.061333`)
	if _, err := RunFFprobe(context.Background(), short, src); err != nil {
		t.Fatalf("healthy probe: %v", err)
	}
	if ms, err := probeDurationMs(context.Background(), plain, src); err != nil || ms != 6061 {
		t.Fatalf("healthy duration: %d, %v", ms, err)
	}
	failStorage(t, src, 0.9)
	if _, err := RunFFprobe(context.Background(), short, src); !storageError(err) {
		t.Errorf("probe: %v, want the storage's failure", err)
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
// which a player asks for again; and it is not remembered.
func TestASourceTheStorageFailsIsAnswered502(t *testing.T) {
	captureLog(t)
	root, src := mediaFile(t, "film.ts")
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir(),
		FFprobeBin: probeFFprobe(t, probeJSON("mpegts", "h264", 320, 180, "aac", 2, 800_000))}
	heal := failStorage(t, src, 0.9)
	for _, route := range []string{"master.m3u8", "copy/index.m3u8"} {
		w := get(h, "/api/play/i1/"+route)
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), src) {
			t.Errorf("%s: %d %q, want 502 without the file's path", route, w.Code, w.Body)
		}
	}
	heal()
	if w := get(h, "/api/play/i1/master.m3u8"); w.Code != 200 {
		t.Errorf("storage back: %d %q", w.Code, w.Body)
	}
}

// ffprobe's own words of a failing storage fail its run at exit code 0.
func TestFFprobeSayingTheStorageFailed(t *testing.T) {
	_, src := mediaFile(t, "film.mkv")
	says := `echo '[matroska,webm @ 0x1] Error reading: Input/output error' >&2`
	listing := fakeBin(t, "ffprobe", "cat >/dev/null\nprintf '0.0\\n6.0\\n'\n"+says)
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
		seconds float64
		kept    bool
	}{"0": {5.9, true}, "1": {5.7, false}} {
		if err := os.WriteFile(filepath.Join(state, "cut"), fmp4Segment(t, init, c.seconds, "cut"), 0o644); err != nil {
			t.Fatal(err)
		}
		if w := get(h, "/api/play/i1/copy/"+seg+".m4s"); w.Code != 200 {
			t.Fatalf("segment %s: %d", seg, w.Code)
		}
		if got := statOK(h.cachePath("i1", "copy-"+copyPipelineVersion, seg)); got != c.kept {
			t.Errorf("%v s of 6: kept %v, want %v", c.seconds, got, c.kept)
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
