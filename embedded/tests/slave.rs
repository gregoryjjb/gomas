use std::{
    io::{Read, Write},
    net::{SocketAddr, TcpListener, TcpStream},
    sync::{
        Arc,
        atomic::{AtomicUsize, Ordering},
        mpsc,
    },
    time::{Duration, Instant},
};

use anyhow::Result;
use gomas_esp32::{
    CHANNELS, Config, Firmware, Outputs, SharedPlayer, Version, receive_image, serve,
};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

const RAW: &[u8] = include_bytes!("../../testdata/show-v3.json");
const MAPPING: [&str; CHANNELS] = [
    "Roof 1", "Roof 2", "Roof 1", "Roof 3", "roof 1", "missing", "Roof 7", "Roof 8",
];
const OFF: Outputs = [false; CHANNELS];
const ON: Outputs = [true; CHANNELS];

fn packet() -> Vec<u8> {
    hex::decode(include_str!("../../testdata/playback.hex").trim()).unwrap()
}

fn sync_clock(player: &SharedPlayer) {
    let now = Instant::now();
    let clock = &mut player.lock().unwrap().clock;
    let _changes = clock.connected(now);
    let (server, _) = clock.poll(now);
    clock.synced(server.unwrap(), now);
}

#[derive(Default)]
struct TestFirmware {
    attempts: AtomicUsize,
    restarts: AtomicUsize,
}

impl Firmware for TestFirmware {
    fn version(&self) -> Version {
        Version {
            version: "test",
            sha256: "hash".into(),
            slot: "ota_0".into(),
            confirmed: true,
        }
    }
    fn install(&self, input: &mut dyn Read, length: usize) -> Result<()> {
        self.attempts.fetch_add(1, Ordering::SeqCst);
        let mut received = Vec::new();
        receive_image(input, length, |sector| {
            received.extend_from_slice(sector);
            Ok(())
        })?;
        anyhow::ensure!(received == fixture_image(), "device rejected signature");
        Ok(())
    }
    fn restart(&self) {
        self.restarts.fetch_add(1, Ordering::SeqCst);
    }
}

fn fixture_image() -> Vec<u8> {
    let mut bytes = vec![0; 8192];
    bytes[0] = 0xe9;
    bytes[12] = 9;
    bytes[4096] = 0xe7;
    bytes
}

fn ota_server() -> (SocketAddr, SharedPlayer, Arc<TestFirmware>) {
    let firmware = Arc::new(TestFirmware::default());
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap();
    let player = SharedPlayer::default();
    serve(
        listener,
        player.clone(),
        Config {
            hostname: "test".into(),
            tracks: MAPPING.map(String::from).into(),
        },
        |_, _| Ok(()),
        |_| Ok(packet()),
        firmware.clone(),
    )
    .unwrap();
    (addr, player, firmware)
}

const UPLOAD: &str = "POST /ota HTTP/1.1\r\nHost: test\r\nContent-Type: application/octet-stream\r\nContent-Length: 8192\r\n\r\n";

fn finish_upload(mut stream: TcpStream, bytes: &[u8]) -> u16 {
    stream
        .set_read_timeout(Some(Duration::from_secs(3)))
        .unwrap();
    stream.write_all(bytes).unwrap();
    stream.shutdown(std::net::Shutdown::Write).unwrap();
    let mut response = String::new();
    stream.read_to_string(&mut response).unwrap();
    response.split_whitespace().nth(1).unwrap().parse().unwrap()
}

