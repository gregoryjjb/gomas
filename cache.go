package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cacheKey struct {
	hash    string
	outputs string // URL-encoded track parameters, including order and repetitions.
}

// Slave commands share one timeline. Only an accepted play can replace a
// cached revision, so a slow request cannot undo a newer play or stop.
type slaveCommands struct {
	config     *Config
	controller *Controller

	mu          sync.Mutex
	last        time.Time
	manualStops uint64
	shows       map[cacheKey]*LightSequence
}

func (s *slaveCommands) play(w http.ResponseWriter, r *http.Request) error {
	if s.config.Role() != RoleSlave {
		return fmt.Errorf("%w: slave role required, found: %q", ErrValidation, s.config.Role())
	}

	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return validationErr(err)
	}
	tracks := query["track"]
	if len(tracks) == 0 || len(tracks) > len(s.config.Pinout()) {
		return fmt.Errorf("%w: expected one track per assigned output, got %d tracks for %d pins", ErrValidation, len(tracks), len(s.config.Pinout()))
	}
	if err := validateTracks(tracks); err != nil {
		return validationErr(err)
	}
	name := query.Get("name")
	if err := ValidateShowName(name); err != nil {
		return err
	}
	hash := query.Get("sha256")
	digest, err := hex.DecodeString(hash)
	if err != nil || len(digest) != 32 {
		return fmt.Errorf("%w: sha256 must be a 64-character hex digest", ErrValidation)
	}
	hash = strings.ToLower(hash)

	startTimeStr := query.Get("slaveStartTimeMicro")
	if startTimeStr == "" {
		return fmt.Errorf("%w: slaveStartTimeMicro is required", ErrValidation)
	}
	startTime, err := UnmarshalStartTime(startTimeStr)
	if err != nil || startTime.IsZero() {
		return fmt.Errorf("%w: slaveStartTimeMicro must be a valid Unix microsecond timestamp", ErrValidation)
	}

	masterPort, err := strconv.Atoi(query.Get("masterPort"))
	if err != nil || masterPort < 1 || masterPort > 65535 {
		return fmt.Errorf("%w: masterPort must be between 1 and 65535", ErrValidation)
	}
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return fmt.Errorf("%w: invalid master remote address: %v", ErrValidation, err)
	}
	master := netip.AddrPortFrom(remote.Addr(), uint16(masterPort))
	if err := s.playAt(r.Context(), name, hash, tracks, master, startTime); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *slaveCommands) playAt(ctx context.Context, name, hash string, tracks []string, master netip.AddrPort, start time.Time) error {
	key := cacheKey{hash: hash, outputs: url.Values{"track": tracks}.Encode()}
	s.mu.Lock()
	if !start.After(s.last) {
		s.mu.Unlock()
		return nil
	}
	sequence := s.shows[key]
	manualStops := s.manualStops
	s.mu.Unlock()

	var err error
	if sequence == nil {
		sequence, err = downloadSequence(ctx, master, name, tracks)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !start.After(s.last) || manualStops != s.manualStops {
		return nil
	}
	if err != nil {
		return fmt.Errorf("download playback for %q: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.config.Role() != RoleSlave || len(tracks) > len(s.config.Pinout()) {
		return fmt.Errorf("slave configuration changed during download")
	}
	if s.shows == nil {
		s.shows = make(map[cacheKey]*LightSequence)
	}
	s.shows[key] = sequence
	s.controller.PlaySlave(name, sequence, start)
	s.last = start
	return nil
}

func (s *slaveCommands) static(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	on := query.Get("value") == "1"
	s.mu.Lock()
	defer s.mu.Unlock()
	if query.Has("commandTimeMicro") {
		if s.config.Role() != RoleSlave {
			return fmt.Errorf("%w: slave role required", ErrValidation)
		}
		when, err := UnmarshalStartTime(query.Get("commandTimeMicro"))
		if err != nil || when.IsZero() {
			return fmt.Errorf("%w: commandTimeMicro must be a valid Unix microsecond timestamp", ErrValidation)
		}
		if !when.After(s.last) {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		if err := r.Context().Err(); err != nil {
			return err
		}
		s.last = when
	} else {
		// Local controls cancel pending plays without advancing master time.
		s.manualStops++
	}
	s.controller.Static(on)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func downloadSequence(ctx context.Context, master netip.AddrPort, name string, tracks []string) (*LightSequence, error) {
	u := url.URL{
		Scheme:   "http",
		Host:     master.String(),
		Path:     "/api/shows/" + name + "/playback",
		RawQuery: url.Values{"track": distinctTracks(tracks)}.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("master returned %s", resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return decodeTracks(data, tracks)
}
