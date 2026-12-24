package main

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/rs/zerolog/log"
)

type playlistPlayback struct {
	name       commandPlaylist
	current    string
	occurrence int // Zero-based among entries with the same show name.
}

func (p *playlistPlayback) setCurrent(shows []string, index int) {
	p.current = shows[index]
	p.occurrence = 0
	for _, name := range shows[:index] {
		if name == p.current {
			p.occurrence++
		}
	}
}

// Locate the same occurrence in the latest list, restarting if it disappeared.
func (p *playlistPlayback) nextIndex(shows []string) int {
	if p.current == "" {
		return 0
	}
	occurrence := 0
	for i, name := range shows {
		if name != p.current {
			continue
		}
		if occurrence == p.occurrence {
			return i + 1
		}
		occurrence++
	}
	return 0
}

// Both the Next button and the end of a rest resolve the latest list once.
func (c *Controller) next() error {
	p := c.playlist
	if p == nil {
		c.finish()
		return nil
	}
	c.stop()

	var shows []string
	if p.name == CommandPlayAll {
		var err error
		shows, err = c.storage.ListShows()
		if err != nil {
			return fmt.Errorf("cannot play all: %w", err)
		}
		slices.Sort(shows)
	} else {
		shows = c.config.Playlists()[string(p.name)]
	}

	start := p.nextIndex(shows)
	for offset := range shows {
		index := (start + offset) % len(shows)
		song := shows[index]
		err := c.playLocal(song)
		if err == nil {
			p.setCurrent(shows, index)
			return nil
		}
		if !errors.Is(err, ErrNotExist) && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrValidation) {
			return fmt.Errorf("%s: play %q: %w", p.name, song, err)
		}
		log.Warn().Err(err).Stringer("playlist", p.name).Str("show_id", song).Msg("Skipping unavailable show")
	}
	return fmt.Errorf("%s: no playable shows found", p.name)
}
