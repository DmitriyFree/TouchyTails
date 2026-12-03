// TouchyTails - nRF52840 Super Mini (nice!nano compatible), battery-powered port
// Framework: Arduino, Adafruit nRF52 core (Bluefruit52Lib, SoftDevice S140, FreeRTOS)
//
// Event-driven: loop() is suspended, no polling. The CPU sleeps between BLE connection
// events. LED patterns run in a small FreeRTOS task that sleeps until a pattern is requested.

#include <Arduino.h>
#include <bluefruit.h>
#include <nrf_gpio.h>
#include <string.h>
#include <stdlib.h>

// ==== CONFIG ====
#define DEVICE_NAME      "TouchyTails"
// Same UUIDs as the ESP32 version (0000ab00-0000-1000-8000-00805f9b34fb / ...ab01...),
// as 16-bit shorthand: equivalent for hosts and keeps the advertising packet small.
#define SERVICE_UUID16   0xAB00
#define CHAR_UUID16      0xAB01

// ---- Pins ----
#define MOTOR_PIN        3          // Arduino pin number (D3) -> motor MOSFET/driver (gate pulldown!)
#define LED_R_GPIO       NRF_GPIO_PIN_MAP(0, 13)   // onboard RGB LED, raw nRF GPIOs
#define LED_G_GPIO       NRF_GPIO_PIN_MAP(0, 30)
#define LED_B_GPIO       NRF_GPIO_PIN_MAP(0, 6)
#define LED_R_ON_LEVEL   0          // 0 = lit when the pin is LOW (active low)
#define LED_G_ON_LEVEL   0
#define LED_B_ON_LEVEL   0
#define LED_SELFTEST     0          // 1 = at boot show red, green, blue, white (400 ms each)

// ---- Behaviour (as on the ESP32 version) ----
#define DURATION_LIMIT   500        // ms: motor off if no new value arrives
#define WATCHDOG_LIMIT   6000       // ms: drop link if host silent (it pings every 2 s)
#define MOTOR_SCALE      0.5f       // global strength: host value 1.0 -> 50% duty. Applies to
                                    // everything incl. the boot buzz. 1.0f = full power.

// ---- Radio / power ----
#define TX_POWER_DBM         0      // -40..+8. Raise to +4 / +8 if range is short (costs power).
#define USE_DCDC             1      // saves ~30% radio current. Needs the DCDC inductor on the
                                    // board; if BLE does not work at all, set 0.
// Connection params requested from the host (it may override). Units: 1.25 ms.
#define CONN_INTERVAL_MIN    16     // 20 ms
#define CONN_INTERVAL_MAX    32     // 40 ms
#define SLAVE_LATENCY        0      // >0 saves power but adds (latency+1)*interval of write delay
#define SUPERVISION_TIMEOUT  400    // units of 10 ms -> 4 s
// Advertising intervals, units 0.625 ms: fast for a while, then slow.
#define ADV_FAST_INTERVAL    160    // 100 ms
#define ADV_SLOW_INTERVAL    1600   // 1 s
#define ADV_FAST_TIMEOUT_S   30
// Deep sleep: if there has been no BLE activity (connect, disconnect, ping, write) for this
// many minutes, enter System OFF with no wake source. Reset button / power cycle revives it.
// 0 = disabled.
#define IDLE_OFF_MINUTES     10
#define IDLE_POLL_MS         30000

// ---- Boot sign of life ----
#define BOOT_BUZZ_MS         500
#define BOOT_BUZZ_DUTY       1.0f   // before MOTOR_SCALE

// ---- Battery indicator (LED color) ----
#define BAT_BLINK_PERIOD_MS  10000  // blink period while connected
#define BAT_GREEN_V          3.80f  // >= this: green  (about 50% or more)
#define BAT_YELLOW_V         3.60f  // >= this: yellow (about 20-50%), below: red
#define BAT_USB_V            4.35f  // above this VDDH is the USB rail, not the cell: white

#define DISCONNECT_BLINK     1      // blink a code after a link drop (see disconnectCb)

// ==== BLE objects ====
BLEService        svc(SERVICE_UUID16);
BLECharacteristic chr(CHAR_UUID16);

// ==== STATE ====
static SoftwareTimer motorTimer, wdogTimer, offTimer, bootBuzzTimer;
static SemaphoreHandle_t motorMx;
static volatile uint16_t connHandle = BLE_CONN_HANDLE_INVALID;
static volatile uint32_t lastActivity = 0;
static uint32_t motorGpio = 0;
static bool pwmRunning = false;
static uint8_t pwmDuty = 0;

