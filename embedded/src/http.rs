use std::{
    io::{self, Read, Write},
    net::{SocketAddr, TcpListener, TcpStream},
    sync::{
        Arc,
        mpsc::{self, SyncSender, TrySendError},
    },
    thread,
    time::{Duration, Instant},
};

use anyhow::Result;
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, utf8_percent_encode};
use serde::Deserialize;

use crate::{
    CHANNELS, Cache, CacheKey, Config, Firmware, MAX_CONFIG_BYTES, Player, SharedPlayer,
    ota::{MAX_IMAGE_BYTES, Updates, Upload},
};

const OK: &str = "204 No Content";
const INVALID: &str = "400 Bad Request";
const RETRY: &str = "503 Service Unavailable";
const TIMEOUT: Duration = Duration::from_secs(2);
const GO_ZERO_TIME: i64 = -62_135_596_800_000_000;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Play {
    name: String,
    #[serde(with = "hex::serde")]
    sha256: [u8; 32],
    slave_start_time_micro: i64,
    master_port: std::num::NonZeroU16,
}

impl Play {
    fn url(&self, mut peer: SocketAddr, tracks: &[String]) -> String {
        peer.set_port(self.master_port.get());
        // Match Go's url.URL.Path escaping. Chi routes noncanonical escapes
        // using RawPath, which would change names containing '+' or '&'.
        const ESCAPE: &AsciiSet = &NON_ALPHANUMERIC
            .remove(b'-')
            .remove(b'_')
            .remove(b'.')
            .remove(b'~')
            .remove(b'$')
            .remove(b'&')
            .remove(b'+')
            .remove(b',')
            .remove(b';')
            .remove(b'=')
            .remove(b'@');
        let name = utf8_percent_encode(&self.name, ESCAPE);
        let mut url = format!("http://{peer}/api/shows/{name}/playback");
        for (i, track) in tracks.iter().enumerate() {
            if !tracks[..i].contains(track) {
                url.push_str(if i == 0 { "?track=" } else { "&track=" });
                url.extend(utf8_percent_encode(track, NON_ALPHANUMERIC));
            }
        }
        url
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Static {
    value: Option<String>,
    command_time_micro: Option<i64>,
}

enum Command {
    Play(Play, Vec<String>),
    Static(Static),
    GetConfig,
    SetConfig(Vec<u8>),
    Version,
    Status,
    Update { length: usize, prefix: Vec<u8> },
}

fn parse(target: &str) -> Result<Command, &'static str> {
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    match path {
        "/version" => Ok(Command::Version),
        "/status" => Ok(Command::Status),
        "/config" => Ok(Command::GetConfig),
        "/api/static" => {
            let cmd: Static = serde_urlencoded::from_str(query).map_err(|_| INVALID)?;
            if cmd.command_time_micro == Some(GO_ZERO_TIME) {
                return Err(INVALID);
            }
            Ok(Command::Static(cmd))
        }
        "/api/playSlave" => {
            let cmd: Play = serde_urlencoded::from_str(query).map_err(|_| INVALID)?;
            if matches!(cmd.name.as_str(), "" | "." | "..")
                || cmd
                    .name
                    .contains(['<', '>', ':', '"', '/', '\\', '|', '?', '*', '\0'])
                || cmd.slave_start_time_micro == GO_ZERO_TIME
            {
                return Err(INVALID);
            }
            // A struct decodes the scalar fields, while pairs preserve repeated
            // track parameters and their order across physical outputs.
            let pairs: Vec<(String, String)> =
                serde_urlencoded::from_str(query).map_err(|_| INVALID)?;
            let tracks: Vec<_> = pairs
                .into_iter()
                .filter_map(|(key, value)| (key == "track").then_some(value))
                .collect();
            if !(1..=CHANNELS).contains(&tracks.len())
                || tracks
                    .iter()
                    .any(|name| name.trim().is_empty() || name == "Beat")
            {
                return Err(INVALID);
            }
            Ok(Command::Play(cmd, tracks))
        }
        _ => Err("404 Not Found"),
    }
}

fn body_length(
    headers: &[httparse::Header<'_>],
    content_type: &[u8],
    limit: usize,
) -> Result<usize, &'static str> {
    let mut length = None;
    let mut mime = None;
    for header in headers {
        if header.name.eq_ignore_ascii_case("Content-Length") {
            if length.is_some() || !header.value.iter().all(u8::is_ascii_digit) {
                return Err(INVALID);
            }
            length = Some(
                std::str::from_utf8(header.value)
                    .map_err(|_| INVALID)?
                    .parse::<usize>()
                    .map_err(|_| INVALID)?,
            );
        } else if header.name.eq_ignore_ascii_case("Transfer-Encoding") {
            return Err(INVALID);
        } else if header.name.eq_ignore_ascii_case("Content-Type") {
            if mime.is_some() {
                return Err(INVALID);
            }
            mime = header.value.split(|&b| b == b';').next();
        }
    }
    let length = length.ok_or("411 Length Required")?;
    if length > limit {
        return Err("413 Content Too Large");
    }
    if !mime.is_some_and(|m| m.trim_ascii().eq_ignore_ascii_case(content_type)) {
        return Err("415 Unsupported Media Type");
    }
    Ok(length)
}

fn read_config(
    stream: &mut TcpStream,
    length: usize,
    buffered: &[u8],
    start: Instant,
) -> Result<Command, &'static str> {
    // The first TCP read may already contain some or all of the JSON body.
    let mut body = vec![0; length];
    let mut used = buffered.len().min(length);
    body[..used].copy_from_slice(&buffered[..used]);
    while used < length {
        if start.elapsed() >= TIMEOUT {
            return Err("408 Request Timeout");
        }
        let n = stream.read(&mut body[used..]).map_err(|_| INVALID)?;
        if n == 0 {
            return Err(INVALID);
        }
        used += n;
    }
    Ok(Command::SetConfig(body))
}

