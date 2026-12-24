# Shimmer show format, version 3

A `.shmr` file is a ZIP archive containing `data.json` and `audio.mp3` at its
root. The archive filename without its extension supplies the show name.
Gomas stores these files under `data_dir/songs/<show name>/`.

Gomas supports only version 3. The version is the string `"3"`, not the number
`3`. Unversioned documents and all other versions, including version 2, are
rejected without migration. The Go model and decoder are in
[format.go](format.go). The [controller](controller.go) coordinates audio and
the Play All queue. The [player](player.go) applies lighting cues to GPIO.

## JSON structure

```json
{
  "version": "3",
  "updatedAt": "2026-11-08T12:00:00.000Z",
  "tracks": {
    "Beat": {"locked": true, "keyframes": []},
    "Roof 1": {
      "locked": false,
      "keyframes": [
        {"ts": 0, "value": 0},
        {"ts": 1.5, "value": 1, "selected": true},
        {"ts": 2, "value": 0}
      ]
    }
  }
}
```

- `tracks` is an object keyed by nonblank, case-sensitive channel names.
  There are no `type`, `id`, or `children` fields in a track. Shimmer stores
  layout groups independently of show data; Gomas does not need that layout.
- The map may be empty and channels may be absent. Each present track requires
  a `keyframes` array, which may be empty. Missing or `null` tracks/keyframes
  are rejected. Go nil maps and slices serialize as `{}` and `[]` through
  `encoding/json/v2`.
- `updatedAt` is optional editor timestamp metadata. Gomas preserves the string
  as supplied, omits it when empty, and does not use it for playback or freshness
  checks. Slave synchronization uses a SHA-256 of the stored bytes.
- `locked` is a boolean, defaulting to false when omitted. Gomas always writes
  it, matching Shimmer's track type. `selected` is optional boolean keyframe
  metadata, defaulting to false and omitted when false. Gomas also accepts
  `null` as false for these fields. Neither affects lighting playback.
- Keyframes use numeric `ts` and `value`; Gomas defaults missing or `null`
  values to zero. `ts` is a finite, nonnegative number of seconds from the start
  of the audio. `value` is finite; positive values mean on, and zero or negative
  values mean off. Timestamps must be in ascending order; equal timestamps
  are allowed. Gomas rejects unsorted keyframes rather than sorting them.
- The reserved channel `Beat` identifies editor beat markers. It may be absent.
  Beat data is saved and exported, but never drives GPIO or extends playback.
- Unknown fields are ignored by the decoder and are not retained when saving
  the parsed show. Duplicate JSON object keys and trailing JSON values are rejected.

## GPIO mapping and playback

For local playback, the controller pairs its own BCM pins and tracks in TOML.

```toml
pinout = [2, 3, 4, 17]
tracks = ["Roof 1", "Roof 2", "Roof 1"]
```

Entries pair by position. Roof 2 drives GPIO 3, while Roof 1 drives GPIO 2 and
GPIO 4. These are BCM GPIO numbers. Track names are exact, case-sensitive show
map keys. Show object order does not control wiring.

Fewer tracks than pins is allowed, including no tracks. Assigning more tracks than pins
is an error. Duplicate track names drive all their assigned pins. Duplicate
GPIO pins, blank names, and mappings for `Beat` are rejected. A controller can
play audio with no matching tracks. New shows contain each configured track
name once, even when it is assigned to multiple pins.

For remote playback, the master looks up the slave's hostname in its
[`[slaves]` table](readme.md#linking-multiple-instances). The Go slave pairs
that ordered list with its own `pinout`. ESP32 outputs use GPIO 4 through 11.
Each play binds the mapping for that run. Edits to the master's assignments
apply to the next play. The master includes remote and local tracks when
creating a show. Manual static commands affect all pins, including unassigned pins.

All mapped channels start off. Each keyframe sets a state that persists until
another keyframe changes it. Each tick catches up through all due keyframes,
then sends the final changed channel states to GPIO.

Duration is the latest keyframe timestamp across all lighting tracks, including
unmapped tracks but excluding Beat. Playback ends one second after that time.
If all lighting tracks are absent or empty, the duration is one second.
The configured `bias` delays the lighting timeline relative to audio. Idle and
rest settings determine what the lights do between shows.

## Editing and storage

Disk reads, API updates, and archive imports use the same decoder. Saves validate
the show before writing `data.json`. Exports retain supported editor metadata and
include the audio unchanged. New shows contain an empty Beat track and the
controller's configured channel names. Although empty track maps are valid v3 data,
the show-data PUT endpoint rejects them to prevent accidentally overwriting a show.

`GET /api/shows/{name}/data?raw=true` returns the stored bytes unchanged.

## Filtered playback

The master sends each assigned device a `GET /api/playSlave` with `name`,
`sha256` (64 hex digits), `slaveStartTimeMicro` (Unix microseconds),
`masterPort`, and one URL-encoded `track` parameter per assigned output.
The slave takes the master's IP from the incoming connection. The list
must contain at least one track and fit the device's available pins.

Both slave implementations key the cache by the original show hash and
the exact ordered list of track names, including repetitions. For example,
`track=A&track=B&track=A` and `track=A&track=A&track=B` have different
keys but request the same two tracks on a miss with
`GET /api/shows/Song/playback?track=A&track=B`.

For a show with spaces in the channel names, use
`GET /api/shows/Song/playback?track=Roof%201&track=Roof%202`. Use one
URL-encoded `track` parameter per case-sensitive name. The server keeps
the first occurrence of each name in request order. Missing tracks have
zero cues. Omit all `track` parameters to request timing only. Blank names and `Beat`
are invalid. The active show uses the exact revision that started playing,
including when a new edit is saved. Other shows are read on demand.

The response is `application/octet-stream` with little-endian numbers.
Times are binary64 seconds as in the Go player. Each record preserves its
original position among cues with equal timestamps.

| Field, in wire order | Encoding |
| --- | --- |
| Format | Four ASCII bytes `GOM1` |
| Last lighting cue | Float64 maximum timestamp across all non-Beat tracks, or zero. The player adds the usual one-second tail |
| One entry per distinct requested track | Uint32 byte length, UTF-8 name, uint32 cue count, then that many cues |
| Each cue within an entry | Float64 timestamp and one byte, 1 if the original value was positive and 0 otherwise |

The response ends after the requested entries. It contains no hashes or
checksum. Each slave decodes the response and caches the result in RAM.

[testdata/show-v3.json](testdata/show-v3.json) covers named channels, empty tracks,
locking, selection, updated timestamps, and Beat markers.
[The corresponding wire fixture](testdata/playback.hex) is checked by
both the Go and Rust tests.