static inline void markActivity() { lastActivity = millis(); }

// ==== RGB LED (raw GPIO, per-LED polarity) ====
enum : uint8_t { C_OFF = 0, C_RED = 1, C_GREEN = 2, C_YELLOW = 3, C_BLUE = 4, C_MAGENTA = 5, C_CYAN = 6, C_WHITE = 7 };
struct LedStep { uint8_t color; uint16_t ms; };   // sequence of steps; LED ends OFF

static const uint32_t LED_GPIOS[3] = { LED_R_GPIO, LED_G_GPIO, LED_B_GPIO };
static const uint8_t  LED_ON[3]    = { LED_R_ON_LEVEL, LED_G_ON_LEVEL, LED_B_ON_LEVEL };

static void setLed(uint8_t rgb) {
  for (int i = 0; i < 3; i++) {
    bool on = (rgb >> i) & 1;
    nrf_gpio_pin_write(LED_GPIOS[i], on ? LED_ON[i] : !LED_ON[i]);
  }
}

// Battery colors: GREEN good, YELLOW getting low, RED low, WHITE = on USB (level unknown),
// MAGENTA = measurement failed.
// Other blinks:
//   boot:      3 white blinks, then battery color (long)       connected: 2 cyan blinks
//   watchdog:  1 long red (silent host dropped)
//   link lost: 5 red | host hung up: 4 yellow | other reason: 6 magenta
//   idle sleep: 2 slow yellow
static const LedStep SEQ_CONNECTED[]   = {{C_CYAN, 40}, {C_OFF, 120}, {C_CYAN, 40}};
static const LedStep SEQ_WATCHDOG[]    = {{C_RED, 400}};
static const LedStep SEQ_LINK_LOST[]   = {{C_RED, 60}, {C_OFF, 100}, {C_RED, 60}, {C_OFF, 100}, {C_RED, 60}, {C_OFF, 100}, {C_RED, 60}, {C_OFF, 100}, {C_RED, 60}};
static const LedStep SEQ_HOST_HUNGUP[] = {{C_YELLOW, 60}, {C_OFF, 100}, {C_YELLOW, 60}, {C_OFF, 100}, {C_YELLOW, 60}, {C_OFF, 100}, {C_YELLOW, 60}};
static const LedStep SEQ_DISC_OTHER[]  = {{C_MAGENTA, 60}, {C_OFF, 100}, {C_MAGENTA, 60}, {C_OFF, 100}, {C_MAGENTA, 60}, {C_OFF, 100}, {C_MAGENTA, 60}, {C_OFF, 100}, {C_MAGENTA, 60}, {C_OFF, 100}, {C_MAGENTA, 60}};

// ==== MOTOR (direct PWM0 driver: peripheral is only enabled while the motor runs) ====
static uint16_t pwmSeq[2] __attribute__((aligned(4)));   // must live in RAM

static void pwmStop() {
  if (pwmRunning) {
    NRF_PWM0->EVENTS_STOPPED = 0;
    NRF_PWM0->TASKS_STOP = 1;
    for (uint32_t i = 0; i < 20000 && !NRF_PWM0->EVENTS_STOPPED; i++) { }
    NRF_PWM0->ENABLE = 0;
    NRF_PWM0->PSEL.OUT[0] = 0xFFFFFFFFUL;  // disconnect pin from PWM
    pwmRunning = false;
    pwmDuty = 0;
  }
  nrf_gpio_pin_clear(motorGpio);
  nrf_gpio_cfg_output(motorGpio);
}

static void pwmSet(uint8_t duty) {         // 1..255
  if (!pwmRunning) {
    NRF_PWM0->PSEL.OUT[0] = motorGpio;
    NRF_PWM0->PSEL.OUT[1] = 0xFFFFFFFFUL;
    NRF_PWM0->PSEL.OUT[2] = 0xFFFFFFFFUL;
    NRF_PWM0->PSEL.OUT[3] = 0xFFFFFFFFUL;
    NRF_PWM0->MODE        = 0;             // up counter
    NRF_PWM0->PRESCALER   = 6;             // 16 MHz / 64 = 250 kHz
    NRF_PWM0->COUNTERTOP  = 255;           // 250 kHz / 256 = ~977 Hz
    NRF_PWM0->LOOP        = 0;
    NRF_PWM0->DECODER     = 0;             // common load, refresh count
    NRF_PWM0->SEQ[0].PTR  = (uint32_t)pwmSeq;
    NRF_PWM0->SEQ[0].CNT  = 1;
    NRF_PWM0->SEQ[0].REFRESH  = 0;
    NRF_PWM0->SEQ[0].ENDDELAY = 0;
    NRF_PWM0->ENABLE      = 1;
    pwmRunning = true;
    pwmDuty = 0;
  }
  if (duty != pwmDuty) {
    pwmSeq[0] = 0x8000 | duty;             // bit15 = polarity: pulse high for 'duty' counts
    NRF_PWM0->EVENTS_SEQSTARTED[0] = 0;
    NRF_PWM0->TASKS_SEQSTART[0] = 1;
    pwmDuty = duty;
  }
}

