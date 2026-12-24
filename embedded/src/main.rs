mod device;
mod status_led;

use std::{
    net::TcpListener,
    thread,
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};

use anyhow::{Result, anyhow, ensure};
use esp_idf_svc::{
    eventloop::EspSystemEventLoop,
    hal::{
        gpio::{PinDriver, Pins},
        peripherals::Peripherals,
    },
    http::{
        Method,
        client::{Configuration as HttpConfig, EspHttpConnection, FollowRedirectsPolicy},
    },
    log::EspLogger,
    mdns::EspMdns,
    nvs::{EspDefaultNvs, EspDefaultNvsPartition},
    sntp::{EspSntp, SntpConf, SyncMode},
    wifi::{
        BlockingWifi, ClientConfiguration, Configuration, EspWifi, PowerSaveMode, WifiDeviceId,
    },
};
use gomas_esp32::{
    CHANNELS, Config, HTTP_PORT, MAX_CONFIG_BYTES, SharedPlayer, check_show_size,
    clock::{Led, Server},
    serve,
};
use log::{info, warn};
use status_led::StatusLed;

const BIAS_US: i64 = 100_000;

// EspDefaultNvs::set_blob erases its target before writing. Alternate slots
// so a failed write or loss of power leaves the previous config intact.
const SLOTS: [&str; 2] = ["config0", "config1"];

fn load_config(store: &EspDefaultNvs, slot: u8, default_name: &str) -> Result<Config> {
    let mut buffer = vec![0; MAX_CONFIG_BYTES];
    if let Some(bytes) = store.get_blob(SLOTS[slot as usize], &mut buffer)? {
        match Config::from_storage(bytes) {
            Ok(config) => return Ok(config),
            Err(e) => warn!("Invalid saved config, using defaults: {e}"),
        }
    }
    Ok(Config {
        hostname: default_name.to_owned(),
    })
}

fn rename(mdns: &mut EspMdns, hostname: &str) -> Result<(), esp_idf_svc::sys::EspError> {
    mdns.set_hostname(hostname)?;
    mdns.set_service_txt_item("_gomas", "_tcp", "hostname", hostname)
}

fn start_lights(pins: Pins, player: SharedPlayer) -> Result<StatusLed> {
    let mut status = StatusLed::new(pins.gpio48)?;
    status.show(Led::Red);
    let mut outputs = [
        PinDriver::output(pins.gpio4)?,
        PinDriver::output(pins.gpio5)?,
        PinDriver::output(pins.gpio6)?,
        PinDriver::output(pins.gpio7)?,
        PinDriver::output(pins.gpio8)?,
        PinDriver::output(pins.gpio9)?,
        PinDriver::output(pins.gpio10)?,
        PinDriver::output(pins.gpio11)?,
    ];
    for pin in &mut outputs {
        pin.set_low()?;
    }
    thread::Builder::new()
        .name("lights".into())
        .stack_size(8192)
        .spawn(move || {
            let mut previous = [false; CHANNELS];
            loop {
                let now = SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .unwrap_or_default();
                let frame = player
                    .lock()
                    .unwrap()
                    .frame(now.as_micros() as i64, BIAS_US);
                for ((pin, old), on) in outputs.iter_mut().zip(&mut previous).zip(frame) {
                    if *old != on {
                        match pin.set_level(on.into()) {
                            Ok(()) => *old = on,
                            Err(e) => warn!("GPIO write failed: {e}"),
                        }
                    }
                }
                thread::sleep(Duration::from_millis(5));
            }
        })?;

    Ok(status)
}

fn start_clock(server: Server, player: SharedPlayer) -> Result<EspSntp<'static>> {
    let name = server.name();
    info!("Syncing clock with {name}");
    let config = SntpConf {
        servers: [&name],
        sync_mode: SyncMode::Immediate,
        ..Default::default()
    };
    Ok(EspSntp::new_with_callback(&config, move |_| {
        player.lock().unwrap().clock.synced(server, Instant::now());
        info!("Clock synchronized via {server:?}");
    })?)
}

fn main() {
    esp_idf_svc::sys::link_patches();
    EspLogger::initialize_default();
    if let Err(e) = run() {
        warn!("Startup failed: {e:#}");
        thread::sleep(Duration::from_secs(2));
        esp_idf_svc::hal::reset::restart();
    }
}