#[test]
fn fragmented_update_can_start_during_play_and_does_not_block_commands() {
    let (addr, player, firmware) = ota_server();
    sync_clock(&player);
    assert_eq!(get(addr, &play(RAW, 100)), 204);
    let bytes = fixture_image();
    let mut stream = TcpStream::connect(addr).unwrap();
    let first = [UPLOAD.as_bytes(), &bytes[..120]].concat();
    stream.write_all(&first).unwrap();
    for _ in 0..100 {
        if firmware.attempts.load(Ordering::SeqCst) == 1 {
            break;
        }
        std::thread::sleep(Duration::from_millis(5));
    }
    assert_eq!(firmware.attempts.load(Ordering::SeqCst), 1);
    assert!(player.lock().unwrap().frame(100, 0)[0]);
    assert_eq!(request(addr, UPLOAD).0, 503);
    assert_eq!(get(addr, "/api/static?value=0"), 204);
    assert_eq!(player.lock().unwrap().frame(200, 0), OFF);
    assert_eq!(finish_upload(stream, &bytes[120..]), 202);
    let (status, body) = request(addr, "GET /version HTTP/1.1\r\n\r\n");
    assert_eq!(status, 200);
    assert_eq!(
        serde_json::from_str::<Value>(&body).unwrap(),
        json!({"version":"test","sha256":"hash","slot":"ota_0","confirmed":true})
    );
    assert_eq!(firmware.restarts.load(Ordering::SeqCst), 1);
}

#[test]
fn truncated_wrong_chip_and_rejected_firmware_never_restart() {
    let (addr, _, firmware) = ota_server();
    for (headers, status) in [
        (UPLOAD.replace("8192", "4194305"), 413),
        (
            UPLOAD.replace("application/octet-stream", "text/plain"),
            415,
        ),
        (UPLOAD.replace("Content-Length: 8192\r\n", ""), 411),
        (
            UPLOAD.replace("Content-Length: 8192", "Transfer-Encoding: chunked"),
            400,
        ),
    ] {
        assert_eq!(request(addr, &headers).0, status);
    }
    assert_eq!(firmware.attempts.load(Ordering::SeqCst), 0);
    let mut rejected = fixture_image();
    rejected[4200] ^= 1;
    let mut unsigned = fixture_image();
    unsigned[4096] = 0;
    for bytes in [fixture_image()[..200].to_vec(), unsigned, rejected] {
        let mut stream = TcpStream::connect(addr).unwrap();
        stream.write_all(UPLOAD.as_bytes()).unwrap();
        assert_eq!(finish_upload(stream, &bytes), 422);
    }
    let mut wrong_chip = fixture_image();
    wrong_chip[12] = 0;
    assert!(
        receive_image(&mut &wrong_chip[..], wrong_chip.len(), |_| panic!(
            "unexpected write"
        ))
        .is_err()
    );
    assert_eq!(get(addr, "/version"), 200);
    assert_eq!(firmware.restarts.load(Ordering::SeqCst), 0);
}

fn start(
    download: impl Fn(&str) -> Result<Vec<u8>> + Send + 'static,
) -> (SocketAddr, SharedPlayer) {
    start_with_config(|_, _| Ok(()), download)
}

fn start_with_config(
    save: impl FnMut(&Config, &Config) -> Result<()> + Send + 'static,
    download: impl Fn(&str) -> Result<Vec<u8>> + Send + 'static,
) -> (SocketAddr, SharedPlayer) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap();
    let player = SharedPlayer::default();
    let config = Config {
        hostname: "gomas-test".into(),
        tracks: MAPPING.map(String::from).into(),
    };
    serve(
        listener,
        player.clone(),
        config,
        save,
        download,
        Arc::new(TestFirmware::default()),
    )
    .unwrap();
    (addr, player)
}

fn get(addr: SocketAddr, path: &str) -> u16 {
    request(
        addr,
        &format!("GET {path} HTTP/1.1\r\nHost: ignored.invalid\r\n\r\n"),
    )
    .0
}

fn request(addr: SocketAddr, request: &str) -> (u16, String) {
    let mut client = TcpStream::connect(addr).unwrap();
    client
        .set_read_timeout(Some(Duration::from_secs(3)))
        .unwrap();
    client.write_all(request.as_bytes()).unwrap();
    let mut response = String::new();
    client.read_to_string(&mut response).unwrap();
    let (headers, body) = response.split_once("\r\n\r\n").unwrap();
    let status = headers.split_whitespace().nth(1).unwrap().parse().unwrap();
    if !body.is_empty() {
        assert!(headers.contains("Content-Type: application/json"));
        assert!(headers.contains(&format!("Content-Length: {}", body.len())));
    }
    (status, body.to_string())
}