static void motorSet(float value) {        // value 0..1 as sent by the host
  float d = value * MOTOR_SCALE * 255.0f + 0.5f;
  int duty = d > 255.0f ? 255 : (int)d;
  xSemaphoreTake(motorMx, portMAX_DELAY);
  if (duty <= 0) pwmStop(); else pwmSet((uint8_t)duty);
  xSemaphoreGive(motorMx);
}

static void motorTimeoutCb(TimerHandle_t) { motorSet(0.0f); }

// ==== BATTERY (VDDH/5 on the SAADC, no external wiring) ====
static bool waitEvent(volatile uint32_t* ev) {
  for (uint32_t i = 0; i < 200000; i++) if (*ev) return true;
  return false;
}

// Returns VDDH in volts, or <0 on failure. With USB unplugged VDDH is the battery;
// with USB plugged it shows the USB-side rail (typ. 4.5-5 V), not the cell.
static float readVddh() {
  static int16_t sample;
  NRF_SAADC->ENABLE = 1;
  NRF_SAADC->RESOLUTION = 2;               // 12 bit
  NRF_SAADC->OVERSAMPLE = 0;
  NRF_SAADC->CH[0].PSELP = SAADC_CH_PSELP_PSELP_VDDHDIV5;
  NRF_SAADC->CH[0].PSELN = 0;
  NRF_SAADC->CH[0].CONFIG = (SAADC_CH_CONFIG_TACQ_40us << SAADC_CH_CONFIG_TACQ_Pos);  // gain 1/6, int. 0.6 V ref, single-ended
  NRF_SAADC->RESULT.PTR = (uint32_t)&sample;
  NRF_SAADC->RESULT.MAXCNT = 1;

  NRF_SAADC->EVENTS_CALIBRATEDONE = 0;
  NRF_SAADC->TASKS_CALIBRATEOFFSET = 1;
  bool ok = waitEvent(&NRF_SAADC->EVENTS_CALIBRATEDONE);

  long acc = 0;
  const int N = 8;
  for (int i = 0; ok && i < N; i++) {
    sample = 0;
    NRF_SAADC->EVENTS_STARTED = 0;
    NRF_SAADC->EVENTS_END = 0;
    NRF_SAADC->EVENTS_STOPPED = 0;
    NRF_SAADC->TASKS_START = 1;
    ok = waitEvent(&NRF_SAADC->EVENTS_STARTED);
    if (!ok) break;
    NRF_SAADC->TASKS_SAMPLE = 1;
    ok = waitEvent(&NRF_SAADC->EVENTS_END);
    NRF_SAADC->TASKS_STOP = 1;
    waitEvent(&NRF_SAADC->EVENTS_STOPPED);
    acc += (sample > 0 ? sample : 0);
  }
  NRF_SAADC->ENABLE = 0;
  if (!ok) return -1.0f;
  // single-ended: full scale = 2^(12-1) = 2048 counts = 3.6 V at the input; VDDH = input * 5
  return ((float)acc / N) * 3.6f * 5.0f / 2048.0f;
}

static uint8_t batteryColor() {
  float v = readVddh();
  if (v < 0)             return C_MAGENTA;
  if (v > BAT_USB_V)     return C_WHITE;
  if (v >= BAT_GREEN_V)  return C_GREEN;
  if (v >= BAT_YELLOW_V) return C_YELLOW;
  return C_RED;
}

// ==== LED TASK ====
// Sleeps until a pattern is requested (ledPlay). While connected it also wakes every
// BAT_BLINK_PERIOD_MS for one short blink in the battery color (skipped while the motor
// runs, because the cell sags under load and would read low). A new pattern requested
// while one is playing interrupts it and starts over.
static TaskHandle_t ledTaskHandle = NULL;
static const LedStep* volatile ledSeq = nullptr;
static volatile uint8_t ledLen = 0;

