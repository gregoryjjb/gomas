package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlaySlaveEndpoint(t *testing.T) {
	const name = "A & B + snow"
	const raw = `{"version":"3","tracks":{}}`
	digest := sha256.Sum256([]byte(raw))
	hash := hex.EncodeToString(digest[:])
	startedAt := time.UnixMicro(123456789)
	port := timingMaster(t, name)
	for _, tc := range []struct {
		name   string
		param  string
		value  string
		role   Role
		remote string
		status int
	}{
		{name: "matching", status: http.StatusNoContent},
		{name: "uppercase digest", param: "sha256", value: strings.ToUpper(hash), status: http.StatusNoContent},
		{name: "missing name", param: "name", status: http.StatusBadRequest},
		{name: "invalid name", param: "name", value: "../show", status: http.StatusBadRequest},
		{name: "missing hash", param: "sha256", status: http.StatusBadRequest},
		{name: "short hash", param: "sha256", value: "ab", status: http.StatusBadRequest},
		{name: "long hash", param: "sha256", value: strings.Repeat("a", 66), status: http.StatusBadRequest},
		{name: "nonhex hash", param: "sha256", value: strings.Repeat("z", 64), status: http.StatusBadRequest},
		{name: "missing timestamp", param: "slaveStartTimeMicro", status: http.StatusBadRequest},
		{name: "invalid timestamp", param: "slaveStartTimeMicro", value: "tomorrow", status: http.StatusBadRequest},
		{name: "overflow timestamp", param: "slaveStartTimeMicro", value: "9223372036854775808", status: http.StatusBadRequest},
		{name: "zero Go timestamp", param: "slaveStartTimeMicro", value: MarshalStartTime(time.Time{}), status: http.StatusBadRequest},
		{name: "missing port", param: "masterPort", status: http.StatusBadRequest},
		{name: "zero port", param: "masterPort", value: "0", status: http.StatusBadRequest},
		{name: "negative port", param: "masterPort", value: "-1", status: http.StatusBadRequest},
		{name: "large port", param: "masterPort", value: "65536", status: http.StatusBadRequest},
		{name: "nonnumeric port", param: "masterPort", value: "http", status: http.StatusBadRequest},
		{name: "master role", role: RoleMaster, status: http.StatusBadRequest},
		{name: "standalone role", role: RoleStandalone, status: http.StatusBadRequest},
		{name: "invalid remote address", remote: "not-an-address", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := tc.role
			if role == "" {
				role = RoleSlave
			}
			config := &Config{getEnv: func(string) string { return "" }}
			config.toml.Store(&ConfigTOML{Role: role})
			handler, controller := slaveCommandHandler(t, config)
			query := url.Values{
				"name": {name}, "sha256": {hash}, "masterPort": {strconv.Itoa(port)},
				"slaveStartTimeMicro": {MarshalStartTime(startedAt)},
			}
			if tc.param != "" {
				query.Set(tc.param, tc.value)
			}
			request := slaveRequest("/api/playSlave?" + query.Encode())
			if tc.remote != "" {
				request.RemoteAddr = tc.remote
			}
			request.Header.Set("X-Forwarded-For", "198.51.100.99")
			request.Host = "slave.example:1226"
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			if tc.status == http.StatusNoContent {
				require.Len(t, controller.commandChannel, 1)
				require.Equal(t, timingCommand(name, startedAt), <-controller.commandChannel)
			} else {
				require.Empty(t, controller.commandChannel, "rejected requests must not start playback")
			}
		})
	}
}

func slaveConfig(tracks ...string) *Config {
	config := &Config{getEnv: func(string) string { return "" }}
	config.toml.Store(&ConfigTOML{Role: RoleSlave, Tracks: tracks})
	return config
}

func slaveCommandHandler(t *testing.T, config *Config) (http.Handler, *Controller) {
	t.Helper()
	controller := &Controller{ctx: t.Context(), commandChannel: make(chan fmt.Stringer, 32)}
	// Remote commands must work without any local show storage.
	handler, err := NewServerHandler(config, BuildInfo{}, controller, nil, &SlaveRegistry{})
	require.NoError(t, err)
	return handler, controller
}

