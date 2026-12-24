package main

import (
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
)

type testSpeaker struct{}

func (testSpeaker) Play(r io.ReadCloser) (time.Time, error) {
	return time.Now(), r.Close()
}
func (testSpeaker) Stop()  {}
func (testSpeaker) Close() {}

type testLights struct {
	outputs []string
	frames  chan []bool
}

func (l *testLights) SetTracks(names []string) error { l.outputs = names; return nil }
func (l *testLights) Execute(frame map[string]bool) {
	states := make([]bool, len(l.outputs))
	for i, name := range l.outputs {
		states[i] = frame[name]
	}
	l.frames <- states
}
func (*testLights) SetAll(bool) {}

type masterLights struct{ allOn atomic.Bool }

func (*masterLights) SetTracks([]string) error       { return nil }
func (lights *masterLights) Execute(map[string]bool) {}
func (lights *masterLights) SetAll(on bool)          { lights.allOn.Store(on) }

// Exercise the actual play command, callback, cache and GPIO loop over HTTP.
// Only the master has a filesystem. No discovery, audio hardware or pins needed.
func TestMasterAndGoSlave(t *testing.T) {
	const name = "A & B + snow#one"
	const track = "É & + #"
	const raw = `{"version":"3","tracks":{
		"É & + #":{"keyframes":[{"ts":0,"value":1}]},
		"Other":{"keyframes":[{"ts":0,"value":1}]},
		"Unmapped":{"keyframes":[{"ts":60,"value":1}]}
	}}`
	cfg := slaveConfig()
	lights := &testLights{frames: make(chan []bool, 10)}
	slaveController := NewController(t.Context(), cfg, nil, testSpeaker{}, lights, nil)
	slaveHandler, err := NewServerHandler(cfg, BuildInfo{}, slaveController, nil, nil)
	require.NoError(t, err)
	slave := httptest.NewServer(slaveHandler)
	defer slave.Close()

	masterConfig := &Config{getEnv: func(string) string { return "" }}
	assign := func(tracks ...string) {
		masterConfig.toml.Store(&ConfigTOML{Role: RoleMaster, Tracks: []string{"Other"}, Slaves: SlaveAssignments{"test": tracks}})
	}
	assign(track, "missing", track)
	storage := &Storage{fs: afero.NewMemMapFs()}
	for _, id := range []string{name, "second"} {
		require.NoError(t, storage.WriteRawShowData(id, strings.NewReader(raw)))
		require.NoError(t, storage.WriteAudio(id, strings.NewReader("audio")))
	}
	registry := &SlaveRegistry{slaves: map[string]Slave{"slave": commandTestSlave(slave)}}
	local := &masterLights{}
	controller := NewController(t.Context(), masterConfig, storage, testSpeaker{}, local, registry)
	handler, err := NewServerHandler(masterConfig, BuildInfo{}, controller, storage, registry)
	require.NoError(t, err)
	var downloads atomic.Int32
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		expected := url.Values{"track": distinctTracks(masterConfig.Assignments().For("test"))}
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/playback") || r.URL.RawQuery != expected.Encode() {
			t.Errorf("unexpected download: %s %s", r.Method, r.URL)
		}
		handler.ServeHTTP(w, r)
	}))
	defer master.Close()
	registry.masterPort = commandTestSlave(master).Port

	play := func(id string, want []bool, count int32) {
		t.Helper()
		controller.Play(id)
		select {
		case frame := <-lights.frames:
			require.Equal(t, want, frame)
		case <-time.After(3 * time.Second):
			t.Fatal("no GPIO frame from slave")
		}
		require.Equal(t, count, downloads.Load())
	}

	on := []bool{true, false, true}
	play(name, on, 1)
	play("second", on, 1) // Different names with the same show hash share cues.
	play(name, on, 1)
	edited := strings.Replace(raw, `"value":1`, `"value":0`, 1)
	require.NoError(t, storage.WriteRawShowData(name, strings.NewReader(edited)))
	play(name, []bool{false, false, false}, 2)
	play("second", on, 2)

	// Identical distinct names can still drive different physical pins.
	assign(track, track, "missing")
	play("second", []bool{true, true, false}, 3)
	assign("missing", track)
	play("second", []bool{false, true}, 4)
	assign(track, "missing", track)
	play("second", on, 4) // Switching back reuses the first mapping.

	// A failed switch must stop the previous sequence on both devices.
	require.False(t, local.allOn.Load())
	require.NoError(t, storage.WriteRawShowData("missing MP3", strings.NewReader(raw)))
	controller.Play("missing MP3")
	require.Eventually(t, func() bool {
		return controller.State() == StateIdle && local.allOn.Load() && slaveController.State() == StateIdle
	}, 2*time.Second, time.Millisecond)

	play("second", on, 4)
	controller.Static(false)
	require.Eventually(t, func() bool { return slaveController.State() == StateIdle }, 2*time.Second, time.Millisecond)
}

func TestDecodeTracks(t *testing.T) {
	hexData, err := os.ReadFile("testdata/playback.hex")
	require.NoError(t, err)
	data, err := hex.DecodeString(strings.TrimSpace(string(hexData)))
	require.NoError(t, err)
	names := []string{"Roof 1", "Roof 2", "Roof 3", "roof 1", "missing", "Roof 7", "Roof 8"}
	seq, err := decodeTracks(data, names)
	require.NoError(t, err)
	require.Equal(t, 2.0, seq.LastKeyframeTime)
	require.Len(t, seq.Tracks, len(names))
	require.Equal(t, []ShowKeyframe{{Timestamp: 0, Value: 1}, {Timestamp: 0.5}}, seq.Tracks["Roof 1"])
	require.Equal(t, []ShowKeyframe{{Timestamp: 0.5, Value: 1}, {Timestamp: 1}}, seq.Tracks["Roof 2"])
	for _, name := range names[2:] {
		require.Contains(t, seq.Tracks, name)
		require.Empty(t, seq.Tracks[name])
	}

	for n := range data {
		_, err := decodeTracks(data[:n], names)
		require.Error(t, err, "truncated at byte %d", n)
	}
	for label, corrupt := range map[string]func([]byte){
		"wrong magic":      func(b []byte) { b[0] = 0 },
		"invalid duration": func(b []byte) { binary.LittleEndian.PutUint64(b[4:], math.Float64bits(math.NaN())) },
		"name length":      func(b []byte) { binary.LittleEndian.PutUint32(b[12:], math.MaxUint32) },
		"wrong track":      func(b []byte) { b[16] = 'r' },
		"impossible count": func(b []byte) { binary.LittleEndian.PutUint32(b[22:], math.MaxUint32) },
		"nan timestamp":    func(b []byte) { binary.LittleEndian.PutUint64(b[26:], math.Float64bits(math.NaN())) },
		"out of order":     func(b []byte) { binary.LittleEndian.PutUint64(b[26:], math.Float64bits(1)) },
		"past end":         func(b []byte) { binary.LittleEndian.PutUint64(b[35:], math.Float64bits(3)) },
		"invalid value":    func(b []byte) { b[34] = 2 },
	} {
		t.Run(label, func(t *testing.T) {
			b := slices.Clone(data)
			corrupt(b)
			_, err := decodeTracks(b, names)
			require.Error(t, err)
		})
	}
	_, err = decodeTracks(append(data, 0), names)
	require.Error(t, err)
}