static void ledTask(void*) {
  for (;;) {
    bool linked = (connHandle != BLE_CONN_HANDLE_INVALID);
    TickType_t wait = linked ? pdMS_TO_TICKS(BAT_BLINK_PERIOD_MS) : portMAX_DELAY;
    if (ulTaskNotifyTake(pdTRUE, wait) == 0) {          // timed out: periodic battery blink
      if (connHandle != BLE_CONN_HANDLE_INVALID && !pwmRunning) {
        setLed(batteryColor());
        vTaskDelay(pdMS_TO_TICKS(40));
        setLed(C_OFF);
      }
      continue;
    }
    bool again;
    do {
      again = false;
      const LedStep* seq = ledSeq;
      uint8_t len = ledLen;
      for (uint8_t i = 0; i < len; i++) {
        setLed(seq[i].color);
        if (ulTaskNotifyTake(pdTRUE, pdMS_TO_TICKS(seq[i].ms)) > 0) { again = true; break; }  // new pattern
      }
      setLed(C_OFF);
    } while (again);
  }
}

static void ledPlay(const LedStep* seq, uint8_t len) {
  ledSeq = seq;
  ledLen = len;
  if (ledTaskHandle) xTaskNotifyGive(ledTaskHandle);
}
#define LED_PLAY(s) ledPlay(s, sizeof(s) / sizeof(s[0]))

// Boot: 3 white blinks (sign of life), pause, then the battery color for 0.4 s.
static LedStep bootSeq[7];
static void playBoot(uint8_t batColor) {
  const LedStep s[7] = {{C_WHITE, 80}, {C_OFF, 120}, {C_WHITE, 80}, {C_OFF, 120}, {C_WHITE, 80}, {C_OFF, 250}, {batColor, 400}};
  memcpy(bootSeq, s, sizeof(s));
  ledPlay(bootSeq, 7);
}

// ==== DEEP SLEEP ====
#if IDLE_OFF_MINUTES > 0
static void systemOff() {
  if (ledTaskHandle) vTaskSuspend(ledTaskHandle);
  motorSet(0.0f);
  Bluefruit.Advertising.stop();

  // Goodbye: 2 slow yellow blinks so you can tell it went to sleep on purpose
  for (int i = 0; i < 2; i++) {
    setLed(C_YELLOW); delay(300);
    setLed(C_OFF);    delay(300);
  }

  // System OFF, no wake source configured, no RAM retention: ~1 uA at the chip.
  // GPIOs keep their state (motor LOW, LED off). Only reset pin / power cycle brings it back.
  sd_power_system_off();
  while (1) { __WFE(); }                   // only reached if a debugger blocks System OFF
}

static void idleCheckCb(TimerHandle_t) {   // cheap poll, instead of resetting a timer per write
  if ((uint32_t)(millis() - lastActivity) >= (uint32_t)IDLE_OFF_MINUTES * 60000UL) systemOff();
}
#endif

// ==== BLE callbacks ====
static void wdogCb(TimerHandle_t) {
  LED_PLAY(SEQ_WATCHDOG);
  if (connHandle != BLE_CONN_HANDLE_INVALID) Bluefruit.disconnect(connHandle);
}

static void onWrite(uint16_t, BLECharacteristic*, uint8_t* data, uint16_t len) {
  if (len == 0) return;
  char buf[24];
  if (len > sizeof(buf) - 1) len = sizeof(buf) - 1;
  memcpy(buf, data, len);
  buf[len] = 0;

  wdogTimer.reset();                       // any write, including ping, proves host is alive
  markActivity();                          // ...and counts as activity for the idle-sleep check

  if (strcmp(buf, "ping") == 0) return;

  float v = strtof(buf, nullptr);
  if (v < 0) return;
  if (v > 1.0f) v = 1.0f;
  motorSet(v);
  if (v > 0) motorTimer.reset(); else motorTimer.stop();
}

static void connectCb(uint16_t handle) {
  connHandle = handle;
  markActivity();
  wdogTimer.reset();
  LED_PLAY(SEQ_CONNECTED);                 // also makes the LED task start its 10 s battery cycle
}

