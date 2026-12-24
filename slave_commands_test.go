package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func commandTestSlave(server *httptest.Server) Slave {
	addr := server.Listener.Addr().(*net.TCPAddr)
	ip, _ := netip.AddrFromSlice(addr.IP)
	return Slave{Hostname: "test", Addrs: []netip.Addr{ip.Unmap()}, Port: addr.Port}
}

func TestSlaveRegistryCommands(t *testing.T) {
	requests := make(chan *url.URL, 8)
	newServer := func() *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- r.URL
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)
		return server
	}
	registry := &SlaveRegistry{masterPort: 1225, slaves: map[string]Slave{
		"roof":  commandTestSlave(newServer()),
		"fence": commandTestSlave(newServer()),
	}}
	startedAt := time.UnixMicro(123456789)
	for _, tc := range []struct {
		name  string
		send  func()
		path  string
		query url.Values
	}{
		{"play", func() {
			registry.Play(t.Context(), "A & B + snow", strings.Repeat("ab", 32), startedAt, SlaveAssignments{"test": {"A", "B", "A"}})
		}, "/api/playSlave", url.Values{
			"name": {"A & B + snow"}, "track": {"A", "B", "A"}, "slaveStartTimeMicro": {"123456789"},
			"sha256": {strings.Repeat("ab", 32)}, "masterPort": {"1225"},
		}},
		{"on", func() { registry.Static(t.Context(), true) }, "/api/static", url.Values{"value": {"1"}}},
		{"off", func() { registry.Static(t.Context(), false) }, "/api/static", url.Values{"value": {"0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.send()
			for range 2 {
				select {
				case request := <-requests:
					require.Equal(t, tc.path, request.Path)
					query := request.Query()
					if tc.path == "/api/static" {
						stamp, err := UnmarshalStartTime(query.Get("commandTimeMicro"))
						require.NoError(t, err)
						require.WithinDuration(t, time.Now(), stamp, 3*time.Second)
						query.Del("commandTimeMicro")
					}
					require.Equal(t, tc.query, query)
				case <-time.After(3 * time.Second):
					t.Fatal("missing slave command")
				}
			}
		})
	}
}

func TestSlaveCommandAddressFallback(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	slave := commandTestSlave(server)
	// No listener on this loopback address; the second address must be tried.
	slave.Addrs = append([]netip.Addr{netip.MustParseAddr("127.0.0.2")}, slave.Addrs...)
	require.NoError(t, sendSlaveCommand(t.Context(), slave, "/api/static", "value=1"))
	require.EqualValues(t, 1, calls.Load())
}

func TestMasterRoutesByHostnameAndReloadsAssignments(t *testing.T) {
	registry := &SlaveRegistry{masterPort: 1225, slaves: make(map[string]Slave)}
	requests := make(map[string]chan *url.URL)
	for _, host := range []string{"front", "back", "spare"} {
		inbox := make(chan *url.URL, 4)
		requests[host] = inbox
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if host == "spare" {
				t.Error("play reached an unassigned device")
			}
			inbox <- r.URL
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)
		device := commandTestSlave(server)
		device.Hostname = host
		registry.slaves["service-"+host] = device
	}
	receive := func(host string) *url.URL {
		t.Helper()
		select {
		case request := <-requests[host]:
			return request
		case <-time.After(2 * time.Second):
			t.Fatalf("no command for %s", host)
			return nil
		}
	}

	fs := NewGomasMemFS()
	require.NoError(t, fs.MkdirAll("/data", 0755))
	cfg := &Config{fs: fs, tomlPath: "/gomas.toml", getEnv: func(string) string { return "" }}
	const base = "role = \"master\"\ndata_dir = \"/data\"\n[slaves]\n"
	require.NoError(t, cfg.WriteToml(base+`front = ["B", "A", "B"]
back = ["C"]`))
	handler, err := NewServerHandler(cfg, BuildInfo{}, nil, NewStorage(fs, cfg), registry)
	require.NoError(t, err)
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Contains(t, page.Body.String(), "B · A · B")
	require.Equal(t, 1, strings.Count(page.Body.String(), "Unassigned"))

	registry.Play(t.Context(), "song", "hash", time.UnixMicro(100), cfg.Assignments())
	require.Equal(t, []string{"B", "A", "B"}, receive("front").Query()["track"])
	require.Equal(t, []string{"C"}, receive("back").Query()["track"])

	update := httptest.NewRecorder()
	handler.ServeHTTP(update, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(base+`back = ["D", "C"]`)))
	require.Equal(t, http.StatusOK, update.Code, update.Body.String())
	registry.Play(t.Context(), "song", "hash", time.UnixMicro(200), cfg.Assignments())
	require.Equal(t, []string{"D", "C"}, receive("back").Query()["track"])
	stop := receive("front")
	require.Equal(t, "/api/static", stop.Path)
	require.Equal(t, "0", stop.Query().Get("value"))
	require.Equal(t, "200", stop.Query().Get("commandTimeMicro"))
}

func TestSlaveCommandDoesNotRetrySuccessOrPermanentErrors(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusBadRequest, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/another-command")
				w.WriteHeader(status)
			}))
			defer server.Close()
			slave := commandTestSlave(server)
			slave.Addrs = append(slave.Addrs, slave.Addrs[0])
			err := sendSlaveCommand(t.Context(), slave, "/api/playSlave", "")
			if status == http.StatusNoContent {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, http.StatusText(status))
			}
			require.EqualValues(t, 1, calls.Load(), "success, permanent errors and redirects must not resend the command")
		})
	}
}

