# SDI-12 Noise Mitigation

Purpose: capture practical field guidance for reducing SDI-12 bus noise.

Audience: hardware integrators and operators troubleshooting unstable SDI-12 sensors.

Related Docs: [tide_client guide](../../tide_client/README.md), [Client config reference](config-reference.md)

This document provides best practices and practical tips for reducing electrical noise on an SDI-12 bus, grounded in the SDI-12 Electrical Interface Specification (v1.3/v1.4) and field experience.

---

## 1. Overview of SDI-12 Noise Issues

- **Symptoms**: Unparseable or corrupted sensor readings, intermittent communication failures.
- **Common Causes**: Long cable runs, floating or improperly biased data lines, marginal 3.3V logic levels, power-supply noise coupling into data lines, ground loops/ground bounce, improper shielding.

---

## 2. Idle-Line Bias (Pull-Down to GND, NOT Pull-Up)

- **Do NOT use pull-up resistors or `INPUT_PULLUP`**: SDI-12 uses **inverted logic** with `0 V` (`-0.5 V ... +1.0 V`) as idle/marking (logic `1`) and `+5 V` (`+3.5 V ... +5.5 V`) as active/spacing/break (logic `0`). Pulling the data line up to VCC holds the bus in a continuous break state and prevents communication.
- **Weak Pull-Down to GND (per SDI-12 Spec §3.1.2)**: Every SDI-12 transmitter has a mandatory `1 kΩ ... 2 kΩ` source resistance, and each standby device presents `160 kΩ ... 360 kΩ` (nominally `200 kΩ`) to GND. A low-value resistor such as `4.7 kΩ` to GND will voltage-divide the `5 V` high level down toward the `3.5 V` threshold. If a floating Arduino input picks up idle noise, use a **weak pull-down resistor of `100 kΩ ... 200 kΩ` between SDI-12 Data and GND** (not VCC), or rely on compliant sensor internal pull-downs.

---

## 3. Cable Management

- **Shorten Cable Lengths**: The SDI-12 specification supports up to 60m under ideal conditions, but practical setups often benefit from much shorter runs. Minimize cable length wherever possible.
- **Twisted Pair & Shielding**: Use shielded, twisted-pair cable for the SDI-12 data and ground conductors. Connect the shield to earth ground at one end only.
- **Routing**: Keep SDI-12 cables away from high-current power lines, motors, and switching supplies to prevent electromagnetic interference (EMI).

---

## 4. Power Supply & Decoupling

- **Decoupling Capacitors (Power Rails Only)**: Install a 0.1μF ceramic capacitor (optionally in parallel with a 10μF electrolytic/tantalum capacitor on long power runs) between **VCC and GND** at the power input terminals of each SDI-12 device. **Never place a capacitor on the SDI-12 data line**, as excess bus capacitance slows 1200-baud edges and causes framing errors.
- **Common Power Source (Case Study)**: A field test used a Waveshare PoE HAT (C) module to power the Raspberry Pi, Arduino, SE200 sensor, and PLS-C logger simultaneously from a single 12V output pin.
    - Result: Virtually no SDI-12 noise observed under this configuration.
    - Module details: https://www.waveshare.com/wiki/PoE_HAT_(C)

---

## 5. Field Experience & Community Insights

- **GitHub Discussion**: An issue comment on the EnviroDIY Arduino-SDI-12 repository (`neilh10`) highlights ground bounce vs. data-line noise, recommending short power/ground wires and deriving +5V and +12V from a common supply: https://github.com/EnviroDIY/Arduino-SDI-12/issues/76#issuecomment-844379075

---

## 6. Software & Firmware Mitigations

- **`tide_client` protocol hardening** (`tide_client/protocol/sdi12/session.go`):
  - Holds one bus lock across a sensor's full measurement + wait + `aD<n>!` retrieval so sensors sharing one bus never interleave commands or wake breaks.
  - Reads complete `\r\n`-terminated lines, strips leading idle-line noise, enforces strict SDI-12 signed decimal syntax, and logs raw hex frames on parse/CRC failures.
  - Uses SDI-12 v1.3 **`aCC!` + CRC-16** with up to 3 frame retries on `OTT PLS-C`, and **`aD0!` re-read verification** (2-of-3 tie-breaker) on SDI-12 v1.2 `OTT SE 200`.
- **Staggered cron schedules**: Avoid firing multiple SDI-12 devices on the same bus at the exact same second (e.g. use `0 */2 * * * *` and `30 */2 * * * *`).
- **Arduino bridge firmware** (`arduino/arduino.ino`):
  - Uses static buffers (no dynamic `String` heap fragmentation), calls `mySDI12.clearBuffer()` before every `sendCommand`, and buffers each full SDI-12 frame with a 20 ms inter-character timeout before writing to USB serial.
  - **Logic-level warning**: SDI-12 expects 3.5V–5.5V logic high (5V nominal). Avoid driving an SDI-12 bus directly from a 3.3V/8MHz board (e.g. SparkFun Pro Micro 3.3V, USB PID `1b4f:9204`) without a 5V level shifter; prefer a 5V/16MHz board (Uno/Nano).

---

## 7. Summary of Recommendations

1. **Use 5V logic** (or level shifting) and clean common power/ground (e.g., PoE HAT).
2. **Shorten cable runs** and use shielded, twisted-pair wiring.
3. **Install decoupling capacitors** (0.1μF) at each device’s VCC–GND.
4. **Isolate routing** away from noisy power or signal cables.
5. **Keep `tide_client` SDI-12 CRC/re-read retries and staggered cron schedules enabled**, and flash the updated `arduino/arduino.ino` during on-site maintenance.

Implementing a combination of these measures will greatly improve SDI-12 communication reliability in the field.
