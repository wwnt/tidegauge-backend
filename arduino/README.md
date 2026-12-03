# 1. Flash Arduino

1. Install Arduino IDE (or `arduino-cli`) and the `EnviroDIY/Arduino-SDI-12` library.
2. Open `arduino/arduino.ino`.
3. Verify `DATA_PIN` matches the board wiring:
   - Arduino Uno / Nano (`ATmega328P`): default `DATA_PIN 7` works.
   - SparkFun Pro Micro / Leonardo (`ATmega32U4`): `D7` (`PE6`) does **not** support PCINT; set `DATA_PIN` to the wired PCINT pin (`8`, `9`, `10`, `11`, `14`, `15`, or `16`). Also make sure the selected board voltage/frequency (`3.3V / 8MHz` vs `5V / 16MHz`) matches the physical crystal, or USB enumeration will stop working until a physical double-tap reset.
4. Connect the Arduino via USB cable and click Upload.
5. Optional build flags (for PlatformIO / `arduino-cli` builds):
   - `-DENABLE_WDT`: enables the 8-second AVR hardware watchdog. **Only enable on Optiboot or Caterina bootloaders**; old-bootloader Nano clones (`ATmegaBOOT`) boot-loop if the watchdog fires.
   - `-DSDI12_CHECK_PARITY`: enables 7E1 even-parity filtering inside `Arduino-SDI-12` (`SDI12.cpp`).

# 2. Supported functions

- SDI-12 bridge (fixed static buffers, pre-command `clearBuffer()`, 20 ms inter-char frame assembly without mid-frame USB TX)
- Read Analog Voltage

# 3. How to use

`0xFF` is used to separate commands.

The SDI-12 command should be followed by one byte of `extraWakeTime` for the second parameter of `sendCommand`.
(Check out the documentation here https://envirodiy.github.io/Arduino-SDI-12/class_s_d_i12.html)

## 3.1 Examples

### 3.1.1. Send SDI-12 command: `?!`

    3F 21 00 FF

### 3.1.2. Read A0 pin voltage (Uno = `14` / `0x0E`)

    0E FF
