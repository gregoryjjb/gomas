package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/betamos/zeroconf"
	"github.com/rs/zerolog/log"
)

const slaveService = "_gomas._tcp"

const (
	slaveCommandTimeout = 30 * time.Second
	slaveRequestTimeout = 10 * time.Second
	slaveConnectTimeout = 3 * time.Second
	slaveRetryDelay     = 500 * time.Millisecond
)

// Slave describes the addresses and HTTP port of a discovered service.
type Slave struct {
	Hostname string
	Addrs    []netip.Addr
	Port     int
}

// SlaveRegistry is keyed by full DNS-SD service instance name.
// Only the master discovers peers and sends commands. Its zero value is usable.
type SlaveRegistry struct {
	mu            sync.RWMutex
	slaves        map[string]Slave
	masterPort    int
	commandCancel context.CancelFunc
	playing       SlaveAssignments
}

// Snapshot returns a copy of the currently discovered slaves.
func (s *SlaveRegistry) Snapshot() map[string]Slave {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := maps.Clone(s.slaves)
	for service, slave := range snapshot {
		slave.Addrs = slices.Clone(slave.Addrs)
		snapshot[service] = slave
	}
	return snapshot
}

// A command supersedes retries of the previous one. Keep its assignment
// snapshot so we can stop a device removed from the next show.
func (s *SlaveRegistry) beginCommand(ctx context.Context, next SlaveAssignments) (context.Context, SlaveAssignments) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commandCancel != nil {
		s.commandCancel()
	}
	ctx, s.commandCancel = context.WithCancel(ctx)
	previous := s.playing
	s.playing = next
	return ctx, previous
}

func (s *SlaveRegistry) Play(ctx context.Context, id, hash string, startTime time.Time, assignments SlaveAssignments) {
	s.mu.RLock()
	masterPort := s.masterPort
	s.mu.RUnlock()
	if masterPort == 0 {
		log.Error().Msg("Cannot notify slaves before the master's HTTP listener is ready")
		return
	}
	ctx, previous := s.beginCommand(ctx, assignments)
	for service, slave := range s.Snapshot() {
		tracks := assignments.For(slave.Hostname)
		if len(tracks) == 0 {
			if len(previous.For(slave.Hostname)) > 0 {
				notifySlave(ctx, service, slave, "/api/static", staticQuery(false, startTime))
			}
			continue
		}
		notifySlave(ctx, service, slave, "/api/playSlave", url.Values{
			"name":                {id},
			"sha256":              {hash},
			"masterPort":          {strconv.Itoa(masterPort)},
			"slaveStartTimeMicro": {MarshalStartTime(startTime)},
			"track":               tracks,
		})
	}
}

func staticQuery(state bool, when time.Time) url.Values {
	value := "0"
	if state {
		value = "1"
	}
	return url.Values{"value": {value}, "commandTimeMicro": {MarshalStartTime(when)}}
}

// Manual static commands still control all devices. Automatic stops only
// affect slaves that were assigned to the show.
func (s *SlaveRegistry) Static(ctx context.Context, state bool) {
	s.stop(ctx, state, true)
}

func (s *SlaveRegistry) stop(ctx context.Context, state, all bool) {
	ctx, previous := s.beginCommand(ctx, nil)
	query := staticQuery(state, time.Now())
	for service, slave := range s.Snapshot() {
		if all || len(previous.For(slave.Hostname)) > 0 {
			notifySlave(ctx, service, slave, "/api/static", query)
		}
	}
}

func notifySlave(ctx context.Context, service string, slave Slave, path string, query url.Values) {
	encoded := query.Encode()
	go func() {
		if err := sendSlaveCommand(ctx, slave, path, encoded); err != nil && !errors.Is(err, context.Canceled) {
			log.Error().Err(err).Str("service", service).Str("path", path).Msg("Failed to notify slave")
		}
	}()
}

