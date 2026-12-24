package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
)

type DurationMarshallable time.Duration

func (d DurationMarshallable) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

func (d *DurationMarshallable) UnmarshalText(b []byte) error {
	parsed, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = DurationMarshallable(parsed)
	return nil
}

type Role string

const (
	RoleStandalone Role = "standalone"
	RoleMaster     Role = "master"
	RoleSlave      Role = "slave"
)

// SlaveAssignments preserves pin order, including repeated channel names.
type SlaveAssignments map[string][]string

func hostnameKey(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(name), "."), ".local")
}

func (a SlaveAssignments) For(hostname string) []string {
	return a[hostnameKey(hostname)]
}

func validateTracks(tracks []string) error {
	for _, name := range tracks {
		if strings.TrimSpace(name) == "" || name == BeatTrackID || !utf8.ValidString(name) {
			return fmt.Errorf("invalid GPIO track name %q", name)
		}
	}
	return nil
}

type ConfigTOML struct {
	raw string

	Role Role `toml:"role"`

	DataDir         string                `toml:"data_dir"`
	Pinout          []int                 `toml:"pinout"`
	Tracks          []string              `toml:"tracks"`
	Slaves          SlaveAssignments      `toml:"slaves"`
	Playlists       map[string][]string   `toml:"playlists"`
	Bias            *DurationMarshallable `toml:"bias"`
	RestPeriod      *DurationMarshallable `toml:"rest_period"`
	FramesPerSecond *int                  `toml:"frames_per_second"`
	SpeakerBuffer   *DurationMarshallable `toml:"speaker_buffer"`
}

const ConfigFilename = "gomas.toml"

// FindToml returns the path to the config file that should be used
func FindToml(fs GomasFS, flags Flags, getEnv GetEnver) (string, error) {
	if flags.Config != "" {
		path, err := fs.Abs(flags.Config)
		if err != nil {
			return "", err
		}
		log.Debug().Str("path", path).Msg("Using config provided by --config flag")
		exists, err := afero.Exists(fs, path)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", fmt.Errorf("config file provided by --config flag does not exist: %s", path)
		}
		return path, nil
	}

	if path := getEnv("GOMAS_CONFIG"); path != "" {
		path, err := fs.Abs(path)
		if err != nil {
			return "", err
		}
		log.Debug().Str("path", path).Msg("Using config file provided by environment")
		exists, err := afero.Exists(fs, path)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", fmt.Errorf("config file provided by environment does not exist: %s", path)
		}
		return path, nil
	}

	var toSearch []string

	wd, err := fs.Abs("./")
	if err != nil {
		return "", err
	}
	toSearch = append(toSearch, wd)

	home, err := fs.HomeDir()
	if err != nil {
		return "", err
	}
	toSearch = append(toSearch, home)

	for _, p := range []string{wd, home} {
		path := filepath.Join(p, ConfigFilename)
		exists, err := afero.Exists(fs, path)
		if err != nil {
			return "", err
		}
		if exists {
			return path, nil
		}
	}

	return "", fmt.Errorf("could not find %s at any of the expected locations: %s", ConfigFilename, strings.Join(toSearch, ", "))
}

func ParseToml(raw string, fs GomasFS) (*ConfigTOML, error) {
	var c ConfigTOML
	if err := toml.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	c.raw = raw

	if c.Role == "" {
		c.Role = RoleStandalone
	}
	switch c.Role {
	case RoleStandalone, RoleMaster, RoleSlave:
	default:
		return nil, fmt.Errorf("invalid role %q: expected standalone, master, or slave", c.Role)
	}

	if c.DataDir == "" {
		return nil, fmt.Errorf("missing required config field data_dir")
	}

	dirExists, err := afero.DirExists(fs, c.DataDir)
	if err != nil {
		return nil, fmt.Errorf("checking for data directory existence: %w", err)
	}

	if !dirExists {
		return nil, fmt.Errorf("data directory not found: %q", c.DataDir)
	}

	if len(c.Tracks) > len(c.Pinout) {
		return nil, fmt.Errorf("tracks has %d entries but pinout only has %d pins", len(c.Tracks), len(c.Pinout))
	}
	pins := make(map[int]int)
	for i, pin := range c.Pinout {
		if pin < 0 || pin > 53 {
			return nil, fmt.Errorf("pinout position %d: BCM pin must be between 0 and 53", i+1)
		}
		if other, ok := pins[pin]; ok {
			return nil, fmt.Errorf("pinout positions %d and %d share BCM pin %d", other+1, i+1, pin)
		}
		pins[pin] = i
	}
	if err := validateTracks(c.Tracks); err != nil {
		return nil, err
	}
	assignments := make(SlaveAssignments, len(c.Slaves))
	for host, tracks := range c.Slaves {
		key := hostnameKey(host)
		if key == "" || host != strings.TrimSpace(host) {
			return nil, fmt.Errorf("invalid slave hostname %q", host)
		}
		if _, exists := assignments[key]; exists {
			return nil, fmt.Errorf("duplicate slave hostname %q", host)
		}
		if err := validateTracks(tracks); err != nil {
			return nil, fmt.Errorf("slave %q: %w", host, err)
		}
		assignments[key] = tracks
	}
	c.Slaves = assignments

	for name := range c.Playlists {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("playlist name cannot be blank")
		}
	}

	return &c, nil
}

