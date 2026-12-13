use std::{
    io::{Read, Write},
    net::{Ipv4Addr, TcpStream},
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    thread,
    time::Duration,
};

use anyhow::{Result, ensure};
use esp_idf_svc::{
    hal::reset,
    ota::{EspOta, SlotState},
    sys,
};
use gomas_esp32::{Firmware, HTTP_PORT, Version, receive_image};
use log::{info, warn};

// Fail the build if the SDK configuration would accept unsigned images.
const _: () = assert!(sys::CONFIG_SECURE_SIGNED_ON_UPDATE_NO_SECURE_BOOT == 1);
const _: () = assert!(sys::CONFIG_BOOTLOADER_APP_ROLLBACK_ENABLE == 1);

pub struct Device {
    sha256: String,
    slot: String,
    confirmed: AtomicBool,
}

impl Device {
    pub fn start() -> Result<Arc<Self>> {
        let running = EspOta::new()?.get_running_slot()?;
        let hash = running
            .firmware
            .and_then(|f| f.signature)
            .ok_or_else(|| anyhow::anyhow!("missing application descriptor"))?;
        let pending = running.state == SlotState::Unverified;
        let device = Arc::new(Self {
            sha256: hex::encode(hash.as_slice()),
            slot: running.label.to_string(),
            confirmed: AtomicBool::new(!pending),
        });
        info!(
            "Booted {} from {} (trial: {pending})",
            device.sha256, device.slot
        );
        if pending {
            // A reset before confirmation tells the bootloader to use the old slot.
            let trial = device.clone();
            thread::Builder::new()
                .name("trial".into())
                .stack_size(4096)
                .spawn(move || {
                    thread::sleep(Duration::from_secs(60));
                    if !trial.confirmed.load(Ordering::Acquire) {
                        warn!("Trial firmware failed startup checks, rolling back");
                        reset::restart();
                    }
                })?;
        }
        Ok(device)
    }

    // Called only after Wi-Fi has associated and DHCP has completed.
    pub fn confirm(&self) -> Result<()> {
        if self.confirmed.load(Ordering::Acquire) {
            return Ok(());
        }
        let timeout = Duration::from_secs(3);
        let mut stream =
            TcpStream::connect_timeout(&(Ipv4Addr::LOCALHOST, HTTP_PORT).into(), timeout)?;
        stream.set_read_timeout(Some(timeout))?;
        stream.set_write_timeout(Some(timeout))?;
        stream
            .write_all(b"GET /version HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")?;
        let mut response = String::new();
        stream.read_to_string(&mut response)?;
        ensure!(
            response.starts_with("HTTP/1.1 200 ") && response.contains(&self.sha256),
            "HTTP health check failed"
        );
        EspOta::new()?.mark_running_slot_valid()?;
        self.confirmed.store(true, Ordering::Release);
        info!("Trial firmware confirmed");
        Ok(())
    }
}

impl Firmware for Device {
    fn version(&self) -> Version {
        Version {
            version: env!("CARGO_PKG_VERSION"),
            sha256: self.sha256.clone(),
            slot: self.slot.clone(),
            confirmed: self.confirmed.load(Ordering::Acquire),
        }
    }

    fn install(&self, input: &mut dyn Read, length: usize) -> Result<()> {
        let mut ota = EspOta::new()?;
        // Erase each sector only when its bytes arrive. Dropping an unfinished
        // update aborts it, leaving the selected boot slot unchanged.
        let mut update =
            ota.initiate_update_with_known_size(sys::OTA_WITH_SEQUENTIAL_WRITES as usize)?;
        receive_image(input, length, |sector| Ok(update.write(sector)?))?;
        // ESP-IDF checks the RSA signature against the running signed image.
        update.finish()?.activate()?;
        Ok(())
    }

    fn restart(&self) {
        thread::sleep(Duration::from_millis(500));
        reset::restart();
    }
}