// Retries preserve the timestamp so slaves can discard duplicate commands.
func sendSlaveCommand(ctx context.Context, slave Slave, path, query string) error {
	if len(slave.Addrs) == 0 {
		return errors.New("slave has no addresses")
	}
	ctx, cancel := context.WithTimeout(ctx, slaveCommandTimeout)
	defer cancel()
	for {
		attempt, cancel := context.WithTimeout(ctx, slaveRequestTimeout)
		retry, err := sendSlaveCommandAttempt(attempt, slave, path, query)
		cancel()
		if err == nil || !retry {
			return err
		}
		log.Debug().Err(err).Msg("Slave command failed; retrying")
		timer := time.NewTimer(slaveRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func sendSlaveCommandAttempt(ctx context.Context, slave Slave, path, query string) (bool, error) {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
			// Transport detaches its dial context from request cancellation. Use
			// our command context so a newer command also stops pending retries.
			return dialSlave(ctx, slave, network, new(net.Dialer).DialContext)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	u := url.URL{
		Scheme:   "http",
		Host:     netip.AddrPortFrom(slave.Addrs[0], uint16(slave.Port)).String(),
		Path:     path,
		RawQuery: query,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("slave returned %s", resp.Status)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return true, err
}

// Try each advertised address once; the HTTP request loop handles retries.
func dialSlave(ctx context.Context, slave Slave, network string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	var failures []error
	for _, addr := range slave.Addrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, cancel := context.WithTimeout(ctx, slaveConnectTimeout)
		endpoint := netip.AddrPortFrom(addr, uint16(slave.Port)).String()
		conn, err := dial(attempt, network, endpoint)
		cancel()
		if err == nil {
			return conn, nil
		}
		failures = append(failures, err)
	}
	return nil, errors.Join(failures...)
}

// Start enables discovery for the configured role. The returned stop function
// cancels discovery and waits for its resources to close. Call once per registry.
// Slaves advertise the bound HTTP address and keep no registry of peers.
func (s *SlaveRegistry) Start(ctx context.Context, role Role, address *net.TCPAddr) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var client *zeroconf.Client
	var err error
	switch role {
	case RoleStandalone:
		return func() {}, nil
	case RoleMaster:
		// Keep one browser running. It backs off discovery queries and refreshes
		// records according to their advertised TTLs, reporting expiry/goodbyes.
		client, err = zeroconf.New().Network("udp4").
			Browse(s.observe, zeroconf.NewType(slaveService)).Open()
	case RoleSlave:
		client, err = advertiseSlave(address)
	default:
		return nil, fmt.Errorf("invalid discovery role %q", role)
	}
	if err != nil {
		return nil, err
	}

	if role == RoleMaster && address != nil {
		s.mu.Lock()
		s.masterPort = address.Port
		s.mu.Unlock()
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		if err := client.Close(); err != nil {
			log.Error().Err(err).Msg("Closing slave discovery")
		}
	}()
	return func() { cancel(); <-done }, nil
}

func (s *SlaveRegistry) observe(event zeroconf.Event) {
	if event.Service == nil || event.Name == "" {
		return
	}
	switch event.Op {
	case zeroconf.OpAdded, zeroconf.OpUpdated:
		if event.Port == 0 {
			return
		}
	case zeroconf.OpRemoved:
	default:
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	service := event.Service.String()
	if event.Op == zeroconf.OpRemoved {
		delete(s.slaves, service)
		log.Info().Str("service", service).Msg("Slave disappeared")
		return
	}
	var addrs []netip.Addr
	for _, ip := range event.Addrs {
		ip = ip.Unmap()
		if !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
			continue
		}
		addrs = append(addrs, ip)
	}
	if len(addrs) == 0 {
		delete(s.slaves, service)
		return
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	addrs = slices.Compact(addrs)
	if s.slaves == nil {
		s.slaves = make(map[string]Slave)
	}
	// Updates replace the complete address set without changing the service key.
	hostname := strings.TrimSuffix(event.Hostname, ".")
	for _, field := range event.Text {
		if value, ok := strings.CutPrefix(field, "hostname="); ok && value != "" {
			hostname = value
			break
		}
	}
	s.slaves[service] = Slave{Hostname: hostname, Addrs: addrs, Port: int(event.Port)}
	log.Info().Str("service", service).Msg("Slave discovery updated")
}

func advertiseSlave(address *net.TCPAddr) (*zeroconf.Client, error) {
	if address == nil || address.Port < 1 || address.Port > 65535 {
		return nil, fmt.Errorf("slave discovery requires a bound HTTP port")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var selected []net.Interface
	var ips []netip.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		found := false
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil || ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			if len(address.IP) != 0 && !address.IP.IsUnspecified() && !address.IP.Equal(ip) {
				continue
			}
			parsed, _ := netip.AddrFromSlice(ip)
			ips = append(ips, parsed.Unmap())
			found = true
		}
		if found {
			selected = append(selected, iface)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("slave discovery requires HTTP listening on a LAN IPv4 address (check HOST)")
	}
	host := "gomas-" + strings.ReplaceAll(ips[0].String(), ".", "-")
	service := zeroconf.NewService(zeroconf.NewType(slaveService),
		fmt.Sprintf("%s-%d", host, address.Port), uint16(address.Port))
	service.Hostname = host + ".local"
	if hostname, err := os.Hostname(); err == nil {
		service.Text = []string{"hostname=" + hostname}
	}
	// For a wildcard HTTP listener let the library advertise each interface's
	// own addresses. A listener bound to one IP must advertise only that IP.
	if len(address.IP) != 0 && !address.IP.IsUnspecified() {
		service.Addrs = ips[:1]
	}
	return zeroconf.New().Network("udp4").
		Interfaces(func() ([]net.Interface, error) { return selected, nil }).
		Publish(service).Open()
}

func MarshalStartTime(t time.Time) string {
	return strconv.FormatInt(t.UnixMicro(), 10)
}

func UnmarshalStartTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}

	micros, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, err
	}

	return time.UnixMicro(micros), nil
}