func timingCommand(name string, start time.Time) commandPlay {
	return commandPlay{id: name, startedAt: start, sequence: &LightSequence{Tracks: map[string][]ShowKeyframe{}}}
}

func timingMaster(t *testing.T, name string) int {
	t.Helper()
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/shows/"+name+"/playback" || r.URL.RawQuery != "" {
			t.Errorf("unexpected timing request: %s", r.URL)
		}
		w.Write((&Playback{}).encodeTracks(nil))
	}))
	t.Cleanup(master.Close)
	return commandTestSlave(master).Port
}

func slaveRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "127.0.0.1:50123"
	return req
}

func slavePlayURL(raw string, timestamp int64, port int) string {
	digest := sha256.Sum256([]byte(raw))
	return "/api/playSlave?" + url.Values{
		"name": {"show"}, "sha256": {hex.EncodeToString(digest[:])},
		"masterPort": {strconv.Itoa(port)}, "slaveStartTimeMicro": {strconv.FormatInt(timestamp, 10)},
	}.Encode()
}

func TestSlaveCommandsDiscardDuplicatesAndOlderTimestamps(t *testing.T) {
	const raw = `{"version":"3","tracks":{}}`
	handler, controller := slaveCommandHandler(t, slaveConfig())
	port := timingMaster(t, "show")
	for _, tc := range []struct {
		url  string
		want fmt.Stringer
	}{
		{slavePlayURL(raw, 200, port), timingCommand("show", time.UnixMicro(200))},
		{slavePlayURL(raw, 200, port), nil},
		{slavePlayURL(raw, 100, port), nil},
		{"/api/static?value=0&commandTimeMicro=300", commandStatic(false)},
		{slavePlayURL(raw, 200, port), nil},
		{"/api/static?value=1&commandTimeMicro=300", nil},
		{"/api/static?value=1&commandTimeMicro=250", nil},
		{slavePlayURL(raw, 400, port), timingCommand("show", time.UnixMicro(400))},
		{"/api/static?value=1&commandTimeMicro=300", nil},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, slaveRequest(tc.url))
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
		if tc.want == nil {
			require.Empty(t, controller.commandChannel)
		} else {
			require.Len(t, controller.commandChannel, 1)
			require.Equal(t, tc.want, <-controller.commandChannel)
		}
	}
}

func TestSlaveConcurrentDuplicateCommands(t *testing.T) {
	const raw = `{"version":"3","tracks":{}}`
	handler, controller := slaveCommandHandler(t, slaveConfig())
	port := timingMaster(t, "show")
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, slaveRequest(slavePlayURL(raw, 200, port)))
			if response.Code != http.StatusNoContent {
				t.Errorf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
	wg.Wait()
	require.Len(t, controller.commandChannel, 1)
}

func TestSlaveRemapDuringDownload(t *testing.T) {
	config := slaveConfig("old")
	handler, controller := slaveCommandHandler(t, config)
	var downloads atomic.Int32
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downloads.Add(1) == 1 {
			config.toml.Store(&ConfigTOML{Role: RoleSlave, Tracks: []string{"new"}})
		}
		w.Write((&Playback{}).encodeTracks(r.URL.Query()["track"]))
	}))
	defer master.Close()
	path := slavePlayURL("revision", 200, commandTestSlave(master).Port)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, slaveRequest(path))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Empty(t, controller.commandChannel)

	// The master can retry the same timestamp using the new mapping.
	retry := httptest.NewRecorder()
	handler.ServeHTTP(retry, slaveRequest(path))
	require.Equal(t, http.StatusNoContent, retry.Code)
	require.EqualValues(t, 2, downloads.Load())
	require.Len(t, controller.commandChannel, 1)
	tracks := (<-controller.commandChannel).(commandPlay).sequence.Tracks
	require.Contains(t, tracks, "new")
	require.NotContains(t, tracks, "old")
}

