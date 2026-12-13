package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Playback is an immutable snapshot. The digest and the cues must come from
// the same read, even when the editor saves a new revision during playback.
type Playback struct {
	Name   string
	SHA256 [sha256.Size]byte
	ShowData
}

func (s *Storage) ReadPlayback(name string) (*Playback, error) {
	f, err := s.ReadRawShowData(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hash := sha256.New()
	data, err := DecodeShow(io.TeeReader(f, hash))
	if err != nil {
		return nil, err
	}
	show := &Playback{Name: name, ShowData: data}
	hash.Sum(show.SHA256[:0])
	return show, nil
}

func (show *Playback) lastKeyframeTime() float64 {
	var last float64
	for name, track := range show.Tracks {
		if n := len(track.Keyframes); name != BeatTrackID && n > 0 {
			last = max(last, track.Keyframes[n-1].Timestamp)
		}
	}
	return last
}

// LightSequence shares the immutable cues with the local show.
func (show *Playback) LightSequence(names []string) *LightSequence {
	seq := &LightSequence{
		Tracks:           make(map[string][]ShowKeyframe, len(names)),
		LastKeyframeTime: show.lastKeyframeTime(),
	}
	for _, name := range names {
		if track, ok := show.Tracks[name]; ok && name != BeatTrackID {
			seq.Tracks[name] = track.Keyframes
		}
	}
	return seq
}

// Keep the first occurrence in request order. A track may drive multiple pins.
func distinctTracks(names []string) []string {
	seen := make(map[string]bool, len(names))
	tracks := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			tracks = append(tracks, name)
			seen[name] = true
		}
	}
	return tracks
}

// See FORMAT.md for the GOM1 playback format. The timestamp is an exact
// float64 from the show. Only the on/off state is needed for each cue.
func (show *Playback) encodeTracks(names []string) []byte {
	size := 4 + 8
	for _, name := range names {
		size += 8 + len(name) + 9*len(show.Tracks[name].Keyframes)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, "GOM1"...)
	buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(show.lastKeyframeTime()))
	for _, name := range names {
		frames := show.Tracks[name].Keyframes
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(name)))
		buf = append(buf, name...)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(frames)))
		for _, frame := range frames {
			buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(frame.Timestamp))
			var on byte
			if frame.Value > 0 {
				on = 1
			}
			buf = append(buf, on)
		}
	}
	return buf
}

// decodeTracks expects exactly the distinct names sent in the request.
// Check each count against the bytes actually received before allocating.
func decodeTracks(data []byte, names []string) (*LightSequence, error) {
	order := binary.LittleEndian
	if len(data) < 12 || string(data[:4]) != "GOM1" {
		return nil, fmt.Errorf("invalid playback header")
	}
	last := math.Float64frombits(order.Uint64(data[4:]))
	if math.IsNaN(last) || math.IsInf(last, 0) || last < 0 {
		return nil, fmt.Errorf("invalid playback duration")
	}
	data = data[12:]
	tracks := make(map[string][]ShowKeyframe, len(names))
	for _, name := range names {
		if len(data) < 8+len(name) || order.Uint32(data) != uint32(len(name)) || string(data[4:4+len(name)]) != name {
			return nil, fmt.Errorf("expected playback track %q", name)
		}
		data = data[4+len(name):]
		count := order.Uint32(data)
		data = data[4:]
		if uint64(count)*9 > uint64(len(data)) {
			return nil, fmt.Errorf("incomplete playback track %q", name)
		}
		cues := make([]ShowKeyframe, count)
		var previous float64
		for i := range cues {
			ts := math.Float64frombits(order.Uint64(data))
			if math.IsNaN(ts) || ts < previous || ts > last || data[8] > 1 {
				return nil, fmt.Errorf("invalid cue %d for %q", i, name)
			}
			cues[i] = ShowKeyframe{Timestamp: ts, Value: float64(data[8])}
			previous = ts
			data = data[9:]
		}
		tracks[name] = cues
	}
	if len(data) != 0 {
		return nil, fmt.Errorf("unexpected trailing playback data")
	}
	return &LightSequence{Tracks: tracks, LastKeyframeTime: last}, nil
}

func playbackHandler(controller *Controller, storage *Storage) HandlerWithError {
	return func(w http.ResponseWriter, r *http.Request) error {
		name, err := NameParam(r)
		if err != nil {
			return err
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return validationErr(err)
		}
		names := distinctTracks(query["track"])
		for _, track := range names {
			if strings.TrimSpace(track) == "" || track == BeatTrackID || !utf8.ValidString(track) {
				return fmt.Errorf("%w: invalid lighting track", ErrValidation)
			}
		}

		show := controller.activePlayback(name)
		if show == nil {
			show, err = storage.ReadPlayback(name)
			if err != nil {
				return err
			}
		}
		data := show.encodeTracks(names)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, err = w.Write(data)
		return err
	}
}
