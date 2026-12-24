package play

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"path/filepath"
	"slices"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/zaentrum/live-worker/api"
)

// Hidden pictures. A package of an MP4 cut without converting keeps the
// pictures from before the cut, which the first shown one is decoded from,
// and gives each of them one tick of 1/90000 s or less directly before it: a
// player decodes them and goes straight on. ffmpeg takes them for pictures
// like any other. It would show them, count them for the picture rate and put
// everything after them late. So the window that reads the first segment of
// such a video rendition drops them first thing in its filters, by their
// times in the rendition's own ticks (a tick can be shorter than the
// microsecond ffmpeg's -ss counts in), before anything counts or encodes a
// picture. Only that segment's sample durations say whether there are any.

// hiddenTimescale is the least a rendition's timescale is where one of its
// ticks is 1/90000 s or less.
const hiddenTimescale = 90000

// pastHidden is encoder, videoEncoderArgs' for the first window of the package
// source s, made to leave out the hidden pictures its video begins with: the
// filters drop them and start the time at the first shown one, and the output
// has the rendition's picture rate, which ffmpeg would else take from the
// ticks too. encoder is as it was where there are none, or where that can't be
// told, which is logged. An error is a storage that failed a read.
func (s *source) pastHidden(encoder []string) ([]string, error) {
	video := s.mf.Renditions.Video[0]
	from, n, err := hiddenPictures(s.pkg.path(video.Dir))
	switch {
	case errors.Is(err, errStorageRead):
		return nil, err
	case err != nil:
		log.Printf("%s: whether pictures are hidden at its start can't be told, encoded as it is: %v", s.label(), err)
	case n > 0:
		encoder = slices.Clone(encoder)
		vf := slices.Index(encoder, "-vf") + 1
		encoder[vf] = fmt.Sprintf("trim=start_pts=%d,setpts=PTS-STARTPTS,", from) + encoder[vf]
		if _, _, err := api.ParseFrameRate(video.FrameRate); err == nil {
			encoder = append([]string{"-r", video.FrameRate}, encoder...)
		}
	}
	return encoder, nil
}

// maxMoofBytes bounds one moof read to find them (maxInitBytes, the init).
const maxMoofBytes = 16 << 20

// errNothingShown is a first segment of which every picture lasts one tick.
var errNothingShown = errors.New("every picture of the first segment lasts one tick")

// hiddenPictures is what the video rendition at dir begins with: n pictures
// from before the cut and from, the time of the first shown one in the
// rendition's ticks as ffmpeg reads it (the edit list applied). n is 0 where
// there are none: the first sample of the first segment lasts more than one
// tick of 1/90000 s or less. An error is a rendition whose start can't be
// told: errStorageRead where the storage failed a read of it.
func hiddenPictures(dir string) (from int64, n int, err error) {
	from, n, err = readHiddenPictures(dir)
	if err != nil && storageError(err) && !errors.Is(err, errStorageRead) {
		err = fmt.Errorf("%w: %w", errStorageRead, err)
	}
	return from, n, err
}

