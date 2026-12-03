#include <SDI12.h>

#define SERIAL_BAUD 9600 /*!< The baud rate for the host USB serial port */

// Default SDI-12 data pin:
// - Arduino Uno / Nano (ATmega328P): D7 works (all pins support PCINT).
// - SparkFun Pro Micro / Leonardo (ATmega32U4): D7 (PE6) has NO PCINT!
//   Set DATA_PIN to the wired PCINT pin (8, 9, 10, 11, 14, 15, or 16) before flashing.
#ifndef DATA_PIN
#define DATA_PIN 7
#endif

#if defined(__AVR_ATmega32U4__)
#if !(DATA_PIN == 8 || DATA_PIN == 9 || DATA_PIN == 10 || DATA_PIN == 11 || \
      DATA_PIN == 14 || DATA_PIN == 15 || DATA_PIN == 16)
#error "ATmega32U4 (Pro Micro / Leonardo) requires a PCINT pin for DATA_PIN (8, 9, 10, 11, 14, 15, or 16)."
#endif
#endif

// Optional AVR hardware watchdog. ONLY enable on Optiboot (Uno / New-Bootloader
// Nano) or Caterina (Pro Micro). Old-bootloader Nano clones (ATmegaBOOT) do not
// clear WDRF on reset and will boot-loop if the watchdog fires.
// #define ENABLE_WDT
#ifdef ENABLE_WDT
#include <avr/wdt.h>
#endif

static const uint8_t SERIAL_BUF_SIZE = 64;
static const uint8_t SDI_BUF_SIZE = 96;
static const uint16_t STICKY_WAIT_MS = 200;
static const uint16_t FIRST_BYTE_WAIT_MS = 100;
static const uint16_t INTER_CHAR_TIMEOUT_MS = 20; // 1200 baud 7E1 = 8.33ms/char + up to 1.66ms gap
static const uint16_t MAX_FRAME_WAIT_MS = 1200;

/** Define the SDI-12 bus */
SDI12 mySDI12(DATA_PIN);

static uint8_t serialBuf[SERIAL_BUF_SIZE];
static uint8_t serialLen = 0;
static bool serialOverflow = false;

static uint8_t sdiBuf[SDI_BUF_SIZE];
static uint8_t sdiLen = 0;

static void wdtKick()
{
#ifdef ENABLE_WDT
	wdt_reset();
#endif
}

static void delayWithWdt(uint16_t ms)
{
	uint32_t start = millis();
	while ((uint32_t)(millis() - start) < ms)
	{
		wdtKick();
		delay(1);
	}
}

// Drain one SDI-12 response line into sdiBuf without interleaving USB Serial
// writes mid-frame (important on ATmega32U4 where USB interrupts add jitter
// to 1200-baud pin-change sampling). Stops on '\n', buffer full, inter-char
// gap, or frame deadline, then forwards the buffered bytes to the host.
static void readAndForwardSDI12Frame()
{
	sdiLen = 0;
	uint32_t frameStart = millis();
	uint32_t lastByteAt = frameStart;

	while (sdiLen < SDI_BUF_SIZE && (uint32_t)(millis() - frameStart) < MAX_FRAME_WAIT_MS)
	{
		wdtKick();
		int avail = mySDI12.available();
		if (avail < 0)
		{
			mySDI12.clearBuffer();
			sdiLen = 0;
			return;
		}
		if (avail > 0)
		{
			int c = mySDI12.read();
			if (c >= 0)
			{
				sdiBuf[sdiLen++] = (uint8_t)c;
				lastByteAt = millis();
				if (c == '\n')
				{
					break;
				}
			}
			continue;
		}
		if ((uint32_t)(millis() - lastByteAt) >= INTER_CHAR_TIMEOUT_MS)
		{
			break;
		}
		delay(1);
	}

	if (sdiLen > 0)
	{
		Serial.write(sdiBuf, sdiLen);
		sdiLen = 0;
	}
}

void setup()
{
#ifdef ENABLE_WDT
	wdt_disable();
#endif

	Serial.begin(SERIAL_BAUD, SERIAL_8N1);
	// Bounded wait for native-USB CDC enumeration (Pro Micro / Leonardo) so
	// setup never hangs indefinitely if the host has not opened the port yet.
	uint32_t start = millis();
	while (!Serial && (uint32_t)(millis() - start) < 3000)
	{
		delay(10);
	}

	// Initiate serial connection to SDI-12 bus
	mySDI12.begin();
	delay(500); // allow things to settle
	mySDI12.clearBuffer();

#ifdef ENABLE_WDT
	wdt_enable(WDTO_8S);
#endif
}

void loop()
{
	wdtKick();

	// -- READ SDI-12 DATA (including async service requests such as SE200's "a\r\n") --
	int sdiAvail = mySDI12.available();
	if (sdiAvail < 0)
	{
		mySDI12.clearBuffer(); // RX ring buffer overflowed; discard stale bytes
		sdiLen = 0;
		return;
	}
	if (sdiAvail > 0)
	{
		readAndForwardSDI12Frame();
		return;
	}

	// -- READ HOST SERIAL COMMANDS --
	if (Serial.available())
	{
		int raw = Serial.read();
		if (raw < 0)
		{
			return;
		}
		uint8_t serialInByte = (uint8_t)raw;
		if (serialInByte == 0xFF) // 8 data bits is required
		{
			delayWithWdt(STICKY_WAIT_MS);
			if (Serial.available() || serialOverflow) // sticky or oversized frame
			{
				serialLen = 0;
				serialOverflow = false;
				return;
			}

			if (serialLen > 2 && serialBuf[serialLen - 2] == '!')
			{
				int8_t extraWakeTime = (int8_t)serialBuf[serialLen - 1];
				serialBuf[serialLen - 1] = '\0'; // NUL-terminate command right after '!'

				// Flush any idle-line noise accumulated before issuing the command.
				mySDI12.clearBuffer();
				sdiLen = 0;

				mySDI12.sendCommand((const char *)serialBuf, extraWakeTime);

				// Wait up to FIRST_BYTE_WAIT_MS for the sensor reply to begin.
				uint32_t waitStart = millis();
				while (mySDI12.available() == 0 && (uint32_t)(millis() - waitStart) < FIRST_BYTE_WAIT_MS)
				{
					wdtKick();
					delay(2);
				}
				int respAvail = mySDI12.available();
				if (respAvail > 0)
				{
					readAndForwardSDI12Frame();
				}
				else if (respAvail < 0)
				{
					mySDI12.clearBuffer();
				}
			}
			else if (serialLen == 1)
			{
				Serial.println(analogRead(serialBuf[0]));
			}
			serialLen = 0;
			serialOverflow = false;
		}
		else if (!serialOverflow)
		{
			if (serialLen < SERIAL_BUF_SIZE - 1) // reserve 1 byte for NUL terminator
			{
				serialBuf[serialLen++] = serialInByte;
			}
			else
			{
				serialOverflow = true;
			}
		}
	}
}
