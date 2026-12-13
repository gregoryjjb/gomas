use std::{
    net::IpAddr,
    sync::mpsc::{self, Receiver, SyncSender},
    time::{Duration, Instant},
};

use serde::Serialize;

// Match CONFIG_LWIP_SNTP_UPDATE_DELAY. Deadlines use a monotonic clock because
// the wall clock can jump in either direction when SNTP sets it.
const POLL: Duration = Duration::from_secs(60);
const GRACE: Duration = Duration::from_secs(5);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Server {
    Default,
    Master(IpAddr),
}

impl Server {
    pub fn name(self) -> String {
        match self {
            Self::Default => option_env!("GOMAS_NTP_SERVER")
                .unwrap_or("pool.ntp.org")
                .into(),
            Self::Master(ip) => ip.to_string(),
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Led {
    #[default]
    Red,
    Blue,
    Cyan,
    Green,
    Orange,
}

#[derive(Serialize)]
pub struct Status {
    master: Option<IpAddr>,
    ntp_server: Option<String>,
    last_sync_server: Option<String>,
    seconds_since_sync: Option<u64>,
    led: Led,
}

#[derive(Default)]
pub struct Clock {
    master: Option<IpAddr>,
    target: Option<Server>,
    deadline: Option<Instant>,
    last_sync: Option<(Server, Instant)>,
    led: Led,
    wake: Option<SyncSender<()>>,
}

impl Clock {
    // Only the Wi-Fi loop owns the SNTP client. Coalescing notifications keeps
    // network callbacks and play commands independent of client teardown.
    pub fn connected(&mut self, now: Instant) -> Receiver<()> {
        let (wake, changes) = mpsc::sync_channel(1);
        self.wake = Some(wake);
        self.select_preferred(now);
        changes
    }

    pub fn disconnected(&mut self) {
        self.target = None;
        self.deadline = None;
        self.wake = None;
        self.led = Led::Red;
    }

    fn notify(&self) {
        if let Some(wake) = &self.wake {
            let _ = wake.try_send(());
        }
    }

    pub(crate) fn observe_master(&mut self, ip: IpAddr, now: Instant) {
        if self.master != Some(ip) {
            self.master = Some(ip);
            if self.target.is_some() {
                self.select_preferred(now);
                self.notify();
            }
        }
    }

    fn select_preferred(&mut self, now: Instant) {
        self.target = Some(self.master.map_or(Server::Default, Server::Master));
        self.deadline = self.master.map(|_| now + GRACE);
        self.led = Led::Blue;
    }

    pub fn poll(&mut self, now: Instant) -> (Option<Server>, Led) {
        if self.deadline.is_some_and(|due| now >= due) {
            match self.target {
                Some(Server::Master(_)) => {
                    self.target = Some(Server::Default);
                    self.deadline = Some(now + POLL);
                    self.led = Led::Orange;
                }
                Some(Server::Default) => {
                    // Keep orange on retries until the master actually replies.
                    self.target = self.master.map(Server::Master);
                    self.deadline = Some(now + GRACE);
                }
                None => {}
            }
        }
        (self.target, self.led)
    }

    pub fn synced(&mut self, server: Server, now: Instant) {
        if self.target != Some(server) {
            return; // Late callback from the previous client.
        }
        self.last_sync = Some((server, now));
        match server {
            Server::Master(_) => {
                self.led = Led::Green;
                self.deadline = Some(now + POLL + GRACE);
            }
            Server::Default if self.master.is_none() => self.led = Led::Cyan,
            Server::Default => self.led = Led::Orange,
        }
        self.notify();
    }

    pub(crate) fn ready(&self) -> bool {
        self.last_sync.is_some()
    }

    pub fn status(&self) -> Status {
        Status {
            master: self.master,
            ntp_server: self.target.map(Server::name),
            last_sync_server: self.last_sync.map(|(s, _)| s.name()),
            seconds_since_sync: self.last_sync.map(|(_, t)| t.elapsed().as_secs()),
            led: self.led,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const PI: IpAddr = IpAddr::V4(std::net::Ipv4Addr::new(192, 0, 2, 1));
    const MASTER: Server = Server::Master(PI);

    #[test]
    fn default_until_first_play_and_master_until_a_missed_poll() {
        let start = Instant::now();
        let mut clock = Clock::default();
        assert_eq!(clock.poll(start), (None, Led::Red));
        let wake = clock.connected(start);
        assert_eq!(clock.poll(start), (Some(Server::Default), Led::Blue));
        assert!(!clock.ready());
        clock.synced(Server::Default, start);
        assert_eq!(clock.poll(start).1, Led::Cyan);
        wake.try_recv().unwrap();
        clock.observe_master(PI, start);
        wake.try_recv().unwrap();
        assert_eq!(clock.poll(start), (Some(MASTER), Led::Blue));
        clock.synced(MASTER, start);
        assert_eq!(clock.poll(start + POLL), (Some(MASTER), Led::Green));
        clock.synced(MASTER, start + POLL);
        assert_eq!(clock.poll(start + POLL + GRACE).1, Led::Green);
        assert_eq!(
            clock.poll(start + POLL * 2 + GRACE),
            (Some(Server::Default), Led::Orange)
        );
        assert!(clock.ready());
    }

    #[test]
    fn failed_master_falls_back_and_recovers_without_another_show() {
        let start = Instant::now();
        let mut clock = Clock::default();
        let _changes = clock.connected(start);
        clock.observe_master(PI, start);
        clock.observe_master(PI, start + Duration::from_secs(4));
        let timeout = start + GRACE;
        assert_eq!(clock.poll(timeout), (Some(Server::Default), Led::Orange));
        clock.synced(MASTER, timeout);
        assert!(!clock.ready()); // stale master callback
        clock.synced(Server::Default, timeout);
        assert!(clock.ready());
        assert_eq!(clock.poll(timeout).1, Led::Orange);
        let retry = timeout + POLL;
        assert_eq!(clock.poll(retry), (Some(MASTER), Led::Orange));
        clock.synced(MASTER, retry);
        assert_eq!(clock.poll(retry).1, Led::Green);
        assert_eq!(clock.status().last_sync_server, Some(PI.to_string()));
    }

    #[test]
    fn new_peer_interrupts_fallback_and_reconnect_preserves_clock() {
        let start = Instant::now();
        let mut clock = Clock::default();
        let _changes = clock.connected(start);
        clock.observe_master(PI, start);
        clock.poll(start + GRACE);
        let new_ip = "192.0.2.2".parse().unwrap();
        clock.observe_master(new_ip, start + GRACE);
        assert_eq!(
            clock.poll(start + GRACE),
            (Some(Server::Master(new_ip)), Led::Blue)
        );
        clock.synced(Server::Master(new_ip), start + GRACE);
        clock.disconnected();
        let later = start + Duration::from_secs(1200);
        assert_eq!(clock.poll(later), (None, Led::Red));
        let _changes = clock.connected(later);
        assert!(clock.ready());
        assert_eq!(clock.poll(later), (Some(Server::Master(new_ip)), Led::Blue));
    }
}