fn read_command(stream: &mut TcpStream) -> Result<Command, &'static str> {
    let start = Instant::now();
    let mut buf = vec![0; 4096];
    let mut used = 0;
    while used < buf.len() && start.elapsed() < TIMEOUT {
        let n = stream.read(&mut buf[used..]).map_err(|_| INVALID)?;
        if n == 0 {
            return Err(INVALID);
        }
        used += n;
        let mut headers = [httparse::EMPTY_HEADER; 32];
        let mut req = httparse::Request::new(&mut headers);
        if let httparse::Status::Complete(end) = req.parse(&buf[..used]).map_err(|_| INVALID)? {
            let target = req.path.ok_or(INVALID)?;
            let path = target.split('?').next().unwrap_or_default();
            return match (req.method, path) {
                (Some("GET"), _) => parse(target),
                (Some("POST"), "/config") => {
                    let length = body_length(req.headers, b"application/json", MAX_CONFIG_BYTES)?;
                    read_config(stream, length, &buf[end..used], start)
                }
                (Some("POST"), "/ota") => {
                    let length =
                        body_length(req.headers, b"application/octet-stream", MAX_IMAGE_BYTES)?;
                    Ok(Command::Update {
                        length,
                        prefix: buf[end..used].to_vec(),
                    })
                }
                _ => Err("405 Method Not Allowed"),
            };
        }
    }
    Err("431 Request Header Fields Too Large")
}

pub(crate) fn respond(mut stream: TcpStream, status: &str) -> io::Result<()> {
    write!(
        stream,
        "HTTP/1.1 {status}\r\nConnection: close\r\nCache-Control: no-store\r\n\r\n"
    )
}

fn respond_json(
    mut stream: TcpStream,
    status: &str,
    value: &impl serde::Serialize,
) -> io::Result<()> {
    let body = serde_json::to_vec(value)?;
    write!(
        stream,
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\nCache-Control: no-store\r\n\r\n",
        body.len()
    )?;
    stream.write_all(&body)
}

struct Job {
    stream: TcpStream,
    play: Play,
    manual_stops: u32,
    key: CacheKey,
}

impl Job {
    // Recheck after a slow fetch. A newer static command must always win.
    fn skip(&self, state: &Player) -> Option<&'static str> {
        if state.stale(self.play.slave_start_time_micro) || self.manual_stops != state.manual_stops
        {
            Some(OK)
        } else if !state.clock.ready() {
            Some(RETRY)
        } else {
            None
        }
    }

    fn execute(
        &self,
        player: &SharedPlayer,
        cache: &mut Cache,
        download: &impl Fn(&str) -> Result<Vec<u8>>,
    ) -> Result<&'static str> {
        if let Some(status) = self.skip(&player.lock().unwrap()) {
            return Ok(status);
        }
        let start = self.play.slave_start_time_micro;
        let show = cache.load(&self.key, || {
            download(&self.play.url(self.stream.peer_addr()?, &self.key.tracks))
        })?;

        // The master closes its command connection when it cancels a play.
        self.stream.set_nonblocking(true)?;
        let peek = self.stream.peek(&mut [0]);
        self.stream.set_nonblocking(false)?;
        match peek {
            Ok(0) => return Ok(OK),
            Err(e) if e.kind() != io::ErrorKind::WouldBlock => return Err(e.into()),
            _ => {}
        }

        let mut state = player.lock().unwrap();
        if let Some(status) = self.skip(&state) {
            return Ok(status);
        }
        state.last_command = Some(start);
        state.playing = Some(show.clone());
        drop(state);
        cache.insert(self.key.clone(), show);
        log::info!("Playing {:?} at {start} us", self.play.name);
        Ok(OK)
    }
}

