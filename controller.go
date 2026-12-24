package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
)

type simpleCommand string

const (
	CommandPlayAll simpleCommand = "playall"
	CommandNext    simpleCommand = "next"
)

func (pc simpleCommand) String() string {
	return string(pc)
}

type commandPlay struct {
	id        string
	startedAt time.Time
	sequence  *LightSequence
}

func (c commandPlay) String() string {
	return fmt.Sprintf("play(%q, %v)", c.id, c.startedAt)
}

type commandStatic bool

func (c commandStatic) String() string {
	s := "off"
	if c {
		s = "on"
	}

	return fmt.Sprintf("static(%s)", s)
}

type AudioPlayer interface {
	Play(io.ReadCloser) (time.Time, error)
	Stop()
	Close()
}

type ShowStorage interface {
	ReadPlayback(name string) (*Playback, error)
	ReadAudio(name string) (afero.File, error)
	ListShows() ([]string, error)
}

const (
	StateIdle    = "idle"
	StatePlaying = "playing"
	StateResting = "resting"
	StateDead    = "dead"
)

// Controller coordinates local audio, the playlist, and commands from a master.
// Only run changes playback. HTTP handlers can read the state and active snapshot.
type Controller struct {
	ctx            context.Context
	commandChannel chan fmt.Stringer
	config         *Config
	storage        ShowStorage
	audio          AudioPlayer
	slaves         *SlaveRegistry
	player         Player
	queue          CircularList[string]
	restStarted    time.Time
	playingAudio   bool

	mu     sync.RWMutex
	state  string
	active *Playback
}

func NewController(ctx context.Context, config *Config, storage ShowStorage, audio AudioPlayer, gpio GPIO, slaves *SlaveRegistry) *Controller {
	c := &Controller{
		ctx:            ctx,
		commandChannel: make(chan fmt.Stringer),
		config:         config,
		storage:        storage,
		audio:          audio,
		slaves:         slaves,
		player:         Player{gpio: gpio},
		state:          StateIdle,
	}
	go c.run()
	return c
}

func (c *Controller) send(command fmt.Stringer) {
	select {
	case c.commandChannel <- command:
	case <-c.ctx.Done():
	}
}

func (c *Controller) Play(id string) {
	c.send(commandPlay{id: id})
}

func (c *Controller) PlaySlave(id string, sequence *LightSequence, start time.Time) {
	c.send(commandPlay{id: id, sequence: sequence, startedAt: start})
}

func (c *Controller) PlayAll()       { c.send(CommandPlayAll) }
func (c *Controller) Next()          { c.send(CommandNext) }
func (c *Controller) Static(on bool) { c.send(commandStatic(on)) }

func (c *Controller) State() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

func (c *Controller) activePlayback(name string) *Playback {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.active != nil && c.active.Name == name {
		return c.active
	}
	return nil
}

func (c *Controller) run() {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.stop()
		c.audio.Close()
		c.state = StateDead
	}()

	ticker := time.NewTicker(time.Second / time.Duration(c.config.FramesPerSecond()))
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case command := <-c.commandChannel:
			log.Info().Stringer("command", command).Msg("Received message")
			c.dispatch(command)
		case <-ticker.C:
			c.tick()
		}
	}
}

func (c *Controller) dispatch(command fmt.Stringer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.handle(command); err != nil {
		// The previous audio has stopped. End its sequence on every device.
		c.finish()
		log.Err(err).Stringer("command", command).Msg("Error handling command")
	}
}

func (c *Controller) handle(command fmt.Stringer) error {
	switch cmd := command.(type) {
	case commandPlay:
		c.stop()
		c.queue.Clear()
		if cmd.sequence == nil {
			return c.playLocal(cmd.id)
		}
		if err := c.player.Play(cmd.sequence, cmd.startedAt); err != nil {
			return err
		}
		c.state = StatePlaying
	case commandStatic:
		c.idle(bool(cmd))
		if c.config.Role() == RoleMaster {
			c.slaves.Static(c.ctx, bool(cmd))
		}
	case simpleCommand:
		switch cmd {
		case CommandPlayAll:
			c.stop()
			c.queue.Clear()
			shows, err := c.storage.ListShows()
			if err != nil {
				return fmt.Errorf("cannot play all: %w", err)
			}
			if len(shows) == 0 {
				return errors.New("cannot play all: no playable shows found")
			}
			c.queue.Replace(shows)
			return c.playLocal(c.queue.Current())
		case CommandNext:
			return c.next()
		}
	}
	return nil
}

func (c *Controller) playLocal(id string) error {
	show, err := c.storage.ReadPlayback(id)
	if err != nil {
		return err
	}
	sequence := show.LightSequence(c.config.Tracks())
	if len(sequence.Outputs) > 0 && len(sequence.Tracks) == 0 {
		log.Warn().Str("show_id", id).Msg("No lighting tracks matched the configured tracks")
	}
	audio, err := c.storage.ReadAudio(id)
	if err != nil {
		return err
	}
	start, err := c.audio.Play(audio)
	if err != nil {
		return err
	}
	c.playingAudio = true
	if err := c.player.Play(sequence, start); err != nil {
		return err
	}
	c.state = StatePlaying
	if c.config.Role() == RoleMaster {
		c.active = show
		c.slaves.Play(c.ctx, id, hex.EncodeToString(show.SHA256[:]), start, c.config.Assignments())
	}
	return nil
}

func (c *Controller) stop() {
	if c.playingAudio {
		c.audio.Stop()
		c.playingAudio = false
	}
	c.active = nil
	c.state = StateIdle
}

func (c *Controller) idle(on bool) {
	c.stop()
	c.queue.Clear()
	c.player.Static(on)
}

func (c *Controller) finish() {
	c.idle(true)
	if c.config.Role() == RoleMaster {
		c.slaves.stop(c.ctx, true, false)
	}
}

func (c *Controller) next() error {
	if c.queue.Length() == 0 {
		c.finish()
		return nil
	}
	c.stop()
	c.queue.Advance()
	return c.playLocal(c.queue.Current())
}

func (c *Controller) tick() {
	// Ordinary ticks only touch the player. Lock when changing public state.
	switch c.state {
	case StatePlaying:
		if !c.player.Tick(time.Now(), c.config.Bias()) {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.queue.Length() == 0 {
			c.finish()
			return
		}
		c.stop()
		c.player.Static(true)
		c.state = StateResting
		c.restStarted = time.Now()
	case StateResting:
		if time.Since(c.restStarted) >= c.config.RestPeriod() {
			c.dispatch(CommandNext)
		}
	}
}
