package main_test

import (
	"context"
	gomas "gregoryjjb/gomas"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
)

type mockAudioPlayer struct{}

func TestEditorURL(t *testing.T) {
	for _, tc := range []struct {
		name, env, url, origin string
	}{
		{"default", "", "https://shimmer.brisebois.dev", "https://shimmer.brisebois.dev"},
		{"local", "http://localhost:5173", "http://localhost:5173", "http://localhost:5173"},
		{"path", "https://example.com/editor/", "https://example.com/editor/", "https://example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := newTestConfig(t, gomas.Flags{}, map[string]string{"GOMAS_EDITOR_URL": tc.env}, `data_dir = "/data"`)
			require.Equal(t, tc.url, config.EditorURL())
			fs := gomas.NewGomasMemFS()
			require.NoError(t, fs.MkdirAll("/data/songs", 0755))
			handler, err := gomas.NewServerHandler(config, gomas.BuildInfo{}, nil, gomas.NewStorage(fs, config), &gomas.SlaveRegistry{})
			require.NoError(t, err)
			page := httptest.NewRecorder()
			handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/", nil))
			require.Equal(t, http.StatusOK, page.Code)
			require.Contains(t, page.Body.String(), `const shimmerURL = "`+tc.url+`";`)

			for _, origin := range []string{tc.origin, "https://shimmer.brisebois.dev", "http://localhost:5173", "https://unrelated.example"} {
				get := httptest.NewRequest(http.MethodGet, "/api", nil)
				get.Header.Set("Origin", origin)
				getResponse := httptest.NewRecorder()
				handler.ServeHTTP(getResponse, get)
				require.Equal(t, http.StatusOK, getResponse.Code)
				req := httptest.NewRequest(http.MethodOptions, "/api/shows/show/data", nil)
				req.Header.Set("Origin", origin)
				req.Header.Set("Access-Control-Request-Method", "PUT")
				req.Header.Set("Access-Control-Request-Headers", "content-type")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				if origin != "https://unrelated.example" {
					require.Equal(t, origin, getResponse.Header().Get("Access-Control-Allow-Origin"))
					require.Equal(t, origin, response.Header().Get("Access-Control-Allow-Origin"))
					require.Equal(t, "PUT", response.Header().Get("Access-Control-Allow-Methods"))
					require.Equal(t, "Content-Type", response.Header().Get("Access-Control-Allow-Headers"))
				} else {
					require.Empty(t, getResponse.Header().Get("Access-Control-Allow-Origin"))
					require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
				}
			}
		})
	}
}

func TestInvalidEditorURL(t *testing.T) {
	for _, value := range []string{"/editor", "javascript:alert(1)", "https://"} {
		t.Run(value, func(t *testing.T) {
			config := newTestConfig(t, gomas.Flags{}, map[string]string{"GOMAS_EDITOR_URL": value}, `data_dir = "/data"`)
			_, err := gomas.NewServerHandler(config, gomas.BuildInfo{}, nil, nil, &gomas.SlaveRegistry{})
			require.ErrorContains(t, err, "GOMAS_EDITOR_URL")
		})
	}
}

func TestHTMLPages(t *testing.T) {
	config := newTestConfig(t, gomas.Flags{}, nil, `data_dir = "/data"
role = "master"`)
	fs := gomas.NewGomasMemFS()
	require.NoError(t, fs.MkdirAll("/data/songs", 0755))
	handler, err := gomas.NewServerHandler(config, gomas.BuildInfo{}, nil, gomas.NewStorage(fs, config), &gomas.SlaveRegistry{})
	require.NoError(t, err)
	hostname, err := os.Hostname()
	require.NoError(t, err)
	for _, path := range []string{"/", "/config", "/logs"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "</html>")
			if path == "/" {
				require.Contains(t, w.Body.String(), hostname)
				require.Contains(t, w.Body.String(), "No slaves discovered")
			}
			if path == "/logs" {
				require.Contains(t, w.Body.String(), "const lines = [")
			}
		})
	}
}

func (mockAudioPlayer) Play(r io.ReadCloser) (time.Time, error) {
	return time.Now(), nil
}

func (mockAudioPlayer) Stop()  {}
func (mockAudioPlayer) Close() {}

func newTestConfig(t *testing.T, flags gomas.Flags, env map[string]string, toml string) *gomas.Config {
	fs := gomas.NewGomasMemFS()

	require.NoError(t, fs.Mkdir("/data", 0777))
	require.NoError(t, afero.WriteFile(fs, "/gomas.toml", []byte(toml), 0777))

	c, err := gomas.NewConfig(fs, flags, func(s string) string { return env[s] })
	require.NoError(t, err)

	return c
}

func TestServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	config := newTestConfig(t,
		gomas.Flags{},
		nil,
		`data_dir = "/data"
pinout = [17]
tracks = ["Roof 1"]`,
	)

	fs := gomas.NewGomasMemFS()
	require.NoError(t, fs.MkdirAll("/data/songs", 0755))

	buildInfo := gomas.BuildInfo{
		Version: "0.0.0",
	}
	storage := gomas.NewStorage(fs, config)
	controller := gomas.NewController(ctx, config, storage, mockAudioPlayer{}, mockGPIO{}, &gomas.SlaveRegistry{})

	handler, err := gomas.NewServerHandler(config, buildInfo, controller, storage, &gomas.SlaveRegistry{})
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	testShowAPI(t, storage, server.URL)
}

func TestServerCancelledContext(t *testing.T) {
	config := newTestConfig(t, gomas.Flags{}, map[string]string{"PORT": "0"}, "data_dir = \"/data\"")
	fs := gomas.NewGomasMemFS()
	storage := gomas.NewStorage(fs, config)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A cancelled startup must release its randomly allocated HTTP listener.
	err := gomas.StartServer(ctx, config, gomas.BuildInfo{}, nil, storage, &gomas.SlaveRegistry{})
	require.ErrorIs(t, err, context.Canceled)
}
