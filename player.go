package main

import "time"

type GPIO interface {
	SetTracks([]string) error
	Execute(map[string]bool)
	SetAll(bool)
}

// LightSequence is immutable and can be replayed from the slave cache.
// The end time includes lighting tracks assigned to other devices.
type LightSequence struct {
	Outputs          []string // One track name per assigned output, in pin order.
	Tracks           map[string][]ShowKeyframe
	LastKeyframeTime float64
}

// Player owns the cursors for one run. The controller calls it from a single
// goroutine, regardless of where the sequence came from.
type Player struct {
	gpio   GPIO
	start  time.Time
	end    float64
	tracks []playingTrack
	frame  map[string]bool
}

type playingTrack struct {
	name      string
	remaining []ShowKeyframe
}

func (p *Player) Play(sequence *LightSequence, start time.Time) error {
	if err := p.gpio.SetTracks(sequence.Outputs); err != nil {
		return err
	}
	p.gpio.SetAll(false)
	p.start = start
	p.end = sequence.LastKeyframeTime + 1 // One second after the final lighting cue.
	p.tracks = make([]playingTrack, 0, len(sequence.Tracks))
	for name, cues := range sequence.Tracks {
		p.tracks = append(p.tracks, playingTrack{name, cues})
	}
	p.frame = make(map[string]bool, len(p.tracks))
	return nil
}

func (p *Player) Static(on bool) {
	p.tracks = nil
	p.gpio.SetAll(on)
}

// Tick applies only the last due value per track, even on a late start.
// It reports whether the sequence has finished.
func (p *Player) Tick(now time.Time, bias time.Duration) bool {
	secs := (now.Sub(p.start) - bias).Seconds()
	clear(p.frame)
	for i := range p.tracks {
		track := &p.tracks[i]
		for len(track.remaining) > 0 && track.remaining[0].Timestamp <= secs {
			p.frame[track.name] = track.remaining[0].Value > 0
			track.remaining = track.remaining[1:]
		}
	}
	if len(p.frame) != 0 {
		p.gpio.Execute(p.frame)
	}
	return secs > p.end
}