fn run() -> Result<()> {
    let device = device::Device::start()?;
    let peripherals = Peripherals::take()?;
    let player = SharedPlayer::default();
    let mut status = start_lights(peripherals.pins, player.clone())?;
    let events = EspSystemEventLoop::take()?;
    let nvs = EspDefaultNvsPartition::take()?;
    let store = EspDefaultNvs::new(nvs.clone(), "gomas", true)?;
    let radio = EspWifi::new(peripherals.modem, events.clone(), Some(nvs))?;
    let mut wifi = BlockingWifi::wrap(radio, events)?;
    wifi.set_configuration(&Configuration::Client(ClientConfiguration {
        ssid: env!("GOMAS_WIFI_SSID")
            .try_into()
            .map_err(|_| anyhow!("SSID exceeds 32 bytes"))?,
        password: env!("GOMAS_WIFI_PASSWORD")
            .try_into()
            .map_err(|_| anyhow!("password exceeds 64 bytes"))?,
        ..Default::default()
    }))?;
    wifi.start()?;
    wifi.wifi_mut().set_power_save(PowerSaveMode::None)?;
    let mac = wifi.wifi().get_mac(WifiDeviceId::Sta)?;
    let instance = format!("gomas-{}", hex::encode(&mac[3..]));
    let mut slot = store.get_u8("active")?.unwrap_or(0) & 1;
    let config = load_config(&store, slot, &instance)?;

    // Keep the service ID stable so a rename updates the same entry on the master.
    let mut mdns = EspMdns::take()?;
    mdns.set_hostname(&config.hostname)?;
    mdns.add_service(
        Some(&instance),
        "_gomas",
        "_tcp",
        HTTP_PORT,
        &[("hostname", &config.hostname)],
    )?;
    info!("Advertising {}.local", config.hostname);
    serve(
        TcpListener::bind(("0.0.0.0", HTTP_PORT))?,
        player.clone(),
        config,
        move |old, new| {
            let next = slot ^ 1;
            store.set_blob(SLOTS[next as usize], &serde_json::to_vec(new)?)?;
            let changed = old.hostname != new.hostname;
            let updated = if changed {
                rename(&mut mdns, &new.hostname)
            } else {
                Ok(())
            };
            if let Err(e) = updated.and_then(|()| store.set_u8("active", next)) {
                if changed {
                    if let Err(err) = rename(&mut mdns, &old.hostname) {
                        warn!("Could not restore mDNS hostname: {err}");
                    }
                }
                return Err(e.into());
            }
            slot = next;
            info!("Saved config for {}.local", new.hostname);
            Ok(())
        },
        download,
        device.clone(),
    )?;

    loop {
        if let Err(e) = wifi.connect().and_then(|_| wifi.wait_netif_up()) {
            warn!("Wi-Fi connection failed ({e}), retrying");
            let _ = wifi.disconnect();
            thread::sleep(Duration::from_secs(3));
            continue;
        }
        let ip = wifi.wifi().sta_netif().get_ip_info()?.ip;
        info!("Listening on http://{ip}");
        let changes = player.lock().unwrap().clock.connected(Instant::now());
        let mut active = None;
        let mut client = None;
        while wifi.is_up()? {
            let (target, led) = player.lock().unwrap().clock.poll(Instant::now());
            status.show(led);
            if target != active {
                // Stop the singleton client outside the player lock. Its callback
                // can take the same lock while a previous reply is being handled.
                drop(client.take());
                client = target
                    .map(|server| start_clock(server, player.clone()))
                    .transpose()?;
                active = target;
            }
            device.confirm()?;
            let _ = changes.recv_timeout(Duration::from_secs(1));
        }
        player.lock().unwrap().clock.disconnected();
        status.show(Led::Red);
        warn!("Wi-Fi lost, reconnecting");
    }
}

fn download(url: &str) -> Result<Vec<u8>> {
    let timeout = Duration::from_secs(5);
    let start = Instant::now();
    let mut client = EspHttpConnection::new(&HttpConfig {
        timeout: Some(timeout),
        // Escaped UTF-8 track names can exceed the default request buffer.
        buffer_size_tx: Some(url.len() + 256),
        follow_redirects_policy: FollowRedirectsPolicy::FollowNone,
        ..Default::default()
    })?;
    client.initiate_request(Method::Get, url, &[("Accept-Encoding", "identity")])?;
    client.initiate_response()?;
    let headers = start.elapsed();
    ensure!(
        client.status() == 200,
        "master returned HTTP {}",
        client.status()
    );

    // Go also serves chunked responses, so enforce the limit on every read.
    let length = client
        .header("Content-Length")
        .map(str::parse::<usize>)
        .transpose()?
        .filter(|&n| n > 0);
    check_show_size(length.unwrap_or_default())?;
    let mut raw = Vec::new();
    raw.try_reserve_exact(length.unwrap_or_default())?;
    let mut buf = [0; 4096];
    loop {
        let n = client.read(&mut buf)?;
        ensure!(start.elapsed() <= timeout, "show download timed out");
        if n == 0 {
            ensure!(length.is_none_or(|len| raw.len() == len), "incomplete show");
            info!(
                "Show HTTP: {} bytes, headers {} ms, body {} ms",
                raw.len(),
                headers.as_millis(),
                (start.elapsed() - headers).as_millis()
            );
            return Ok(raw);
        }
        check_show_size(raw.len() + n)?;
        raw.try_reserve(n)?;
        raw.extend_from_slice(&buf[..n]);
    }
}
