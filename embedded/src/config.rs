use anyhow::{Result, ensure};
use serde::{Deserialize, Serialize};

pub const MAX_CONFIG_BYTES: usize = 2048;

#[derive(Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Config {
    pub hostname: String,
}

impl Config {
    // Older NVS records also contain tracks. Keep the board's hostname on OTA.
    pub fn from_storage(bytes: &[u8]) -> Result<Self> {
        #[derive(Deserialize)]
        struct Saved {
            hostname: String,
        }
        let Saved { hostname } = serde_json::from_slice(bytes)?;
        Self { hostname }.validate()
    }

    pub fn from_json(bytes: &[u8]) -> Result<Self> {
        ensure!(bytes.len() <= MAX_CONFIG_BYTES, "config too large");
        ensure!(
            bytes.trim_ascii_start().starts_with(b"{"),
            "expected a JSON object"
        );
        serde_json::from_slice::<Self>(bytes)?.validate()
    }

    fn validate(self) -> Result<Self> {
        let name = &self.hostname;
        ensure!(
            (1..=63).contains(&name.len())
                && !name.starts_with('-')
                && !name.ends_with('-')
                && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-'),
            "hostname must be a single DNS label of 1 to 63 characters"
        );
        Ok(self)
    }
}
