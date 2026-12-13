package main_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	gomas "gregoryjjb/gomas"

	"github.com/stretchr/testify/require"
)

type playbackAudio struct {
	mockAudioPlayer
	started chan struct{}
}

func (a playbackAudio) Play(r io.ReadCloser) (time.Time, error) {
	r.Close()
	close(a.started)
	return time.Now(), nil
}

func TestPlaybackTracks(t *testing.T) {
	config := newTestConfig(t, gomas.Flags{}, nil, `data_dir = "/data"
role = "master"`)
	storage := gomas.NewStorage(gomas.NewGomasMemFS(), config)
	raw, err := os.ReadFile("testdata/show-v3.json")
	require.NoError(t, err)
	require.NoError(t, storage.WriteRawShowData("test", bytes.NewReader(raw)))
	show, err := storage.ReadPlayback("test")
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(raw), show.SHA256)
	require.NoError(t, storage.WriteAudio("test", strings.NewReader("audio")))
	audio := playbackAudio{started: make(chan struct{})}
	registry := &gomas.SlaveRegistry{}
	controller := gomas.NewController(t.Context(), config, storage, audio, mockGPIO{}, registry)
	handler, err := gomas.NewServerHandler(config, gomas.BuildInfo{}, controller, storage, registry)
	require.NoError(t, err)
	get := func(path string, status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		if status == http.StatusOK {
			require.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
			require.Equal(t, strconv.Itoa(w.Body.Len()), w.Header().Get("Content-Length"))
		}
		return w.Body.Bytes()
	}
	const path = "/api/shows/test/playback"
	const selected = path + "?track=Roof%201&track=Roof+2&track=Roof+1&track=Roof+3&track=roof+1&track=missing&track=Roof+7&track=Roof+8"
	want, err := os.ReadFile("testdata/playback.hex")
	require.NoError(t, err)
	first := get(selected, 200)
	require.Equal(t, strings.TrimSpace(string(want)), hex.EncodeToString(first))
	require.Len(t, get(path, 200), 4+8)
	require.Contains(t, string(get(path+"?track=%C3%89%26%2B%23", 200)), "É&+#")
	for _, query := range []string{"?track=", "?track=+", "?track=Beat", "?track=%FF", "?track=a;b"} {
		get(path+query, 400)
	}
	get("/api/shows/missing/playback", 404)

	// The active snapshot survives edits, and is dropped on stop.
	controller.Play("test")
	select {
	case <-audio.started:
	case <-time.After(time.Second):
		t.Fatal("audio did not start")
	}
	revision := `{"version":"3","tracks":{}}`
	require.NoError(t, storage.WriteRawShowData("test", strings.NewReader(revision)))
	require.Equal(t, first, get(selected, 200))
	controller.Static(false)
	require.Eventually(t, func() bool { return controller.State() == "idle" }, time.Second, time.Millisecond)
	require.NotEqual(t, first, get(selected, 200))
}