type Config struct {
	fs     GomasFS
	getEnv GetEnver
	flags  Flags

	tomlPath string
	toml     atomic.Pointer[ConfigTOML]
}

func NewConfig(fs GomasFS, flags Flags, getEnv GetEnver) (*Config, error) {

	path, err := FindToml(fs, flags, getEnv)
	if err != nil {
		return nil, fmt.Errorf("find config toml: %w", err)
	}

	config := &Config{
		fs:       fs,
		flags:    flags,
		getEnv:   getEnv,
		tomlPath: path,
	}

	// In theory this can be called again at any point to reload config without restarting
	if err := config.loadToml(); err != nil {
		return nil, fmt.Errorf("load toml: %w", err)
	}

	return config, nil
}

func (c *Config) loadToml() error {
	configFile, err := c.fs.Open(c.tomlPath)
	if err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	defer configFile.Close()

	s, err := io.ReadAll(configFile)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	toml, err := ParseToml(string(s), c.fs)
	if err != nil {
		return fmt.Errorf("parse toml: %w", err)
	}

	c.toml.Store(toml)

	log.Info().Str("path", c.tomlPath).Interface("config", toml).Msg("Loaded TOML config")

	return nil
}

func (c *Config) WriteToml(s string) error {
	toml, err := ParseToml(s, c.fs)
	if err != nil {
		return fmt.Errorf("parsing new toml: %w", err)
	}

	configFile, err := c.fs.OpenFile(c.tomlPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.ModePerm)
	if err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	defer configFile.Close()

	if _, err := configFile.Write([]byte(s)); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	c.toml.Store(toml)

	log.Info().Str("path", c.tomlPath).Interface("config", toml).Msg("Updated TOML config")

	return nil
}

func (c *Config) RawToml() string {
	return c.toml.Load().raw
}

func (c *Config) ConfigPath() string {
	return c.tomlPath
}

func (c *Config) Host() string {
	return cmp.Or(c.getEnv("HOST"), "127.0.0.1")
}

func (c *Config) Role() Role {
	return c.toml.Load().Role
}

func (c *Config) Port() string {
	return cmp.Or(c.getEnv("PORT"), "1225")
}

func (c *Config) EditorURL() string {
	return cmp.Or(c.getEnv("GOMAS_EDITOR_URL"), "https://shimmer.brisebois.dev")
}

func (c *Config) DataDir() string {
	return c.toml.Load().DataDir
}

func (c *Config) Tracks() []string {
	return c.toml.Load().Tracks
}

func (c *Config) Assignments() SlaveAssignments {
	return c.toml.Load().Slaves
}

// Playlists maps each playlist name to its show names in playback order.
func (c *Config) Playlists() map[string][]string {
	return c.toml.Load().Playlists
}

func (c *Config) Pinout() []int {
	return c.toml.Load().Pinout
}

func (c *Config) Bias() time.Duration {
	bias := c.toml.Load().Bias

	if bias != nil {
		return time.Duration(*bias)
	}

	return time.Millisecond * 100
}

func (c *Config) RestPeriod() time.Duration {
	restPeriod := c.toml.Load().RestPeriod

	if restPeriod != nil {
		return time.Duration(*restPeriod)
	}

	return time.Second * 5
}

func (c *Config) FramesPerSecond() int {
	return deref(c.toml.Load().FramesPerSecond, 120)
}

func (c *Config) SpeakerBuffer() time.Duration {
	speakerBuffer := c.toml.Load().SpeakerBuffer

	if speakerBuffer != nil {
		return time.Duration(*speakerBuffer)
	}

	return time.Duration(time.Millisecond * 100)
}

func deref[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}

	return *p
}