static void disconnectCb(uint16_t, uint8_t reason) {
  connHandle = BLE_CONN_HANDLE_INVALID;
  wdogTimer.stop();
  motorTimer.stop();
  motorSet(0.0f);                          // never leave the motor running
  markActivity();
#if DISCONNECT_BLINK
  // Link-drop code. Our own watchdog drop already shows its long red blink (reason 0x16).
  if (reason == BLE_HCI_CONNECTION_TIMEOUT)                     LED_PLAY(SEQ_LINK_LOST);   // 0x08: radio link lost
  else if (reason == BLE_HCI_REMOTE_USER_TERMINATED_CONNECTION) LED_PLAY(SEQ_HOST_HUNGUP); // 0x13: host closed it
  else if (reason != BLE_HCI_LOCAL_HOST_TERMINATED_CONNECTION)  LED_PLAY(SEQ_DISC_OTHER);  // anything else
#endif
  // Advertising restarts automatically (restartOnDisconnect); no blinking while inactive
}

// ==== SETUP ====
void setup() {
  for (int i = 0; i < 3; i++) {            // LED off first, then drive it
    nrf_gpio_pin_write(LED_GPIOS[i], !LED_ON[i]);
    nrf_gpio_cfg_output(LED_GPIOS[i]);
  }
#if LED_SELFTEST
  { const uint8_t order[] = {C_RED, C_GREEN, C_BLUE, C_WHITE};
    for (uint8_t c : order) { setLed(c); delay(400); setLed(C_OFF); delay(200); } }
#endif

  motorGpio = g_ADigitalPinMap[MOTOR_PIN]; // Arduino pin -> raw nRF GPIO
  nrf_gpio_pin_clear(motorGpio);
  nrf_gpio_cfg_output(motorGpio);
  motorMx = xSemaphoreCreateMutex();

  uint8_t batColor = batteryColor();       // measured before the boot buzz loads the cell

  xTaskCreate(ledTask, "led", 256, NULL, 2, &ledTaskHandle);   // 256 words = 1 KB stack

  motorTimer.begin(DURATION_LIMIT, motorTimeoutCb, NULL, false);
  wdogTimer.begin(WATCHDOG_LIMIT, wdogCb, NULL, false);
  bootBuzzTimer.begin(BOOT_BUZZ_MS, motorTimeoutCb, NULL, false);   // reuses "motor off" callback
#if IDLE_OFF_MINUTES > 0
  offTimer.begin(IDLE_POLL_MS, idleCheckCb, NULL, true);
#endif

  Bluefruit.autoConnLed(false);            // otherwise the core blinks its own LED
  Bluefruit.begin(1, 0);                   // 1 peripheral link, no central
  Bluefruit.setTxPower(TX_POWER_DBM);
  Bluefruit.setName(DEVICE_NAME);
#if USE_DCDC
  sd_power_dcdc_mode_set(NRF_POWER_DCDC_ENABLE);
#endif

  Bluefruit.Periph.setConnectCallback(connectCb);
  Bluefruit.Periph.setDisconnectCallback(disconnectCb);
  Bluefruit.Periph.setConnInterval(CONN_INTERVAL_MIN, CONN_INTERVAL_MAX);
  Bluefruit.Periph.setConnSlaveLatency(SLAVE_LATENCY);
  Bluefruit.Periph.setConnSupervisionTimeout(SUPERVISION_TIMEOUT);

  svc.begin();
  chr.setProperties(CHR_PROPS_READ | CHR_PROPS_WRITE | CHR_PROPS_WRITE_WO_RESP | CHR_PROPS_NOTIFY);
  chr.setPermission(SECMODE_OPEN, SECMODE_OPEN);
  chr.setMaxLen(20);
  chr.setWriteCallback(onWrite);
  chr.begin();

  Bluefruit.Advertising.addFlags(BLE_GAP_ADV_FLAGS_LE_ONLY_GENERAL_DISC_MODE);
  Bluefruit.Advertising.addService(svc);
  Bluefruit.Advertising.addName();
  Bluefruit.Advertising.restartOnDisconnect(true);
  Bluefruit.Advertising.setInterval(ADV_FAST_INTERVAL, ADV_SLOW_INTERVAL);
  Bluefruit.Advertising.setFastTimeout(ADV_FAST_TIMEOUT_S);
  Bluefruit.Advertising.start(0);          // 0 = advertise forever (fast, then slow)

  playBoot(batColor);                      // sign of life: 3 white blinks + battery color...
  motorSet(BOOT_BUZZ_DUTY);                // ...and a short buzz
  bootBuzzTimer.reset();
  markActivity();
#if IDLE_OFF_MINUTES > 0
  offTimer.reset();                        // starts the idle poll
#endif

  suspendLoop();                           // nothing to poll: let the idle task sleep the CPU
}

void loop() {}
