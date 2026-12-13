use std::sync::Arc;

use anyhow::{Result, ensure};

pub const CHANNELS: usize = 8;
pub type Outputs = [bool; CHANNELS];

struct Keyframe {
    ts: f64,
    on: bool,
}

pub struct Show {
    channels: [Arc<[Keyframe]>; CHANNELS],
    end: f64,
    bytes: usize,
}

impl Show {
    // See FORMAT.md. Each distinct track occurs once, in request order.
    pub fn decode(mut body: &[u8], mapping: &[String]) -> Result<Self> {
        fn take<'a>(bytes: &mut &'a [u8], n: usize) -> Result<&'a [u8]> {
            let (value, rest) = bytes
                .split_at_checked(n)
                .ok_or_else(|| anyhow::anyhow!("truncated playback data"))?;
            *bytes = rest;
            Ok(value)
        }
        fn count(bytes: &mut &[u8]) -> Result<usize> {
            Ok(u32::from_le_bytes(take(bytes, 4)?.try_into()?) as usize)
        }

        ensure!(take(&mut body, 4)? == b"GOM1", "unknown playback format");
        let last = f64::from_le_bytes(take(&mut body, 8)?.try_into()?);
        ensure!(last.is_finite() && last >= 0.0, "invalid show duration");
        let mut channels: [Arc<[Keyframe]>; CHANNELS] = std::array::from_fn(|_| Arc::default());
        let mut bytes = size_of::<Self>();
        for (i, name) in mapping.iter().enumerate() {
            if let Some(first) = mapping[..i].iter().position(|n| n == name) {
                channels[i] = channels[first].clone();
                continue;
            }
            let len = count(&mut body)?;
            ensure!(take(&mut body, len)? == name.as_bytes(), "track mismatch");
            let n = count(&mut body)?;
            // A truncated response can be retried. A complete show too large
            // for the cache cannot, even if its wire representation fits.
            let data = take(&mut body, n.saturating_mul(9))?;
            ensure!(
                n <= (crate::CACHE_BYTES - bytes) / size_of::<Keyframe>(),
                crate::ShowTooLarge::Cache
            );
            bytes += n * size_of::<Keyframe>();
            let mut frames = Vec::new();
            frames.try_reserve_exact(n)?;
            let mut previous = 0.0;
            for frame in data.chunks_exact(9) {
                let ts = f64::from_le_bytes(frame[..8].try_into()?);
                ensure!(
                    ts >= previous && ts <= last && frame[8] <= 1,
                    "invalid playback frame"
                );
                frames.push(Keyframe {
                    ts,
                    on: frame[8] == 1,
                });
                previous = ts;
            }
            channels[i] = frames.into();
        }
        ensure!(body.is_empty(), "unexpected playback data");
        Ok(Self {
            channels,
            end: last + 1.0,
            bytes,
        })
    }

    pub fn memory_bytes(&self) -> usize {
        self.bytes
    }

    // A lookup by absolute time catches up after a download or a missed tick.
    // partition_point also selects the last keyframe at an equal timestamp.
    pub fn frame(&self, elapsed_us: i64) -> Option<Outputs> {
        let t = elapsed_us as f64 / 1_000_000.0;
        if t > self.end {
            return None;
        }
        Some(self.channels.each_ref().map(|frames| {
            let due = frames.partition_point(|frame| frame.ts <= t);
            due > 0 && frames[due - 1].on
        }))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn equal_times_use_the_last_value_and_repeated_pins_share_frames() {
        let mut body = b"GOM1".to_vec();
        body.extend(0.2_f64.to_le_bytes());
        body.extend(4_u32.to_le_bytes());
        body.extend(b"Roof");
        body.extend(4_u32.to_le_bytes());
        for (ts, on) in [(0.0_f64, 1), (0.1, 0), (0.1, 1), (0.2, 0)] {
            body.extend(ts.to_le_bytes());
            body.push(on);
        }
        let show = Show::decode(&body, &["Roof"; CHANNELS].map(String::from)).unwrap();
        assert_eq!(show.frame(-1), Some([false; CHANNELS]));
        assert_eq!(show.frame(0), Some([true; CHANNELS]));
        assert_eq!(show.frame(100_000), Some([true; CHANNELS]));
        assert_eq!(show.frame(200_000), Some([false; CHANNELS]));
        assert_eq!(
            show.memory_bytes(),
            size_of::<Show>() + 4 * size_of::<Keyframe>()
        );
    }

    #[test]
    fn empty_show_ends_after_one_second() {
        let mut body = b"GOM1".to_vec();
        body.extend(0_f64.to_le_bytes());
        let show = Show::decode(&body, &[]).unwrap();
        assert_eq!(show.frame(1_000_000), Some([false; CHANNELS]));
        assert_eq!(show.frame(1_000_001), None);
    }
}
