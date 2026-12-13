use anyhow::{Result, ensure};
use serde::{Deserialize, Serialize};

use crate::CHANNELS;

pub const MAX_CONFIG_BYTES: usize = 2048;

#[derive(Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Config {
    pub hostname: String,
    pub tracks: Vec<String>,
}

impl Config {
    pub fn defaults(hostname: String) -> Self {
        Self {
            hostname,
            tracks: (1..=CHANNELS).map(|n| format!("Roof {n}")).collect(),
        }
    }

    // Validate both incoming requests and the saved copy read at boot.
    pub fn from_json(bytes: &[u8]) -> Result<Self> {
        ensure!(bytes.len() <= MAX_CONFIG_BYTES, "config too large");
        ensure!(
            bytes.trim_ascii_start().starts_with(b"{"),
            "expected a JSON object"
        );
        let config: Self = serde_json::from_slice(bytes)?;
        let name = &config.hostname;
        ensure!(
            (1..=63).contains(&name.len())
                && !name.starts_with('-')
                && !name.ends_with('-')
                && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-'),
            "hostname must be a single DNS label of 1 to 63 characters"
        );
        ensure!(
            config.tracks.len() <= CHANNELS,
            "at most {CHANNELS} tracks are allowed"
        );
        for track in &config.tracks {
            ensure!(
                !track.trim().is_empty() && track != "Beat",
                "tracks cannot be blank or Beat"
            );
        }
        Ok(config)
    }
}