fn read_config(addr: SocketAddr) -> Value {
    let (status, body) = request(addr, "GET /config HTTP/1.1\r\nHost: board\r\n\r\n");
    assert_eq!(status, 200);
    serde_json::from_str(&body).unwrap()
}

fn post(addr: SocketAddr, config: &Value) -> (u16, String) {
    let body = config.to_string();
    request(
        addr,
        &format!(
            "POST /config HTTP/1.1\r\nHost: board\r\nContent-Type: application/json; charset=utf-8\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        ),
    )
}

fn play(raw: &[u8], start: i64) -> String {
    let digest = hex::encode_upper(Sha256::digest(raw));
    format!(
        "/api/playSlave?name=A+%26+B+%2B+snow%23one&sha256={digest}&masterPort=3344&slaveStartTimeMicro={start}"
    )
}

#[test]
fn a_play_request_teaches_the_clock_the_peer_before_the_first_sync() {
    let (addr, player) = start(|_| Ok(packet()));
    let _changes = player.lock().unwrap().clock.connected(Instant::now());
    let status = || {
        let (code, body) = request(addr, "GET /status HTTP/1.1\r\nHost: test\r\n\r\n");
        assert_eq!(code, 200);
        serde_json::from_str::<Value>(&body).unwrap()
    };
    assert_eq!(get(addr, "/api/playSlave"), 400);
    assert_eq!(get(addr, "/api/static?value=0&commandTimeMicro=200"), 204);
    assert_eq!(get(addr, &play(RAW, 100)), 204);
    assert!(status()["master"].is_null());
    assert_eq!(get(addr, &play(RAW, 300)), 503);
    let waiting = status();
    assert_eq!(waiting["master"], "127.0.0.1");
    assert_eq!(waiting["ntp_server"], "127.0.0.1");
    assert_eq!(waiting["led"], "blue");
    player.lock().unwrap().clock.synced(
        gomas_esp32::clock::Server::Master(addr.ip()),
        Instant::now(),
    );
    assert_eq!(get(addr, &play(RAW, 300)), 204);
    assert_eq!(status()["led"], "green");
}

#[test]
fn go_commands_drive_the_shared_v3_fixture() {
    let count = Arc::new(AtomicUsize::new(0));
    let downloads = count.clone();
    let (addr, player) = start(move |url| {
        assert_eq!(
            url,
            concat!(
                "http://127.0.0.1:3344/api/shows/A%20&%20B%20+%20snow%23one/playback?",
                "track=Roof%201&track=Roof%202&track=Roof%203&track=roof%201&track=missing&track=Roof%207&track=Roof%208"
            )
        );
        downloads.fetch_add(1, Ordering::Relaxed);
        Ok(packet())
    });
    let frame = |now| player.lock().unwrap().frame(now, 100_000);
    assert_eq!(frame(0), OFF);
    assert_eq!(get(addr, "/api/static?value=1"), 204);
    assert_eq!(frame(0), ON);
    let request = play(RAW, 1_000_000);
    assert_eq!(get(addr, &request), 503);
    assert_eq!(count.load(Ordering::Relaxed), 0);
    sync_clock(&player);
    assert_eq!(get(addr, &request), 204);
    assert_eq!(frame(1_099_999), OFF);
    assert_eq!(
        frame(1_100_000),
        [true, false, true, false, false, false, false, false]
    );
    assert_eq!(
        frame(1_950_000),
        [false, true, false, false, false, false, false, false]
    );
    assert_eq!(frame(2_100_000), OFF);
    // Unmapped Fence 1 extends the show to 3 s. Beat at 100 s does not.
    assert_eq!(frame(4_100_000), OFF);
    assert_eq!(frame(4_100_001), ON);

    assert_eq!(get(addr, &play(RAW, 5_000_000)), 204);
    assert_eq!(
        get(addr, "/api/static?value=0&commandTimeMicro=6000000"),
        204
    );
    assert_eq!(
        get(addr, "/api/static?value=1&commandTimeMicro=6000000"),
        204
    );
    assert_eq!(get(addr, &request), 204);
    assert_eq!(frame(9_000_000), OFF);
    assert_eq!(count.load(Ordering::Relaxed), 1);
}

#[test]
fn invalid_parameters_never_reach_the_master() {
    let (addr, player) = start(|_| panic!("unexpected download"));
    sync_clock(&player);
    let valid = play(RAW, 123);
    for target in [
        valid.replace("3344", "0"),
        valid.replace("masterPort=3344", "masterPort=65536"),
        valid.replace("sha256=", "sha256=x"),
        valid.replace("Micro=123", "Micro=9223372036854775808"),
        valid.replace("name=", "name=..%2F"),
        valid.replace("name=", "other="),
        "/api/static?commandTimeMicro=bad".into(),
        "/api/static?commandTimeMicro=-62135596800000000".into(),
        "/api/playSlave".into(),
    ] {
        assert_eq!(get(addr, &target), 400, "{target}");
    }
    assert_eq!(get(addr, "/api/play"), 404);
}

#[test]
fn only_the_play_command_hash_controls_cache_reuse() {
    let count = Arc::new(AtomicUsize::new(0));
    let downloads = count.clone();
    let (addr, player) = start(move |_| {
        downloads.fetch_add(1, Ordering::Relaxed);
        Ok(packet())
    });
    sync_clock(&player);
    // Two show revisions can produce the same bytes for this set of tracks.
    assert_eq!(get(addr, &play(RAW, 100)), 204);
    assert_eq!(get(addr, &play(RAW, 200)), 204);
    assert_eq!(count.load(Ordering::Relaxed), 1);
    assert_eq!(get(addr, &play(b"another revision", 300)), 204);
    assert_eq!(count.load(Ordering::Relaxed), 2);
}

#[test]
fn invalid_filtered_data_cannot_play_or_poison_the_cache() {
    let packet = packet();
    let (tx, rx) = mpsc::channel();
    let (addr, player) = start(move |_| Ok(rx.recv_timeout(Duration::from_secs(1))?));
    sync_clock(&player);
    let request = play(RAW, 100);
    let reject = |bytes| {
        tx.send(bytes).unwrap();
        assert_eq!(get(addr, &request), 502);
        assert_eq!(player.lock().unwrap().frame(100, 0), OFF);
    };
    reject(vec![]);
    reject(packet[..packet.len() - 1].to_vec());
    let mut trailing = packet.clone();
    trailing.push(0);
    reject(trailing);
    // Format, track name, frame count, timestamp, on/off value.
    for index in [0, 16, 25, 33, 34] {
        let mut body = packet.clone();
        body[index] ^= 0xff;
        reject(body);
    }
    tx.send(packet).unwrap();
    assert_eq!(get(addr, &request), 204);
}

#[test]
fn oversize_downloads_are_rejected_before_decoding() {
    let limit = gomas_esp32::MAX_SHOW_BYTES;
    assert!(gomas_esp32::check_show_size(limit).is_ok());
    let (addr, player) = start(move |_| Ok(vec![0; limit + 1]));
    sync_clock(&player);
    assert_eq!(get(addr, &play(RAW, 100)), 413);
    assert_eq!(player.lock().unwrap().frame(100, 0), OFF);
}

#[test]
fn decoded_show_over_cache_budget_is_not_retryable() {
    // Add 100,000 zero-time cues ahead of the first track's two original cues.
    // The wire payload fits in 1 MiB, but the decoded frames do not.
    let mut body = packet();
    let count = 12 + 4 + MAPPING[0].len();
    body[count..count + 4].copy_from_slice(&100_002_u32.to_le_bytes());
    body.splice(count + 4..count + 4, std::iter::repeat_n(0, 100_000 * 9));
    assert!(body.len() < gomas_esp32::MAX_SHOW_BYTES);
    let (addr, player) = start(move |_| Ok(body.clone()));
    sync_clock(&player);
    assert_eq!(get(addr, &play(RAW, 100)), 413);
    assert_eq!(player.lock().unwrap().frame(100, 0), OFF);
}

#[test]
fn failed_downloads_do_not_commit_the_command_or_cache() {
    let calls = AtomicUsize::new(0);
    let (addr, player) = start(move |_| {
        if calls.fetch_add(1, Ordering::Relaxed) == 0 {
            anyhow::bail!("timeout");
        }
        Ok(packet())
    });
    sync_clock(&player);
    assert_eq!(get(addr, "/api/static?value=1"), 204);
    assert_eq!(get(addr, &play(RAW, 100)), 502);
    assert_eq!(player.lock().unwrap().frame(100, 0), ON);
    assert_eq!(get(addr, &play(RAW, 100)), 204);
    assert!(player.lock().unwrap().frame(100, 0)[0]);
    assert_eq!(get(addr, "/api/static?value=0"), 204);
    assert_eq!(get(addr, &play(RAW, 100)), 204);
    assert_eq!(player.lock().unwrap().frame(100, 0), OFF);
}

#[test]
fn stop_supersedes_a_slow_play() {
    let (started, wait) = mpsc::channel();
    let (release, blocked) = mpsc::channel();
    let (addr, player) = start(move |_| {
        started.send(())?;
        blocked.recv_timeout(Duration::from_secs(3))?;
        Ok(packet())
    });
    sync_clock(&player);
    let pending = std::thread::spawn(move || get(addr, &play(RAW, 100)));
    wait.recv_timeout(Duration::from_secs(3)).unwrap();
    assert_eq!(get(addr, "/api/static?value=0&commandTimeMicro=200"), 204);
    release.send(()).unwrap();
    assert_eq!(pending.join().unwrap(), 204);
    assert_eq!(player.lock().unwrap().frame(200, 0), OFF);
}

#[test]
fn config_is_saved_once_and_failed_updates_keep_previous_settings() {
    let (saved, writes) = mpsc::channel();
    let (addr, _) = start_with_config(
        move |old, new| {
            assert_eq!(old.hostname, "gomas-test");
            if new.hostname == "no-space" {
                anyhow::bail!("NVS full");
            }
            saved.send(serde_json::to_vec(new)?)?;
            Ok(())
        },
        |_| panic!("config shouldn't download a show"),
    );
    let original = json!({"hostname":"gomas-test", "tracks":MAPPING});
    assert_eq!(read_config(addr), original);
    assert_eq!(
        post(addr, &json!({"hostname":"no-space","tracks":[]})).0,
        500
    );
    assert_eq!(read_config(addr), original);

    let next = json!({"hostname":"gomas-garage", "tracks":["Étoile", "Étoile"]});
    let (status, body) = post(addr, &next);
    assert_eq!(status, 200);
    assert_eq!(serde_json::from_str::<Value>(&body).unwrap(), next);
    assert_eq!(read_config(addr), next);
    let saved = writes.try_recv().unwrap();
    assert_eq!(
        Config::from_json(&saved).unwrap().tracks,
        ["Étoile", "Étoile"]
    );
    assert_eq!(post(addr, &next).0, 200);
    assert!(writes.try_recv().is_err());
}

#[test]
fn fragmented_post_is_read_in_full_and_truncated_post_is_rejected() {
    let (addr, _) = start(|_| unreachable!());
    let initial = read_config(addr);
    let next = json!({"hostname":"patio","tracks":["One","Two"]});
    let body = next.to_string();
    for complete in [false, true] {
        let mut client = TcpStream::connect(addr).unwrap();
        client
            .set_read_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        write!(client, "POST /config HTTP/1.1\r\ncontent-type: application/json\r\ncontent-length: {}\r\n\r\n{}", body.len(), &body[..5]).unwrap();
        if complete {
            std::thread::sleep(Duration::from_millis(10));
            client.write_all(&body.as_bytes()[5..]).unwrap();
        }
        client.shutdown(std::net::Shutdown::Write).unwrap();
        let mut response = String::new();
        client.read_to_string(&mut response).unwrap();
        if complete {
            assert!(response.starts_with("HTTP/1.1 200"));
            assert_eq!(read_config(addr), next);
        } else {
            assert!(response.starts_with("HTTP/1.1 400"));
            assert_eq!(read_config(addr), initial);
        }
    }
}

#[test]
fn bad_configs_are_rejected_before_saving() {
    let (addr, _) = start_with_config(|_, _| panic!("unexpected save"), |_| unreachable!());
    let initial = read_config(addr);
    for invalid in [
        json!({}),
        json!({"hostname":"board"}),
        json!({"tracks":[]}),
        json!(["board", ["Roof 1"]]),
        json!({"hostname":"board","tracks":[],"bias":5}),
        json!({"hostname":"board","tracks":[" "]}),
        json!({"hostname":"board","tracks":["Beat"]}),
        json!({"hostname":"board","tracks":["a","b","c","d","e","f","g","h","i"]}),
        json!({"hostname":"board","tracks":[null]}),
    ] {
        assert_eq!(post(addr, &invalid).0, 400, "{invalid}");
    }
    for name in [
        "",
        "-bad",
        "bad-",
        "roof.local",
        "a b",
        "🚥",
        &"a".repeat(64),
    ] {
        assert_eq!(post(addr, &json!({"hostname":name,"tracks":[]})).0, 400);
    }
    for (headers, status) in [
        ("", 411),
        ("Content-Length: 2049\r\n", 413),
        ("Content-Length: 0\r\nContent-Length: 0\r\n", 400),
        ("Transfer-Encoding: chunked\r\n", 400),
        ("Content-Length: 0\r\n", 415),
        (
            "Content-Type: application/json\r\nContent-Length: 0\r\n",
            400,
        ),
    ] {
        assert_eq!(
            request(addr, &format!("POST /config HTTP/1.1\r\n{headers}\r\n")).0,
            status
        );
    }
    assert_eq!(request(addr, "POST /api/static HTTP/1.1\r\n\r\n").0, 405);
    assert_eq!(read_config(addr), initial);
}

#[test]
fn remap_during_download_applies_to_next_play_even_for_the_same_hash() {
    let (started, wait) = mpsc::channel();
    let (release, blocked) = mpsc::channel();
    let calls = AtomicUsize::new(0);
    let (addr, player) = start(move |url| {
        if calls.fetch_add(1, Ordering::Relaxed) == 0 {
            started.send(())?;
            blocked.recv_timeout(Duration::from_secs(3))?;
            return Ok(packet());
        }
        let mut body = b"GOM1".to_vec();
        body.extend(2_f64.to_le_bytes());
        if url.ends_with("?track=Roof%202&track=Roof%201") {
            for name in ["Roof 2", "Roof 1"] {
                body.extend((name.len() as u32).to_le_bytes());
                body.extend(name.as_bytes());
                body.extend(1_u32.to_le_bytes());
                body.extend(0_f64.to_le_bytes());
                body.push(u8::from(name == "Roof 1"));
            }
        } else {
            assert!(url.ends_with("/playback"));
        }
        Ok(body)
    });
    sync_clock(&player);
    let pending = std::thread::spawn(move || get(addr, &play(RAW, 100)));
    wait.recv_timeout(Duration::from_secs(3)).unwrap();
    let next = json!({"hostname":"new","tracks":["Roof 2","Roof 1"]});
    assert_eq!(post(addr, &next).0, 200);
    release.send(()).unwrap();
    assert_eq!(pending.join().unwrap(), 204);
    assert_eq!(
        player.lock().unwrap().frame(100, 0),
        [true, false, true, false, false, false, false, false]
    );
    assert_eq!(get(addr, &play(RAW, 200)), 204);
    assert_eq!(
        player.lock().unwrap().frame(200, 0),
        [false, true, false, false, false, false, false, false]
    );
    assert_eq!(post(addr, &json!({"hostname":"new","tracks":[]})).0, 200);
    assert_eq!(get(addr, &play(RAW, 300)), 204);
    assert_eq!(player.lock().unwrap().frame(300, 0), OFF);
    assert_eq!(get(addr, "/api/static?value=1"), 204);
    assert_eq!(player.lock().unwrap().frame(300, 0), ON);
}
