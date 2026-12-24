package gpio

import "fmt"

// SetTracks binds a new sequence to the existing pins without reinitializing hardware.
func SetTracks(tracks []string) error {
	mu.Lock()
	defer mu.Unlock()
	mapping, err := mapTrackPins(pins, tracks)
	if err != nil {
		return err
	}
	trackPins = mapping
	return nil
}

// mapTrackPins pairs track names and BCM pins by position. A repeated name
// controls every pin at its positions; trailing pins need no track assignment.
func mapTrackPins[Pin ~int | ~uint8](pinout []Pin, tracks []string) (map[string][]int, error) {
	if len(tracks) > len(pinout) {
		return nil, fmt.Errorf("tracks has %d entries but pinout only has %d pins", len(tracks), len(pinout))
	}
	mapping := make(map[string][]int, len(tracks))
	for i, name := range tracks {
		mapping[name] = append(mapping[name], int(pinout[i]))
	}
	return mapping, nil
}