func TestSlaveNewerStopSupersedesDownloadingPlay(t *testing.T) {
	t.Run("master", func(t *testing.T) {
		testStopDuringDownload(t, "/api/static?value=0&commandTimeMicro=300")
	})
	t.Run("manual", func(t *testing.T) {
		testStopDuringDownload(t, "/api/static")
	})
}

func testStopDuringDownload(t *testing.T, stopURL string) {
	t.Helper()
	const raw = `{"version":"3","tracks":{},"extra":true}`
	handler, controller := slaveCommandHandler(t, slaveConfig())
	var downloads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downloads.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Write((&Playback{}).encodeTracks(nil))
	}))
	defer master.Close()
	// Release even if an assertion fails before the download completes.
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	port := commandTestSlave(master).Port
	request := slaveRequest(slavePlayURL(raw, 200, port))
	playResponse := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(playResponse, request)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, stopURL, nil))
	require.Equal(t, http.StatusNoContent, response.Code)
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("play request did not finish")
	}
	require.Equal(t, http.StatusNoContent, playResponse.Code)
	require.Len(t, controller.commandChannel, 1)
	require.Equal(t, commandStatic(false), <-controller.commandChannel)
	replay := httptest.NewRecorder()
	handler.ServeHTTP(replay, slaveRequest(slavePlayURL(raw, 400, port)))
	require.Equal(t, http.StatusNoContent, replay.Code)
	require.EqualValues(t, 2, downloads.Load(), "a superseded download must not populate the cache")
	require.Len(t, controller.commandChannel, 1)
	require.Equal(t, timingCommand("show", time.UnixMicro(400)), <-controller.commandChannel)
}

func TestSlaveLostAcknowledgementDoesNotRestartPlayback(t *testing.T) {
	const raw = `{"version":"3","tracks":{}}`
	handler, controller := slaveCommandHandler(t, slaveConfig())
	port := timingMaster(t, "show")
	var calls atomic.Int32
	slave := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		w.WriteHeader(response.Code)
	}))
	defer slave.Close()
	requestURL, err := url.Parse(slavePlayURL(raw, 200, port))
	require.NoError(t, err)
	require.NoError(t, sendSlaveCommand(t.Context(), commandTestSlave(slave), requestURL.Path, requestURL.RawQuery))
	require.EqualValues(t, 2, calls.Load())
	require.Len(t, controller.commandChannel, 1)
}

func TestSlaveDownloadFailures(t *testing.T) {
	for _, tc := range []string{"http error", "invalid data", "truncated", "cancelled", "redirect"} {
		t.Run(tc, func(t *testing.T) {
			handler, controller := slaveCommandHandler(t, slaveConfig())
			var downloads atomic.Int32
			master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if downloads.Add(1) == 1 {
					switch tc {
					case "http error":
						w.WriteHeader(http.StatusNotFound)
						return
					case "invalid data":
						w.Write([]byte("not a sequence"))
						return
					case "truncated":
						w.Header().Set("Content-Length", "22")
					case "redirect":
						http.Redirect(w, r, "/other", http.StatusFound)
						return
					}
				}
				w.Write((&Playback{}).encodeTracks(nil))
			}))
			defer master.Close()
			port := commandTestSlave(master).Port
			path := slavePlayURL("revision", 200, port)
			request := slaveRequest(path)
			if tc == "cancelled" {
				ctx, cancel := context.WithCancel(request.Context())
				cancel()
				request = request.WithContext(ctx)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Empty(t, controller.commandChannel)
			if tc == "cancelled" {
				require.Zero(t, downloads.Load())
			} else {
				require.EqualValues(t, 1, downloads.Load())
			}

			retry := httptest.NewRecorder()
			handler.ServeHTTP(retry, slaveRequest(path))
			require.Equal(t, http.StatusNoContent, retry.Code)
			require.Len(t, controller.commandChannel, 1)
		})
	}
}
