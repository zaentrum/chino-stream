package play

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// Quality describes one rung of the adaptive ladder. The HLS fallback runs it
// for transcode and remux alike. Name is the q value a client asks for the rung
// with; what the rung is called is the frame it encodes from a given source,
// named by the fixed table (onTheFlyName, qualityname.go).
type Quality struct {
	Name  string // "high" | "medium" | "low"
	CRF   string // x264 quality (lower = better)
	Audio string // AAC bitrate
	Scale string // -vf scale expression, empty = no resize
}

var QualityLadder = map[string]Quality{
	"high":   {Name: "high", CRF: "23", Audio: "192k", Scale: ""},
	"medium": {Name: "medium", CRF: "26", Audio: "128k", Scale: "scale=-2:720"},
	"low":    {Name: "low", CRF: "28", Audio: "96k", Scale: "scale=-2:480"},
}

func ResolveQuality(q string) Quality {
	if v, ok := QualityLadder[q]; ok {
		return v
	}
	return QualityLadder["high"]
}

// BuildEmbeddedSubtitleFFmpeg extracts the Nth subtitle stream (per-kind
// ordinal — `0:s:N`) into WebVTT and writes to stdout. WebVTT is the
// HTML5 <track> native format so the browser can mount the result as a
// caption track with no further conversion.
//
// startSec mirrors the video's `-ss` input seek: when the player
// requests `?t=<sec>` (after a quality switch or resume), ffmpeg shifts
// cue timestamps so the first cue emitted is relative to t=0 of the
// trimmed output. Without this, cues for source-time T appear at
// player-time T even though the video is at player-time T-startSec, and
// subtitles run ahead by `startSec` seconds.
func BuildEmbeddedSubtitleFFmpeg(ctx context.Context, ffmpegBin, path string, subIdx, startSec int) *exec.Cmd {
	if subIdx < 0 {
		subIdx = 0
	}
	args := []string{
		"-y",
		"-hide_banner",
		"-loglevel", "warning",
	}
	if startSec > 0 {
		args = append(args, "-ss", strconv.Itoa(startSec))
	}
	args = append(args,
		"-i", path,
		"-map", "0:s:"+strconv.Itoa(subIdx),
		"-c:s", "webvtt",
		"-f", "webvtt",
		"pipe:1",
	)
	return exec.CommandContext(ctx, ffmpegBin, args...)
}

// PipeFFmpegTo wires the ffmpeg command's stdout into w and forwards
// stderr to the server log so failures are visible. ctx is the command's.
// Returns the run's error (which doubles as the "transcode complete" signal),
// and errStorageRead for a run that says the storage failed a read, whatever
// its exit status: what w got of it is then not the whole (cutshort.go).
func PipeFFmpegTo(ctx context.Context, cmd *exec.Cmd, w io.Writer, label string) error {
	// Writers, not pipes: the run is over only after all of both has been
	// copied, so no message is lost.
	said := &toolMessages{}
	cmd.Stdout, cmd.Stderr = w, io.MultiWriter(said, stderrLog(label))
	if err := storage.Run(ctx, cmd, inputOf(cmd.Args), nil); err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	return said.err()
}
