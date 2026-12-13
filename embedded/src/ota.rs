use std::{
    io::{self, Read},
    net::TcpStream,
    sync::{Arc, mpsc},
    thread,
    time::{Duration, Instant},
};

use anyhow::{Result, ensure};
use serde::Serialize;

use crate::http::respond;

pub const MAX_IMAGE_BYTES: usize = 4 * 1024 * 1024; // One slot in partitions.csv
const SECTOR: usize = 4096;

#[derive(Serialize)]
pub struct Version {
    pub version: &'static str,
    pub sha256: String,
    pub slot: String,
    pub confirmed: bool,
}

pub trait Firmware: Send + Sync + 'static {
    fn version(&self) -> Version;
    /// Return success only after validating the signature and selecting the next boot slot.
    fn install(&self, input: &mut dyn Read, length: usize) -> Result<()>;
    fn restart(&self);
}

// The signed ESP image ends with a separate, sector-aligned signature block.
// These format checks catch mistakes early. ESP-IDF performs cryptographic verification.
pub fn receive_image(
    input: &mut dyn Read,
    length: usize,
    mut write: impl FnMut(&[u8]) -> Result<()>,
) -> Result<()> {
    ensure!(
        (2 * SECTOR..=MAX_IMAGE_BYTES).contains(&length) && length % SECTOR == 0,
        "invalid signed image length"
    );
    let start = Instant::now();
    let mut sector = vec![0; SECTOR];
    for offset in (0..length).step_by(SECTOR) {
        let mut filled = 0;
        while filled < SECTOR {
            ensure!(
                start.elapsed() < Duration::from_secs(120),
                "upload timed out"
            );
            let n = input.read(&mut sector[filled..])?;
            ensure!(n > 0, "truncated firmware");
            filled += n;
        }
        if offset == 0 {
            ensure!(
                sector[0] == 0xe9 && sector[12..14] == [9, 0],
                "expected ESP32-S3 app"
            );
        }
        if offset + SECTOR == length {
            ensure!(sector[0] == 0xe7, "missing signature block");
        }
        write(&sector)?;
    }
    Ok(())
}

pub(crate) struct Upload {
    pub stream: TcpStream,
    pub prefix: Vec<u8>,
    pub length: usize,
}

impl Upload {
    fn install(&mut self, firmware: &impl Firmware) -> Result<()> {
        self.stream
            .set_read_timeout(Some(Duration::from_secs(10)))?;
        let mut input = self.prefix.as_slice().chain(&mut self.stream);
        firmware.install(&mut input, self.length)
    }
}

pub(crate) struct Updates<F> {
    pub firmware: Arc<F>,
    sender: mpsc::SyncSender<Upload>,
}

impl<F: Firmware> Updates<F> {
    pub fn start(firmware: Arc<F>) -> io::Result<Self> {
        // No waiting queue. A second upload must never overwrite a pending update.
        let (sender, receiver) = mpsc::sync_channel::<Upload>(0);
        let device = firmware.clone();
        thread::Builder::new()
            .name("ota".into())
            .stack_size(24 * 1024)
            .spawn(move || {
                for mut upload in receiver {
                    if let Err(e) = upload.install(device.as_ref()) {
                        log::warn!("Update rejected: {e:#}");
                        let _ = respond(upload.stream, "422 Unprocessable Content");
                        continue;
                    }
                    // Reboot even if the client closed after sending the last byte.
                    let _ = respond(upload.stream, "202 Accepted");
                    device.restart();
                }
            })?;
        Ok(Self { firmware, sender })
    }

    pub fn submit(&self, upload: Upload) -> io::Result<()> {
        if !self.firmware.version().confirmed {
            return respond(upload.stream, "503 Service Unavailable");
        }
        match self.sender.try_send(upload) {
            Ok(()) => Ok(()),
            Err(mpsc::TrySendError::Full(u) | mpsc::TrySendError::Disconnected(u)) => {
                respond(u.stream, "503 Service Unavailable")
            }
        }
    }
}
