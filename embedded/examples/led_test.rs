//! Alternate two lights slowly enough to check their wiring without audio.
use std::{
    io::{BufRead, BufReader, Write},
    net::{Ipv4Addr, SocketAddr, TcpListener, TcpStream},
    thread,
    time::{Duration, SystemTime, UNIX_EPOCH},
};

use anyhow::{Context, Result, ensure};
use gomas_esp32::HTTP_PORT;
use sha2::{Digest, Sha256};

fn playback(query: &str) -> Result<Vec<u8>> {
    let mut body = b"GOM1".to_vec();
    body.extend(9_f64.to_le_bytes());
    for (key, name) in serde_urlencoded::from_str::<Vec<(String, String)>>(query)? {
        if key != "track" {
            continue;
        }
        body.extend((name.len() as u32).to_le_bytes());
        body.extend(name.as_bytes());
        let times = match name.as_str() {
            "Roof 1" => [0.0_f64, 1.5, 3.0, 4.5, 6.0, 7.5],
            "Roof 2" => [1.5, 3.0, 4.5, 6.0, 7.5, 9.0],
            _ => {
                body.extend(0_u32.to_le_bytes());
                continue;
            }
        };
        body.extend((times.len() as u32).to_le_bytes());
        for (i, ts) in times.into_iter().enumerate() {
            body.extend(ts.to_le_bytes());
            body.push(u8::from(i % 2 == 0));
        }
    }
    Ok(body)
}

fn command(board: SocketAddr, target: &str) -> Result<()> {
    let mut socket = TcpStream::connect_timeout(&board, Duration::from_secs(3))?;
    socket.set_read_timeout(Some(Duration::from_secs(10)))?;
    write!(
        socket,
        "GET {target} HTTP/1.1\r\nHost: {board}\r\nConnection: close\r\n\r\n"
    )?;
    let mut status = String::new();
    BufReader::new(socket).read_line(&mut status)?;
    ensure!(
        status.starts_with("HTTP/1.1 204 "),
        "Board replied {status:?}. Check the serial monitor."
    );
    Ok(())
}

fn send_fixture(listener: TcpListener, board: Ipv4Addr) -> Result<()> {
    let (mut socket, peer) = listener.accept()?;
    ensure!(peer.ip() == board, "Unexpected client");
    socket.set_read_timeout(Some(Duration::from_secs(3)))?;
    let mut lines = BufReader::new(&socket).lines();
    let request = lines.next().context("Missing HTTP request")??;
    let path = request
        .split_whitespace()
        .nth(1)
        .context("Missing request path")?;
    let body = playback(path.split_once('?').map_or("", |(_, query)| query))?;
    for line in lines {
        if line?.is_empty() {
            break;
        }
    }
    write!(
        socket,
        "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    )?;
    socket.write_all(&body)?;
    Ok(())
}

fn main() -> Result<()> {
    let ip: Ipv4Addr = std::env::args()
        .nth(1)
        .context("Pass the board's IPv4 address")?
        .parse()?;
    let board = SocketAddr::from((ip, HTTP_PORT));
    command(board, "/api/static?value=0")?;

    // The slave may already have this hash cached and never call back.
    let listener = TcpListener::bind((Ipv4Addr::UNSPECIFIED, 0))?;
    let port = listener.local_addr()?.port();
    thread::spawn(move || {
        if let Err(e) = send_fixture(listener, ip) {
            eprintln!("Could not serve show: {e}");
        }
    });
    let start = SystemTime::now().duration_since(UNIX_EPOCH)?.as_micros() + 2_000_000;
    let hash = hex::encode(Sha256::digest(
        b"alternating Roof 1 and Roof 2, three cycles, 1.5s",
    ));
    command(
        board,
        &format!(
            "/api/playSlave?name=led-test&sha256={hash}&masterPort={port}&slaveStartTimeMicro={start}&track=Roof+1&track=Roof+2"
        ),
    )?;
    println!("GPIO 4 and 5 should alternate three times, then both go dark and light together.");
    thread::sleep(Duration::from_secs(14));
    command(board, "/api/static?value=0")?;
    Ok(())
}
