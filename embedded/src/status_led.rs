use esp_idf_svc::{
    hal::{
        gpio::OutputPin,
        rmt::{
            PinState, Pulse, PulseTicks, Symbol, TxChannelDriver,
            config::TxChannelConfig,
            encoder::{BytesEncoder, BytesEncoderConfig},
        },
        units::FromValueType,
    },
    sys::EspError,
};
use gomas_esp32::clock::Led;
use log::warn;

// One onboard WS2812. RMT generates the pulses without tying up the lights thread.
pub struct StatusLed {
    tx: TxChannelDriver<'static>,
    encoder: BytesEncoder,
    shown: Option<Led>,
}

impl StatusLed {
    pub fn new(pin: impl OutputPin + 'static) -> Result<Self, EspError> {
        let config = TxChannelConfig {
            resolution: 20.MHz().into(),
            ..Default::default()
        };
        let tx = TxChannelDriver::new(pin, &config)?;
        // 25 ticks at 20 MHz give the WS2812's 1.25 µs bit period.
        let bit = |high| -> Result<Symbol, EspError> {
            Ok(Symbol::new(
                Pulse::new(PinState::High, PulseTicks::new(high)?),
                Pulse::new(PinState::Low, PulseTicks::new(25 - high)?),
            ))
        };
        let encoder = BytesEncoder::with_config(&BytesEncoderConfig {
            bit0: bit(7)?,
            bit1: bit(16)?,
            msb_first: true,
            ..Default::default()
        })?;
        Ok(Self {
            tx,
            encoder,
            shown: None,
        })
    }

    pub fn show(&mut self, color: Led) {
        if self.shown == Some(color) {
            return;
        }
        let [red, green, blue] = match color {
            Led::Red => [8, 0, 0],
            Led::Blue => [0, 0, 8],
            Led::Cyan => [0, 6, 6],
            Led::Green => [0, 8, 0],
            Led::Orange => [12, 3, 0],
        };
        match self
            .tx
            .send_and_wait(&mut self.encoder, &[green, red, blue], &Default::default())
        {
            Ok(()) => self.shown = Some(color),
            Err(e) => warn!("Status LED update failed: {e}"),
        }
    }
}