func readHiddenPictures(dir string) (int64, int, error) {
	pl, err := readRendition(filepath.Join(dir, "playlist.m3u8"))
	if err != nil {
		return 0, 0, err
	}
	if len(pl.segments) == 0 {
		return 0, 0, errors.New("no segments")
	}
	track, err := videoTrackOf(filepath.Join(dir, pl.init))
	if err != nil {
		return 0, 0, fmt.Errorf("init: %w", err)
	}
	if track.timescale < hiddenTimescale {
		return 0, 0, nil
	}
	f, err := openSource(filepath.Join(dir, pl.segments[0].uri))
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}

	// The segment box by box: only its moofs are read, never its pictures.
	var (
		n, samples int
		next       int64
		lastHidden int64 = math.MinInt64
		firstShown int64 = math.MaxInt64
		header     [16]byte
	)
	for off := int64(0); off+8 <= st.Size(); {
		if _, err := f.ReadAt(header[:8], off); err != nil {
			return 0, 0, err
		}
		size, head := int64(binary.BigEndian.Uint32(header[:4])), int64(8)
		switch size {
		case 0:
			size = st.Size() - off
		case 1:
			if _, err := f.ReadAt(header[8:], off+8); err != nil {
				return 0, 0, err
			}
			size, head = int64(binary.BigEndian.Uint64(header[8:])), 16
		}
		if size < head || size > st.Size()-off {
			return 0, 0, fmt.Errorf("a box of %d bytes at %d of %d", size, off, st.Size())
		}
		if string(header[4:8]) != "moof" {
			off += size
			continue
		}
		if size > maxMoofBytes {
			return 0, 0, fmt.Errorf("a moof of %d bytes", size)
		}
		raw := make([]byte, size)
		if _, err := f.ReadAt(raw, off); err != nil {
			return 0, 0, err
		}
		box, err := mp4.DecodeBox(uint64(off), bytes.NewReader(raw))
		if err != nil {
			return 0, 0, fmt.Errorf("moof: %w", err)
		}
		moof, ok := box.(*mp4.MoofBox)
		if !ok {
			return 0, 0, errors.New("no moof")
		}
		for _, traf := range moof.Trafs {
			if traf.Tfhd == nil || traf.Tfhd.TrackID != track.id {
				continue
			}
			if traf.Tfdt != nil {
				next = int64(traf.Tfdt.BaseMediaDecodeTime())
			}
			for _, trun := range traf.Truns {
				trun.AddSampleDefaultValues(traf.Tfhd, track.trex)
				for _, s := range trun.Samples {
					if s.Dur == 0 {
						return 0, 0, errors.New("a sample without a duration")
					}
					pts := next + int64(s.CompositionTimeOffset)
					next += int64(s.Dur)
					if s.Dur == 1 {
						lastHidden = max(lastHidden, pts)
						n++
					} else {
						firstShown = min(firstShown, pts)
					}
					// The hidden pictures begin with the key picture they
					// are decoded from, so a rendition that has any begins
					// with a tick.
					if samples == 0 && s.Dur != 1 {
						return 0, 0, nil
					}
					samples++
				}
			}
		}
		off += size
	}
	switch {
	case samples == 0:
		return 0, 0, errors.New("no samples in the first segment")
	case firstShown == math.MaxInt64:
		return 0, 0, errNothingShown
	case lastHidden >= firstShown:
		return 0, 0, errors.New("a picture of one tick is shown after one that lasts longer")
	}
	return firstShown + track.shift, n, nil
}

// hiddenTrack is what a rendition's init says of its video track.
type hiddenTrack struct {
	id        uint32
	timescale uint32
	shift     int64 // presentation = composition time + shift (editShift)
	trex      *mp4.TrexBox
}

// videoTrackOf is the video track of the init segment at path.
func videoTrackOf(path string) (hiddenTrack, error) {
	f, err := openSource(path)
	if err != nil {
		return hiddenTrack{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxInitBytes))
	if err != nil {
		return hiddenTrack{}, err
	}
	in, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		return hiddenTrack{}, err
	}
	if in.Moov == nil || in.Moov.Mvhd == nil {
		return hiddenTrack{}, errors.New("no moov")
	}
	for _, t := range in.Moov.Traks {
		if t.Tkhd == nil || t.Mdia == nil || t.Mdia.Hdlr == nil || t.Mdia.Mdhd == nil || t.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		return hiddenTrack{id: t.Tkhd.TrackID, timescale: t.Mdia.Mdhd.Timescale,
			shift: editShift(t, in.Moov.Mvhd.Timescale), trex: trexOf(in.Moov, t.Tkhd.TrackID)}, nil
	}
	return hiddenTrack{}, errors.New("no video track")
}