struct HttpServer<S, F> {
    player: SharedPlayer,
    jobs: SyncSender<Job>,
    config: Config,
    save: S,
    updates: Updates<F>,
}

impl<S: FnMut(&Config, &Config) -> Result<()>, F: Firmware> HttpServer<S, F> {
    fn handle(&mut self, mut stream: TcpStream) -> io::Result<()> {
        let Self {
            player,
            jobs,
            config,
            save,
            updates,
        } = self;
        stream.set_read_timeout(Some(TIMEOUT))?;
        stream.set_write_timeout(Some(TIMEOUT))?;
        match read_command(&mut stream) {
            Err(status) => respond(stream, status),
            Ok(Command::Version) => respond_json(stream, "200 OK", &updates.firmware.version()),
            Ok(Command::Status) => {
                let status = player.lock().unwrap().clock.status();
                respond_json(stream, "200 OK", &status)
            }
            Ok(Command::Update { length, prefix }) => updates.submit(Upload {
                stream,
                length,
                prefix,
            }),
            Ok(Command::GetConfig) => respond_json(stream, "200 OK", config),
            Ok(Command::SetConfig(body)) => {
                let next = match Config::from_json(&body) {
                    Ok(next) => next,
                    Err(e) => {
                        return respond_json(
                            stream,
                            INVALID,
                            &serde_json::json!({"error": e.to_string()}),
                        );
                    }
                };
                if next != *config {
                    if let Err(e) = save(config, &next) {
                        log::warn!("Failed to save config: {e:#}");
                        return respond(stream, "500 Internal Server Error");
                    }
                    *config = next;
                }
                respond_json(stream, "200 OK", config)
            }
            Ok(Command::Static(cmd)) => {
                player
                    .lock()
                    .unwrap()
                    .set_static(cmd.value.as_deref() == Some("1"), cmd.command_time_micro);
                respond(stream, OK)
            }
            Ok(Command::Play(play, tracks)) => {
                // Learn the peer before checking clock readiness so a board without
                // Internet can get its very first sync from the master on a retry.
                let peer = stream.peer_addr()?.ip();
                let mut state = player.lock().unwrap();
                if !state.stale(play.slave_start_time_micro) {
                    state.clock.observe_master(peer, Instant::now());
                }
                let manual_stops = state.manual_stops;
                drop(state);
                let job = Job {
                    stream,
                    key: CacheKey {
                        hash: play.sha256,
                        tracks,
                    },
                    play,
                    manual_stops,
                };
                if let Err(TrySendError::Full(job) | TrySendError::Disconnected(job)) =
                    jobs.try_send(job)
                {
                    return respond(job.stream, RETRY);
                }
                Ok(())
            }
        }
    }
}

// A single worker bounds memory and leaves the listener free to handle a stop
// during a slow download. A busy worker asks the Go master to retry.
pub fn serve(
    listener: TcpListener,
    player: SharedPlayer,
    config: Config,
    save: impl FnMut(&Config, &Config) -> Result<()> + Send + 'static,
    download: impl Fn(&str) -> Result<Vec<u8>> + Send + 'static,
    firmware: Arc<impl Firmware>,
) -> io::Result<()> {
    let updates = Updates::start(firmware)?;
    let (tx, rx) = mpsc::sync_channel::<Job>(1);
    let worker = player.clone();
    thread::Builder::new()
        .name("download".into())
        .stack_size(32 * 1024)
        .spawn(move || {
            let mut cache = Cache::default();
            for job in rx {
                let status = job
                    .execute(&worker, &mut cache, &download)
                    .unwrap_or_else(|e| {
                        log::warn!("Failed to load show {:?}: {e:#}", job.play.name);
                        // The master retries 5xx responses, but the same file won't shrink.
                        if e.is::<crate::ShowTooLarge>() {
                            "413 Content Too Large"
                        } else {
                            "502 Bad Gateway"
                        }
                    });
                let _ = respond(job.stream, status);
            }
        })?;
    let mut server = HttpServer {
        player,
        jobs: tx,
        config,
        save,
        updates,
    };
    thread::Builder::new()
        .name("http".into())
        .stack_size(20 * 1024)
        .spawn(move || {
            for connection in listener.incoming() {
                if let Err(e) = connection.and_then(|stream| server.handle(stream)) {
                    log::warn!("HTTP connection: {e}");
                    thread::sleep(Duration::from_millis(100));
                }
            }
        })?;
    Ok(())
}
