package main_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	gomas "gregoryjjb/gomas"

	"github.com/stretchr/testify/require"
)

type playlistStorage struct {
	*gomas.Storage
	attempts []string
}

func (s *playlistStorage) ReadPlayback(name string) (*gomas.Playback, error) {
	s.attempts = append(s.attempts, name)
	return s.Storage.ReadPlayback(name)
}

func (s *playlistStorage) checkAttempts(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	require.Equal(t, want, s.attempts)
	s.attempts = nil
}

const playlistConfig = `data_dir = "/data"
bias = "0s"
rest_period = "2s"
[playlists]
`

func newPlaylistPlayer(t *testing.T, config *gomas.Config) (*gomas.Controller, *playlistStorage) {
	t.Helper()
	fs := gomas.NewGomasMemFS()
	require.NoError(t, fs.MkdirAll("/data/songs", 0755))
	storage := &playlistStorage{Storage: gomas.NewStorage(fs, config)}
	for _, name := range []string{"C", "A", "B"} {
		require.NoError(t, storage.CreateShow(name, gomas.NewShowData(nil), strings.NewReader("audio")))
	}
	controller := gomas.NewController(t.Context(), config, storage, mockAudioPlayer{}, mockGPIO{}, &gomas.SlaveRegistry{})
	return controller, storage
}

func TestPlaylistTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig+`Mix = ["missing", "C", "A"]`)
		c, s := newPlaylistPlayer(t, cfg)
		c.PlayPlaylist("Mix")
		s.checkAttempts(t, "missing", "C")
		require.Equal(t, gomas.StatePlaying, c.State())

		time.Sleep(1100 * time.Millisecond)
		s.checkAttempts(t)
		require.Equal(t, gomas.StateResting, c.State())
		require.NoError(t, cfg.WriteToml(playlistConfig+`Mix = ["A", "C", "gone", "bad/name", "B"]`))
		time.Sleep(2 * time.Second)
		s.checkAttempts(t, "gone", "bad/name", "B")
		require.Equal(t, gomas.StatePlaying, c.State())

		c.Next()
		s.checkAttempts(t, "A")
		require.NoError(t, cfg.WriteToml(playlistConfig+`Mix = ["C", "B"]`))
		c.Next() // A was removed. Restart at the new first entry.
		s.checkAttempts(t, "C")
		require.NoError(t, cfg.WriteToml(playlistConfig))
		c.Next()
		s.checkAttempts(t)
		require.Equal(t, gomas.StateIdle, c.State())
	})
}

func TestPlaylistRepeatedShowsAcrossEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig+`Mix = ["A", "A", "A", "B"]`)
		c, s := newPlaylistPlayer(t, cfg)
		c.PlayPlaylist("Mix")
		s.checkAttempts(t, "A")
		c.Next()
		s.checkAttempts(t, "A")

		// Insert a new song immediately after the second A while it plays.
		require.NoError(t, s.CreateShow("New", gomas.NewShowData(nil), strings.NewReader("audio")))
		require.NoError(t, cfg.WriteToml(playlistConfig+`Mix = ["C", "A", "A", "New", "A", "B"]`))
		time.Sleep(3100 * time.Millisecond)
		s.checkAttempts(t, "New")
		c.Next()
		s.checkAttempts(t, "A")

		// Removing New moves the third A but preserves its occurrence.
		require.NoError(t, cfg.WriteToml(playlistConfig+`Mix = ["A", "A", "A", "B"]`))
		c.Next()
		s.checkAttempts(t, "B")
		c.Next()
		s.checkAttempts(t, "A")
		c.Next()
		s.checkAttempts(t, "A")

		// Only the first A remains. The second A can no longer be found.
		require.NoError(t, cfg.WriteToml(playlistConfig+`Mix = ["C", "A", "B"]`))
		c.Next()
		s.checkAttempts(t, "C")
	})
}

func TestPlaylistMissingShows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig+`Mix = ["missing", "A", "silent"]
Empty = []`)
		c, s := newPlaylistPlayer(t, cfg)
		require.NoError(t, s.WriteRawShowData("silent", strings.NewReader(`{"version":"3","tracks":{}}`)))
		c.PlayPlaylist("Mix")
		s.checkAttempts(t, "missing", "A")
		c.Next()
		s.checkAttempts(t, "silent", "missing", "A")
		require.Equal(t, gomas.StatePlaying, c.State())

		require.NoError(t, s.RenameShow("A", "renamed"))
		c.Next()
		s.checkAttempts(t, "silent", "missing", "A")
		require.Equal(t, gomas.StateIdle, c.State())
		time.Sleep(10 * time.Second)
		s.checkAttempts(t)

		c.PlayPlaylist("Empty")
		s.checkAttempts(t)
		require.Equal(t, gomas.StateIdle, c.State())
	})
}

func TestPlaylistChecksShowsAtPlaybackTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig+`Mix = ["A", "B"]`)
		shows := fakeStorage{"A": gomas.NewShowData(nil)}
		c := gomas.NewController(t.Context(), cfg, shows, mockAudioPlayer{}, mockGPIO{}, &gomas.SlaveRegistry{})
		c.PlayPlaylist("Mix")
		synctest.Wait()
		require.Equal(t, gomas.StatePlaying, c.State())

		delete(shows, "A")
		shows["B"] = gomas.NewShowData(nil)
		c.Next()
		synctest.Wait()
		require.Equal(t, gomas.StatePlaying, c.State())
		delete(shows, "B")
		c.Next()
		synctest.Wait()
		require.Equal(t, gomas.StateIdle, c.State())
	})
}

func TestPlayAllRefreshesLibrary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig)
		c, s := newPlaylistPlayer(t, cfg)
		c.PlayAll()
		s.checkAttempts(t, "A")
		require.NoError(t, s.RenameShow("C", "AB"))
		c.Next()
		s.checkAttempts(t, "AB")
		require.NoError(t, s.RenameShow("AB", "Z"))
		c.Next()
		s.checkAttempts(t, "A")
	})
}

func TestPlaylistControls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := newTestConfig(t, gomas.Flags{}, nil, playlistConfig+`"A & B" = ["B", "B", "C"]`)
		c, s := newPlaylistPlayer(t, cfg)
		handler, err := gomas.NewServerHandler(cfg, gomas.BuildInfo{}, c, s.Storage, &gomas.SlaveRegistry{})
		require.NoError(t, err)
		get := func(path string, status int) string {
			t.Helper()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, status, w.Code, w.Body.String())
			return w.Body.String()
		}
		page := get("/", 200)
		require.Regexp(t, `>Playlists</h2>\s*<ul[^>]*>\s*<li>\s*<button[^>]*data-playlist="A &amp; B"`, page)
		require.Contains(t, page, `>A &amp; B</span>`)
		require.Contains(t, page, `data-edit-show="A"`)
		get("/api/playall?playlist=A+%26+B", 204)
		s.checkAttempts(t, "B")
		get("/api/playall?playlist=unknown", 404)
		get("/api/next", 204)
		s.checkAttempts(t, "B")
		get("/api/next", 204)
		s.checkAttempts(t, "C")
		get("/api/playall", 204)
		s.checkAttempts(t, "A")
		get("/api/play/B", 204)
		s.checkAttempts(t, "B")
		get("/api/next", 204)
		s.checkAttempts(t)
		require.Equal(t, gomas.StateIdle, c.State())
	})
}
