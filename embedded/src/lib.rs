pub mod clock;
mod config;
mod http;
mod ota;
mod show;

use std::{
    collections::VecDeque,
    sync::{Arc, Mutex},
    time::Instant,
};

use anyhow::{Result, ensure};

pub use config::{Config, MAX_CONFIG_BYTES};
pub use http::serve;
pub use ota::{Firmware, Version, receive_image};
use show::Show;
pub use show::{CHANNELS, Outputs};

pub const HTTP_PORT: u16 = 80;
pub const MAX_SHOW_BYTES: usize = 1024 * 1024;
const CACHE_BYTES: usize = 1024 * 1024;

#[derive(Debug)]
enum ShowTooLarge {
    Download,
    Cache,
}

impl std::fmt::Display for ShowTooLarge {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Download => write!(f, "show exceeds download limit of {MAX_SHOW_BYTES} bytes"),
            Self::Cache => write!(f, "decoded show exceeds cache limit of {CACHE_BYTES} bytes"),
        }
    }
}

pub fn check_show_size(bytes: usize) -> Result<()> {
    ensure!(bytes <= MAX_SHOW_BYTES, ShowTooLarge::Download);
    Ok(())
}

#[derive(Default)]
pub struct Player {
    last_command: Option<i64>,
    pub clock: clock::Clock,
    manual_stops: u32,
    playing: Option<Arc<Show>>,
    idle_on: bool,
}

pub type SharedPlayer = Arc<Mutex<Player>>;

impl Player {
    fn stale(&self, time: i64) -> bool {
        self.last_command.is_some_and(|last| time <= last)
    }

    fn set_static(&mut self, on: bool, time: Option<i64>) {
        if let Some(time) = time {
            if self.stale(time) {
                return;
            }
            self.last_command = Some(time);
        } else {
            // A manual stop cancels an in-flight download without advancing master time.
            self.manual_stops = self.manual_stops.wrapping_add(1);
        }
        self.playing = None;
        self.idle_on = on;
    }

    pub fn frame(&mut self, now_us: i64, bias_us: i64) -> Outputs {
        if let (Some(show), Some(start)) = (&self.playing, self.last_command) {
            let elapsed = now_us.saturating_sub(start).saturating_sub(bias_us);
            if let Some(outputs) = show.frame(elapsed) {
                return outputs;
            }
            self.playing = None;
            self.idle_on = true;
        }
        [self.idle_on; CHANNELS]
    }
}

#[derive(Clone, PartialEq, Eq)]
struct CacheKey {
    hash: [u8; 32],
    tracks: Vec<String>, // Exact pin order, including repeats.
}

// Only the download worker owns the cache. The playing show stays alive
// independently, so network I/O and decoding never hold the player lock.
#[derive(Default)]
struct Cache(VecDeque<(CacheKey, Arc<Show>)>);

impl Cache {
    fn load(
        &self,
        key: &CacheKey,
        download: impl FnOnce() -> Result<Vec<u8>>,
    ) -> Result<Arc<Show>> {
        if let Some((_, hit)) = self.0.iter().find(|(cached, _)| cached == key) {
            log::info!("Show cache hit");
            return Ok(hit.clone());
        }

        let raw = download()?;
        check_show_size(raw.len())?;
        let start = Instant::now();
        let show = Arc::new(Show::decode(&raw, &key.tracks)?);
        log::info!("Show load: decode {} ms", start.elapsed().as_millis());
        Ok(show)
    }

    fn insert(&mut self, key: CacheKey, show: Arc<Show>) {
        self.0.retain(|(cached, _)| *cached != key);
        self.0.push_front((key, show));
        let mut bytes = 0;
        let keep = self
            .0
            .iter()
            .take(32)
            .take_while(|(_, show)| {
                bytes += show.memory_bytes();
                bytes <= CACHE_BYTES
            })
            .count();
        self.0.truncate(keep);
    }
}
