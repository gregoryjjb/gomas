# Gomas ESP32-S3 slave

This Rust firmware targets the [Hosyond ESP32-S3-WROOM-1 N16R8](https://www.amazon.com/dp/B0F5QCK6X5) with 16 MB flash and 8 MB octal PSRAM. It drives eight active-high, on/off outputs. The Go master handles audio, playlists and the web UI.

## Wire two test LEDs

Unplug USB first. Check the module marking and use the printed GPIO labels. The header positions differ from the GPIO numbers. See [Espressif's pin table](https://docs.espressif.com/projects/esp-idf/en/v4.4.3/esp32s3/hw-reference/esp32s3/user-guide-devkitc-1.html).

```text
GPIO 4 ── 470 Ω ── long leg (+) red LED 1 short leg (−) ── GND
GPIO 5 ── 470 Ω ── long leg (+) red LED 2 short leg (−) ── GND
```

Use one resistor per LED and a common GND. Leave the other outputs disconnected. This circuit is for ordinary indicator LEDs only. Keep Christmas lights, mains wiring, LED strips and external power off the GPIOs.

| Track | Roof 1 | Roof 2 | Roof 3 | Roof 4 | Roof 5 | Roof 6 | Roof 7 | Roof 8 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| GPIO | 4 | 5 | 6 | 7 | 8 | 9 | 10 | 11 |

This example uses the Roof 1 through Roof 8 assignment on the master. The board always uses the GPIO order shown above.

## Update over Wi-Fi

Run [update.ps1](update.ps1) from `embedded` in PowerShell 7.4 or later. Pass the board's hostname or IPv4 address. New boards need the USB setup below once.

```powershell
.\update.ps1 gomas-6eaa6c.local
Invoke-RestMethod http://gomas-6eaa6c.local/version
```

The script builds, signs and verifies the image locally, uploads it directly to the board, then checks that the new slot reports the expected build hash and has passed its startup checks. No update server is needed. Use `.\update.ps1 -BuildOnly` to make a signed image without contacting a board.

**Use a trusted LAN.** HTTP on port 80 sends the firmware in plaintext, including the Wi-Fi credentials compiled into it. Anyone who captures the transfer can read them. The board verifies the image signature before activating it. The endpoint has no password or protection against replaying a previously signed build. Keep the board off the public internet.

### First installation and USB recovery

On Windows, install Rust via rustup, Git, Python 3.12, the Visual Studio C++ build tools and [espup](https://github.com/esp-rs/espup/releases). Run `espup install --std --targets esp32s3`, open a new shell and run `cargo install ldproxy --locked`. The first build downloads ESP-IDF and its Python tools. The script uses the global ESP-IDF 5.5 environment and defaults to the short build path `C:\g-t`. Set `CARGO_TARGET_DIR` to override it.

1. Put your 2.4 GHz network name on line 1 and password on line 2 of `embedded/wifi.txt` without quotes. Git ignores this plaintext file. Keep it and the build directory private. Optionally set `$env:GOMAS_NTP_SERVER` before building.
2. Connect the board's **COM** USB port with a data cable. Check the CH343 port in Device Manager, then run `.\update.ps1 -UsbPort COM5` with that port. This installs the bootloader, [two 4 MiB slots](partitions.csv) and signed application. It resets OTA selection to `ota_0` and preserves the original Gomas NVS partition. Use this same command for USB recovery.
3. **Back up `%LOCALAPPDATA%\Gomas\ota-signing.pem` securely.** The first local or USB build generates this private RSA key. All boards provisioned with it trust the same signer. Restore it when moving to another PC. Losing the key requires provisioning each board again over USB. The script never sends the private key to the device.

Use the script for both installation and updates. The raw Cargo executable is unsigned. Hardware Secure Boot and flash encryption remain disabled.

### OTA protocol and recovery

- `GET /version` returns JSON with the Cargo package `version`, the original ELF's `sha256`, the running `slot` and a `confirmed` flag.
- `POST /ota` accepts the raw signed application binary with `Content-Type: application/octet-stream` and a fixed `Content-Length` up to 4 MiB. The board writes the inactive slot in 4 KiB sectors. HTTP 202 means the image was verified and selected for reboot. HTTP 422 indicates a failed update. HTTP 503 means another upload or trial boot is in progress.
- Updates can start during a show. Flash writes may briefly delay cues. The reboot stops playback and clears the in-memory show cache. The saved hostname persists. The master sends the track assignment with each play.
- On the first boot after OTA, the board must join Wi-Fi, obtain an IP address and pass a local `/version` check. A reset before confirmation or a 60-second startup timeout triggers [ESP-IDF rollback](https://docs.espressif.com/projects/esp-idf/en/v5.5.5/esp32s3/api-reference/system/ota.html#app-rollback). If the upload disconnects, check `/version` before retrying. A board that cannot reconnect can be recovered over USB.

## Configure a board

`GET /config` returns the hostname as JSON. `POST /config` saves it and returns the updated JSON. Use the board's IP address when renaming it. These endpoints are unauthenticated. Keep them on a trusted LAN.

```powershell
$url = 'http://192.168.1.50/config' # substitute the board's IP
Invoke-RestMethod -Uri $url -Method Post -ContentType 'application/json' -Body '{"hostname":"gomas-garage"}'
```

The hostname defaults to `gomas-` followed by the last six hex digits of the Wi-Fi MAC. Choose a unique name of 1–63 ASCII letters, digits or internal hyphens. Omit `.local`. The board updates mDNS when saved. Also rename its entry in the master's `[slaves]` table. Discovery may take a moment to refresh.

Send only the `hostname` field, with a `Content-Length` of at most 2048 bytes and `Content-Type: application/json`. Invalid settings return HTTP 400. The hostname persists in NVS. Updating older firmware preserves the saved hostname and ignores the previous local tracks. Wi-Fi credentials are separate and never returned by this API.

## Clock and onboard LED

The dim RGB LED on GPIO 48 is separate from the eight show outputs. `GET /status` reports the requested LED color, the learned master IP, the current NTP target, the last successful source and the age of that sync in seconds. Missing values are `null`.

| Color | Meaning |
| --- | --- |
| Red | Starting up or disconnected from Wi-Fi |
| Blue | Waiting for the first sync or trying a new master |
| Cyan | Synced to the default time server, waiting for the first play command |
| Green | Synced to the master |
| Orange | Master did not reply. Using the fallback and retrying the master periodically |

At boot the board uses `GOMAS_NTP_SERVER` (default `pool.ntp.org`). A new play command supplies the master's IP through its TCP connection. The board requests time from that IP immediately, in parallel with playback. Static commands and repeated commands from the same master do not restart the clock client. The board remembers the master across Wi-Fi reconnects until it reboots or a different master sends a play command.

The [ESP-IDF SNTP client](https://docs.espressif.com/projects/esp-idf/en/v5.5.5/esp32s3/api-reference/system/system_time.html) applies corrections immediately and polls every minute. The master gets five seconds to reply on UDP 123, including on subsequent polls. A timeout switches the board back to its default server. It retries the master after a minute and stays orange until the master answers. Check `last_sync_server` and `seconds_since_sync` to see whether the fallback succeeded.

Playback requires one successful sync after boot. Until then, the board responds to play requests with HTTP 503 so the master can retry. A later NTP outage does not block new shows. Static commands always work. A Pi running Chrony must allow NTP requests from the board for the LED to turn green.

## Bench test

From another terminal in `embedded`, substitute the board's IP. These commands turn all outputs on and off.

```powershell
$board = '192.168.1.50'
curl.exe -i "http://${board}/api/static?value=1"
curl.exe -i "http://${board}/api/static?value=0"
```

Both requests should return HTTP 204. To test timed playback without a running master, run the following with the PC clock synchronized. The example assigns GPIO 4 and 5 for this play and serves [a short two-light show](examples/led_test.rs) to the specified board on a temporary TCP port. Allow inbound connections for the test on your private LAN.

```powershell
cargo run --locked --example led_test -- $board
```

GPIO 4 and GPIO 5 should alternate three times, starting with GPIO 4. Each LED stays on for 1.5 seconds per turn. Both go dark for one second, then both light at idle. The test sends a final off command. If you see HTTP 503, check the clock sync log. For 502, check the serial log, firewall and PC-to-board connectivity in both directions.

## Use the Go master

Keep both devices on a trusted LAN with multicast enabled. Commands are unauthenticated. The board advertises `_gomas._tcp` on port 80. The Go master discovers this port automatically and keeps its own listening port. The board's MAC-based service ID stays stable when the hostname changes. In the repository root, set `role = "master"` in `gomas.toml` and start the master with a reachable IPv4 address. The development script forces loopback.

Add the board's hostname and outputs at the end of the [master configuration](../readme.md#linking-multiple-instances) before upgrading the board. Use the actual hostname advertised by your ESP32.

```toml
[slaves]
gomas-garage = ["Roof 1", "Roof 2", "Roof 3", "Roof 4", "Roof 5", "Roof 6", "Roof 7", "Roof 8"]
```

The list assigns one to eight outputs in GPIO order. Repeated names drive multiple pins. Blank names and `Beat` are invalid. Unassigned outputs stay off during playback. Static commands affect all eight outputs.

```powershell
$env:HOST = '0.0.0.0'
go run .
```

Look for the board on the master's home page, then try static and a show. Permit inbound TCP on the master's listening port and mDNS on UDP 5353 on the private LAN.

- `GET /api/playSlave` uses the master's Unix microsecond start, show name, SHA-256 and port. The master sends an ordered list of repeated `track` parameters. The board uses the original show hash and exact list as its cache key. On a miss it requests its distinct configured tracks from the master's [playback endpoint](../FORMAT.md#filtered-playback). The board validates track names and cue data without hashing the response. Late downloads join at the current cue.
- `GET /api/static?value=0|1` stops playback. The optional `commandTimeMicro` shares ordering with play commands. Duplicate and older timestamps are acknowledged without restarting playback.
- GPIO updates sample absolute time every 5 ms. Match `BIAS_US` to the master's `bias` (default 100 ms). Actual alignment depends on the network, clocks and audio hardware. Outputs boot low and return high one second after the final non-Beat cue, including unmapped tracks.
- The 1 MiB response limit applies to the bytes received. Filtered playback can therefore use a larger original show. An oversized download or decoded sequence returns HTTP 413 so the master stops retrying. The cache holds up to 32 shows within a separate 1 MiB playback data budget. Rebooting clears the cache. A first download can miss early cues.
- At 115200 baud the serial log reports response bytes and header, body and processing times in milliseconds on a cache miss. A cache hit skips the download and decoding.

## Host checks

Run `cargo test --locked`, `cargo fmt --check` and `cargo clippy --locked --all-targets -- -D warnings` in this directory using stable Rust 1.85 or newer. No board or Wi-Fi credentials are needed.