func TestSlaveRegistrySlowPeerDoesNotBlockOthers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	slowStarted := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(slowStarted)
		<-r.Context().Done()
	}))
	defer slow.Close()
	// Cancel before Close waits for the deliberately stalled request.
	defer cancel()
	fastCalled := make(chan struct{})
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(fastCalled)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer fast.Close()
	registry := &SlaveRegistry{slaves: map[string]Slave{
		"slow": commandTestSlave(slow), "fast": commandTestSlave(fast),
	}}
	registry.Static(ctx, true)
	for _, received := range []chan struct{}{slowStarted, fastCalled} {
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatal("one slave blocked another")
		}
	}
}

func TestSlaveCommandCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- sendSlaveCommand(ctx, commandTestSlave(server), "/api/static", "") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach slave")
	}
	cancel()
	select {
	case err := <-result:
		require.True(t, errors.Is(err, context.Canceled), "%v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("request did not cancel")
	}
}

func TestSlaveConnectionFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slave := Slave{Addrs: []netip.Addr{
			netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"),
		}, Port: 1225}
		ctx, cancel := context.WithTimeout(t.Context(), slaveCommandTimeout)
		defer cancel()
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		started := time.Now()
		var endpoints []string
		conn, err := dialSlave(ctx, slave, "tcp", func(ctx context.Context, network, endpoint string) (net.Conn, error) {
			require.Equal(t, "tcp", network)
			endpoints = append(endpoints, endpoint)
			if len(endpoints) < 2 {
				return nil, errors.New("connection refused")
			}
			// A slow successful connection must survive the old one-second limit.
			time.Sleep(2 * time.Second)
			require.NoError(t, ctx.Err())
			return client, nil
		})
		require.NoError(t, err)
		require.Same(t, client, conn)
		require.Equal(t, []string{"192.0.2.1:1225", "192.0.2.2:1225"}, endpoints)
		require.Equal(t, 2*time.Second, time.Since(started))
	})
}

func TestSlaveConnectionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), slaveCommandTimeout)
		defer cancel()
		slave := Slave{Addrs: []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}, Port: 1225}
		started := time.Now()
		var attempts []time.Duration
		conn, err := dialSlave(ctx, slave, "tcp", func(ctx context.Context, _, _ string) (net.Conn, error) {
			attemptStarted := time.Now()
			<-ctx.Done()
			attempts = append(attempts, time.Since(attemptStarted))
			return nil, ctx.Err()
		})
		require.Nil(t, conn)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 6*time.Second, time.Since(started))
		require.Equal(t, []time.Duration{3 * time.Second, 3 * time.Second}, attempts, "each address must be tried only once")
	})
}

func TestSlaveConnectionCancellation(t *testing.T) {
	for _, duringDial := range []bool{false, true} {
		t.Run(fmt.Sprintf("duringDial=%t", duringDial), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				slave := Slave{Addrs: []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}, Port: 1225}
				if !duringDial {
					cancel()
				}
				calls := 0
				var err error
				go func() {
					_, err = dialSlave(ctx, slave, "tcp", func(ctx context.Context, _, _ string) (net.Conn, error) {
						calls++
						<-ctx.Done()
						return nil, ctx.Err()
					})
				}()
				synctest.Wait()
				cancel()
				synctest.Wait()
				require.ErrorIs(t, err, context.Canceled)
				if duringDial {
					require.Equal(t, 1, calls, "cancellation must prevent trying the next address")
				} else {
					require.Zero(t, calls, "canceled requests must not connect")
				}
			})
		})
	}
}

func TestSlaveRegistryNewCommandCancelsPrevious(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	received := make(chan *url.URL, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/playSlave" {
			close(started)
			<-r.Context().Done()
			close(canceled)
			return
		}
		received <- r.URL
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	registry := &SlaveRegistry{masterPort: 1225, slaves: map[string]Slave{"roof": commandTestSlave(server)}}
	registry.Play(ctx, "show", "hash", time.Now(), SlaveAssignments{"test": {"Roof"}})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("play command did not arrive")
	}
	registry.Static(ctx, false)
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("previous command was not canceled")
	}
	select {
	case request := <-received:
		require.Equal(t, "/api/static", request.Path)
		require.Equal(t, "0", request.Query().Get("value"))
	case <-time.After(3 * time.Second):
		t.Fatal("new command did not arrive")
	}
}

func TestSlaveCommandRetriesHTTPFailures(t *testing.T) {
	for _, failure := range []string{"server error", "lost response", "truncated response"} {
		t.Run(failure, func(t *testing.T) {
			var calls atomic.Int32
			query := "name=show&slaveStartTimeMicro=123456789"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RawQuery != query {
					t.Errorf("retry changed command: %s", r.URL.RawQuery)
				}
				if calls.Add(1) == 1 {
					switch failure {
					case "server error":
						w.WriteHeader(http.StatusServiceUnavailable)
					case "lost response":
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
					case "truncated response":
						w.Header().Set("Content-Length", "100")
						w.Write([]byte("partial"))
					}
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			require.NoError(t, sendSlaveCommand(t.Context(), commandTestSlave(server), "/api/playSlave", query))
			require.EqualValues(t, 2, calls.Load())
		})
	}
}
