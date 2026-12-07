// TouchyTails - nRF52840 Super Mini (nice!nano compatible)
// Framework: Arduino, Adafruit nRF52 core, Bluefruit52Lib, SoftDevice S140
//
// Event-driven firmware. loop() is suspended; BLE callbacks handle input.
// LED patterns run in a separate FreeRTOS task.

#include <Arduino.h>
#include <bluefruit.h>
#include <nrf_gpio.h>
#include <string.h>
#include <stdlib.h>
#include <stdio.h>
#include <Adafruit_LittleFS.h>
#include <InternalFileSystem.h>

using namespace Adafruit_LittleFS_Namespace;

// ============================================================================
// CONFIGURATION
// ============================================================================

// ---- BLE ----
#define DEVICE_NAME             "TouchyTails"
#define SERVICE_UUID16          0xAB00
#define CHAR_UUID16             0xAB01
#define CONFIG_CHAR_UUID16       0xAB02

#define DEFAULT_TX_POWER_DBM    0
#define MIN_TX_POWER_DBM       -8
#define MAX_TX_POWER_DBM        8

#define CONN_INTERVAL_MIN       16      // 20 ms
#define CONN_INTERVAL_MAX       32      // 40 ms
#define SLAVE_LATENCY           0
#define SUPERVISION_TIMEOUT     400     // 4 seconds

#define ADV_FAST_INTERVAL       160     // 100 ms
#define ADV_SLOW_INTERVAL       1600    // 1 second
#define ADV_FAST_TIMEOUT_S      30

// ---- Motor ----
#define MOTOR_PIN               3
#define DURATION_LIMIT          500     // Stop motor if no new value arrives
#define WATCHDOG_LIMIT          6000    // Disconnect if host is silent for 6 seconds
#define DEFAULT_MOTOR_SCALE    0.50f   // Used when no valid saved setting exists
#define BOOT_BUZZ_MS            500
#define BOOT_BUZZ_DUTY          1.0f

// ---- Power ----
#define USE_DCDC                1

// Select the idle power strategy:
//   POWER_MODE_SYSTEM_OFF   = original behavior: enter System OFF after inactivity.
//   POWER_MODE_PERIODIC_ADV = stay in System ON sleep and periodically advertise.
#define POWER_MODE_SYSTEM_OFF   0
#define POWER_MODE_PERIODIC_ADV 1
#define POWER_MODE              POWER_MODE_PERIODIC_ADV

// Periodic advertising: one 15-second discovery window every 10 minutes.
#define ADV_WINDOW_MS           15000UL
#define ADV_SLEEP_MS            585000UL  // 9m45s sleep + 15s advertising = 10m cycle

// Original System OFF strategy (used only when POWER_MODE_SYSTEM_OFF is selected).
#define IDLE_OFF_MINUTES        10
#define IDLE_POLL_MS            30000

// Battery-divider control:
// 1 = drive P0.14 LOW only while sampling, then release to high impedance.
//     Never drive P0.14 HIGH.
// 0 = leave P0.14 LOW continuously (conservative fallback).
#define BAT_DIVIDER_HIGH_Z_AFTER_READ 1

#if (POWER_MODE != POWER_MODE_SYSTEM_OFF) && (POWER_MODE != POWER_MODE_PERIODIC_ADV)
#error "Invalid POWER_MODE selection"
#endif

// ---- RGBW LEDs ----
// Board-specific pinout. All four channels are active LOW.
#define LED_R_GPIO              NRF_GPIO_PIN_MAP(0, 26)
#define LED_G_GPIO              NRF_GPIO_PIN_MAP(0, 30)
#define LED_B_GPIO              NRF_GPIO_PIN_MAP(0, 6)
#define LED_W_GPIO              NRF_GPIO_PIN_MAP(0, 13)

#define LED_R_ON_LEVEL          0
#define LED_G_ON_LEVEL          0
#define LED_B_ON_LEVEL          0
#define LED_W_ON_LEVEL          0

#define LED_SELFTEST            0
#define DISCONNECT_BLINK        1

// ---- Battery indicator ----
#define BAT_BLINK_PERIOD_MS     10000
#define BAT_GREEN_V             3.80f
#define BAT_YELLOW_V            3.60f

#define BAT_ENABLE_GPIO         NRF_GPIO_PIN_MAP(0, 14)
#define BAT_ADC_PIN             A7
#define BAT_DIVIDER_RATIO       3.04f

// ============================================================================
// BLE OBJECTS
// ============================================================================

BLEService svc(SERVICE_UUID16);
BLECharacteristic chr(CHAR_UUID16);       // Legacy motor/control characteristic (AB01)
BLECharacteristic configChr(CONFIG_CHAR_UUID16); // Optional management characteristic (AB02)

// ============================================================================
// STATE
// ============================================================================

static SoftwareTimer motorTimer;
static SoftwareTimer wdogTimer;
static SoftwareTimer offTimer;
static SoftwareTimer bootBuzzTimer;

// Used only by POWER_MODE_PERIODIC_ADV.
static SoftwareTimer advWindowTimer;
static SoftwareTimer advSleepTimer;
static volatile bool advertisingWindowActive = false;

static SemaphoreHandle_t motorMx;

static volatile uint16_t connHandle = BLE_CONN_HANDLE_INVALID;
static volatile uint32_t lastActivity = 0;

static uint32_t motorGpio = 0;
static bool pwmRunning = false;
static uint8_t pwmDuty = 0;

// Runtime motor strength, loaded from internal flash at boot.
static float motorScale = DEFAULT_MOTOR_SCALE;
static int8_t txPowerDbm = DEFAULT_TX_POWER_DBM;
static bool configFSReady = false;

static inline void markActivity() {
  lastActivity = millis();
}

// ============================================================================
// LED CONTROL
// ============================================================================

enum : uint8_t {
  C_OFF       = 0,
  C_RED       = 1,
  C_GREEN     = 2,
  C_YELLOW    = 3,
  C_BLUE      = 4,
  C_MAGENTA   = 5,
  C_CYAN      = 6,
  C_RGB_WHITE = 7,
  C_WHITE     = 8
};

struct LedStep {
  uint8_t color;
  uint16_t ms;
};

static const uint32_t LED_GPIOS[4] = {
  LED_R_GPIO, LED_G_GPIO, LED_B_GPIO, LED_W_GPIO
};

static const uint8_t LED_ON[4] = {
  LED_R_ON_LEVEL, LED_G_ON_LEVEL, LED_B_ON_LEVEL, LED_W_ON_LEVEL
};

static void setLed(uint8_t color) {
  for (uint8_t i = 0; i < 4; i++) {
    const bool on = (color >> i) & 1;
    nrf_gpio_pin_write(LED_GPIOS[i], on ? LED_ON[i] : !LED_ON[i]);
  }
}

// LED sequences
static const LedStep SEQ_CONNECTED[] = {
  {C_CYAN, 40}, {C_OFF, 120}, {C_CYAN, 40}
};

static const LedStep SEQ_WATCHDOG[] = {
  {C_RED, 400}
};

static const LedStep SEQ_LINK_LOST[] = {
  {C_RED, 60}, {C_OFF, 100},
  {C_RED, 60}, {C_OFF, 100},
  {C_RED, 60}, {C_OFF, 100},
  {C_RED, 60}, {C_OFF, 100},
  {C_RED, 60}
};

static const LedStep SEQ_HOST_HUNGUP[] = {
  {C_YELLOW, 60}, {C_OFF, 100},
  {C_YELLOW, 60}, {C_OFF, 100},
  {C_YELLOW, 60}, {C_OFF, 100},
  {C_YELLOW, 60}
};

static const LedStep SEQ_DISC_OTHER[] = {
  {C_MAGENTA, 60}, {C_OFF, 100},
  {C_MAGENTA, 60}, {C_OFF, 100},
  {C_MAGENTA, 60}, {C_OFF, 100},
  {C_MAGENTA, 60}, {C_OFF, 100},
  {C_MAGENTA, 60}, {C_OFF, 100},
  {C_MAGENTA, 60}
};

static bool isValidTxPower(long dbm) {
  switch (dbm) {
    case -40:
    case -20:
    case -16:
    case -12:
    case -8:
    case -4:
    case 0:
    case 3:
    case 4:
    case 5:
    case 6:
    case 7:
    case 8:
      return true;

    default:
      return false;
  }
}

static void applyTxPower() {
  // Set advertising transmit power.
  Bluefruit.setTxPower(txPowerDbm);

  // Also update the active BLE connection.
  if (connHandle != BLE_CONN_HANDLE_INVALID) {
    sd_ble_gap_tx_power_set(
      BLE_GAP_TX_POWER_ROLE_CONN,
      connHandle,
      txPowerDbm
    );
  }
}

// ============================================================================
// MOTOR PWM
// ============================================================================

// PWM sequence must be stored in RAM and aligned.
static uint16_t pwmSeq[2] __attribute__((aligned(4)));

static void pwmStop() {
  if (pwmRunning) {
    NRF_PWM0->EVENTS_STOPPED = 0;
    NRF_PWM0->TASKS_STOP = 1;

    for (uint32_t i = 0; i < 20000 && !NRF_PWM0->EVENTS_STOPPED; i++) {
    }

    NRF_PWM0->ENABLE = 0;
    NRF_PWM0->PSEL.OUT[0] = 0xFFFFFFFFUL;

    pwmRunning = false;
    pwmDuty = 0;
  }

  nrf_gpio_pin_clear(motorGpio);
  nrf_gpio_cfg_output(motorGpio);
}

static void pwmSet(uint8_t duty) {
  if (!pwmRunning) {
    NRF_PWM0->PSEL.OUT[0] = motorGpio;
    NRF_PWM0->PSEL.OUT[1] = 0xFFFFFFFFUL;
    NRF_PWM0->PSEL.OUT[2] = 0xFFFFFFFFUL;
    NRF_PWM0->PSEL.OUT[3] = 0xFFFFFFFFUL;

    NRF_PWM0->MODE = 0;
    NRF_PWM0->PRESCALER = 6;          // 16 MHz / 64 = 250 kHz
    NRF_PWM0->COUNTERTOP = 255;       // Approximately 977 Hz
    NRF_PWM0->LOOP = 0;
    NRF_PWM0->DECODER = 0;

    NRF_PWM0->SEQ[0].PTR = (uint32_t)pwmSeq;
    NRF_PWM0->SEQ[0].CNT = 1;
    NRF_PWM0->SEQ[0].REFRESH = 0;
    NRF_PWM0->SEQ[0].ENDDELAY = 0;

    NRF_PWM0->ENABLE = 1;

    pwmRunning = true;
    pwmDuty = 0;
  }

  if (duty != pwmDuty) {
    pwmSeq[0] = 0x8000 | duty;
    NRF_PWM0->EVENTS_SEQSTARTED[0] = 0;
    NRF_PWM0->TASKS_SEQSTART[0] = 1;
    pwmDuty = duty;
  }
}

static void motorSet(float value) {
  const float scaled = value * motorScale * 255.0f + 0.5f;
  const int duty = scaled > 255.0f ? 255 : (int)scaled;

  xSemaphoreTake(motorMx, portMAX_DELAY);

  if (duty <= 0) {
    pwmStop();
  } else {
    pwmSet((uint8_t)duty);
  }

  xSemaphoreGive(motorMx);
}

static void motorTimeoutCb(TimerHandle_t) {
  motorSet(0.0f);
}

// ============================================================================
// BATTERY
// ============================================================================

static void batteryDividerEnable() {
  // P0.14 LOW enables the battery measurement path.
  nrf_gpio_cfg_output(BAT_ENABLE_GPIO);
  nrf_gpio_pin_clear(BAT_ENABLE_GPIO);
  delay(2);
}

static void batteryDividerDisable() {
#if BAT_DIVIDER_HIGH_Z_AFTER_READ
  // Release P0.14 to high impedance. Do NOT drive it HIGH.
  nrf_gpio_cfg_input(BAT_ENABLE_GPIO, NRF_GPIO_PIN_NOPULL);
#endif
}

static float readBatteryVoltage() {
  batteryDividerEnable();
  analogReadResolution(12);

  // Discard first conversion.
  analogRead(BAT_ADC_PIN);
  delay(2);

  uint32_t accumulator = 0;

  for (uint8_t i = 0; i < 16; i++) {
    accumulator += analogRead(BAT_ADC_PIN);
    delay(2);
  }

  const float average = accumulator / 16.0f;
  float voltage = -1.0f;

  if (average >= 100.0f && average <= 4095.0f) {
    const float adcVoltage = average * 3.6f / 4095.0f;
    voltage = adcVoltage * BAT_DIVIDER_RATIO;
  }

  // Leave P0.14 high-impedance between measurements when enabled.
  batteryDividerDisable();
  return voltage;
}

static uint8_t batteryColor() {
  const float voltage = readBatteryVoltage();

  if (voltage < 0.0f)          return C_MAGENTA;
  if (voltage >= BAT_GREEN_V)  return C_GREEN;
  if (voltage >= BAT_YELLOW_V) return C_YELLOW;

  return C_RED;
}


// ============================================================================
// PERSISTENT CONFIGURATION
// ============================================================================

#define CONFIG_FILE_PATH "/touchytails.cfg"
#define CONFIG_VERSION   2

static void resetConfiguration() {
  motorScale = DEFAULT_MOTOR_SCALE;
  txPowerDbm = DEFAULT_TX_POWER_DBM;
}

static bool loadConfiguration() {
  resetConfiguration();

  if (!configFSReady || !InternalFS.exists(CONFIG_FILE_PATH)) {
    return false;
  }

  File file(InternalFS);

  if (!file.open(CONFIG_FILE_PATH, FILE_O_READ)) {
    return false;
  }

  char buffer[32] = {0};
  const int count = file.read(buffer, sizeof(buffer) - 1);
  file.close();

  if (count <= 0) return false;

  buffer[count] = '\0';

  char* end = nullptr;
  const long version = strtol(buffer, &end, 10);

  if (end == buffer || *end != ',') {
    resetConfiguration();
    return false;
  }

  char* motorText = end + 1;
  const long motorPercent = strtol(motorText, &end, 10);

  if (end == motorText ||
      motorPercent < 0 || motorPercent > 100) {
    resetConfiguration();
    return false;
  }

  long power = DEFAULT_TX_POWER_DBM;

  if (version == 1) {
    // Legacy format: 1,motorPercent
    if (*end != '\0' && *end != '\n' && *end != '\r') {
      resetConfiguration();
      return false;
    }
  }
  else if (version == CONFIG_VERSION) {
    if (*end != ',') {
      resetConfiguration();
      return false;
    }

    char* powerText = end + 1;
    power = strtol(powerText, &end, 10);

    if (end == powerText ||
        (*end != '\0' && *end != '\n' && *end != '\r') ||
        !isValidTxPower(power)) {
      resetConfiguration();
      return false;
    }
  }
  else {
    resetConfiguration();
    return false;
  }

  motorScale = (float)motorPercent / 100.0f;
  txPowerDbm = (int8_t)power;

  return true;
}

static bool saveConfiguration(float scale, int8_t power) {
  if (!configFSReady) return false;

  const int percent = (int)(scale * 100.0f + 0.5f);

  char buffer[32];

  const int len = snprintf(
    buffer,
    sizeof(buffer),
    "%d,%d,%d",
    CONFIG_VERSION,
    percent,
    power
  );

  if (len <= 0 || len >= (int)sizeof(buffer)) {
    return false;
  }

  // LittleFS FILE_O_WRITE appends to an existing file.
  if (InternalFS.exists(CONFIG_FILE_PATH)) {
    if (!InternalFS.remove(CONFIG_FILE_PATH)) return false;
  }

  File file(InternalFS);

  if (!file.open(CONFIG_FILE_PATH, FILE_O_WRITE)) {
    return false;
  }

  const size_t written = file.write(
    (const uint8_t*)buffer,
    (size_t)len
  );

  file.close();

  return written == (size_t)len;
}

// ============================================================================
// AB02 MANAGEMENT PROTOCOL
// ============================================================================

// Capability bits reported in the final field of the information message.
static const uint8_t CAP_BATTERY = 0x01;
static const uint8_t CAP_PERSISTENT_CONFIG = 0x02;
static const uint8_t CAP_RUNTIME_MOTOR_SCALE = 0x04;
static const uint8_t CAP_RUNTIME_TX_POWER = 0x08;

// Approximate resting-voltage lookup for a typical single-cell LiPo.
// Battery percentage is an estimate; voltage is also reported so the host
// can display the measured value independently.
static uint8_t batteryPercentFromVoltage(float voltage) {
  if (voltage < 0.0f) return 255;

  static const float volts[] = {
    3.30f, 3.50f, 3.60f, 3.65f, 3.70f, 3.75f,
    3.80f, 3.85f, 3.90f, 4.00f, 4.10f, 4.20f
  };

  static const uint8_t percent[] = {
    0, 5, 10, 15, 20, 30,
    40, 50, 60, 75, 90, 100
  };

  float value = 0.0f;

  if (voltage <= volts[0]) {
    value = percent[0];
  }
  else if (voltage >= volts[11]) {
    value = percent[11];
  }
  else {
    for (uint8_t i = 1; i < 12; i++) {
      if (voltage <= volts[i]) {
        const float fraction =
          (voltage - volts[i - 1]) /
          (volts[i] - volts[i - 1]);

        value =
          percent[i - 1] +
          fraction * (percent[i] - percent[i - 1]);

        break;
      }
    }
  }

  // Calibration: the previously observed full-charge reading
  // was approximately 94%. Normalize that reading to 100%.
  value = value * (100.0f / 94.0f);

  if (value > 100.0f) value = 100.0f;
  if (value < 0.0f) value = 0.0f;

  return (uint8_t)(value + 0.5f);
}

static void sendTxPowerInfo() {
  char message[12];

  const int len = snprintf(
    message,
    sizeof(message),
    "P,%d",
    txPowerDbm
  );

  if (len > 0 && len < (int)sizeof(message)) {
    configChr.write(message, (uint16_t)len);
    configChr.notify(message, (uint16_t)len);
  }
}

static void sendConfigReply(const char* message) {
  configChr.write(message);
  configChr.notify(message);
}

static void sendDeviceInfo() {
  const float voltage = readBatteryVoltage();
  const uint16_t millivolts =
    voltage >= 0.0f ? (uint16_t)(voltage * 1000.0f + 0.5f) : 0;

  const uint8_t percent = batteryPercentFromVoltage(voltage);
  const uint8_t scalePercent =
    (uint8_t)(motorScale * 100.0f + 0.5f);

  const uint8_t capabilities =
    CAP_BATTERY |
    CAP_PERSISTENT_CONFIG |
    CAP_RUNTIME_MOTOR_SCALE |
    CAP_RUNTIME_TX_POWER;

  char message[21];
  const int len = snprintf(
    message,
    sizeof(message),
    "I,1,%u,%u,%u,%02X",
    percent,
    millivolts,
    scalePercent,
    capabilities
  );

  if (len > 0 && len <= 20) {
    configChr.write(message, (uint16_t)len);
    configChr.notify(message, (uint16_t)len);
  }
  sendTxPowerInfo();
}

static void onConfigWrite(
  uint16_t,
  BLECharacteristic*,
  uint8_t* data,
  uint16_t len
) {
  if (len == 0 || len > 20) return;

  char buffer[21];
  memcpy(buffer, data, len);
  buffer[len] = '\0';

  markActivity();

  // Q = request fresh battery/configuration information.
  if (strcmp(buffer, "Q") == 0) {
    sendDeviceInfo();
    return;
  }

  // S,<percent> = set motor strength, 0..100%.
  if (buffer[0] == 'S' && buffer[1] == ',') {
    char* end = nullptr;
    const long percent = strtol(buffer + 2, &end, 10);

    if (end == buffer + 2 || *end != '\0' ||
        percent < 0 || percent > 100) {
      sendConfigReply("A,S,ERR");
      return;
    }

    if (!configFSReady) {
      sendConfigReply("A,S,NOFS");
      return;
    }

    const float oldScale = motorScale;
    const float newScale = (float)percent / 100.0f;

    // Avoid unnecessary flash erases/writes.
    if (percent == (long)(oldScale * 100.0f + 0.5f)) {
      sendConfigReply("A,S,OK");
      sendDeviceInfo();
      return;
    }

    motorScale = newScale;

    if (!saveConfiguration(motorScale, txPowerDbm)) {
      motorScale = oldScale;
      sendConfigReply("A,S,ERR");
      return;
    }

    sendConfigReply("A,S,OK");
    sendDeviceInfo();
    return;
  }
  
  // T,<dBm> = set BLE transmit power.
  if (buffer[0] == 'T' && buffer[1] == ',') {
    char* end = nullptr;
    const long power = strtol(buffer + 2, &end, 10);

    if (end == buffer + 2 || *end != '\0' ||
        !isValidTxPower(power)) {
      sendConfigReply("A,T,ERR");
      return;
    }

    if (!configFSReady) {
      sendConfigReply("A,T,NOFS");
      return;
    }

    const int8_t oldPower = txPowerDbm;
    const int8_t newPower = (int8_t)power;

    if (newPower == oldPower) {
      sendConfigReply("A,T,OK");
      sendTxPowerInfo();
      return;
    }

    txPowerDbm = newPower;

    if (!saveConfiguration(motorScale, txPowerDbm)) {
      txPowerDbm = oldPower;
      sendConfigReply("A,T,ERR");
      return;
    }

    applyTxPower();

    sendConfigReply("A,T,OK");
    sendDeviceInfo();
    return;
  }

  sendConfigReply("A,ERR");
}

// ============================================================================
// LED TASK AND PATTERN QUEUE
// ============================================================================

struct LedPattern {
  const LedStep* seq;
  uint8_t len;
};

static TaskHandle_t ledTaskHandle = NULL;
static QueueHandle_t ledQueue = NULL;

static void ledTask(void*) {
  LedPattern active = {nullptr, 0};

  TickType_t nextBattery =
    xTaskGetTickCount() + pdMS_TO_TICKS(BAT_BLINK_PERIOD_MS);

  for (;;) {
    // Wait for a pattern or the next battery indication.
    if (active.seq == nullptr) {
#if POWER_MODE == POWER_MODE_PERIODIC_ADV
      // During the long interval with advertising stopped and no connection,
      // block indefinitely. The next advertising window wakes this task.
      const bool radioActive =
        advertisingWindowActive || (connHandle != BLE_CONN_HANDLE_INVALID);

      if (!radioActive) {
        xQueueReceive(ledQueue, &active, portMAX_DELAY);
        continue;
      }
#endif

      const TickType_t now = xTaskGetTickCount();

      const TickType_t wait =
        ((int32_t)(nextBattery - now) > 0) ? (nextBattery - now) : 0;

      if (xQueueReceive(ledQueue, &active, wait) == pdTRUE) {
        continue;
      }

      // Battery indication runs while advertising and while connected.
      if ((int32_t)(xTaskGetTickCount() - nextBattery) >= 0) {
        if (!pwmRunning) {
          setLed(batteryColor());
          vTaskDelay(pdMS_TO_TICKS(40));
          setLed(C_OFF);
        }

        nextBattery =
          xTaskGetTickCount() + pdMS_TO_TICKS(BAT_BLINK_PERIOD_MS);
      }

      continue;
    }

    // Play the current pattern. New requests interrupt it at step boundaries.
    bool interrupted = false;

    for (uint8_t i = 0; i < active.len; i++) {
      setLed(active.seq[i].color);

      LedPattern pending;

      if (xQueueReceive(
            ledQueue,
            &pending,
            pdMS_TO_TICKS(active.seq[i].ms)
          ) == pdTRUE) {
        active = pending;
        interrupted = true;
        break;
      }
    }

    if (!interrupted) {
      setLed(C_OFF);
      active = {nullptr, 0};
    }
  }
}

static void ledPlay(const LedStep* seq, uint8_t len) {
  if (!ledQueue) return;

  const LedPattern pattern = {seq, len};
  xQueueOverwrite(ledQueue, &pattern);
}

#define LED_PLAY(sequence) \
  ledPlay(sequence, sizeof(sequence) / sizeof(sequence[0]))

// Boot: three white blinks, pause, then battery color.
static LedStep bootSeq[7];

static void playBoot(uint8_t batColor) {
  const LedStep sequence[7] = {
    {C_WHITE, 80},
    {C_OFF, 120},
    {C_WHITE, 80},
    {C_OFF, 120},
    {C_WHITE, 80},
    {C_OFF, 250},
    {batColor, 400}
  };

  memcpy(bootSeq, sequence, sizeof(sequence));
  ledPlay(bootSeq, 7);
}

// ============================================================================
// DEEP SLEEP
// ============================================================================

#if (POWER_MODE == POWER_MODE_SYSTEM_OFF) && (IDLE_OFF_MINUTES > 0)

static void systemOff() {
  if (ledTaskHandle) {
    vTaskSuspend(ledTaskHandle);
  }

  motorSet(0.0f);
  Bluefruit.Advertising.stop();

  // Two slow yellow blinks before entering System OFF.
  for (uint8_t i = 0; i < 2; i++) {
    setLed(C_YELLOW);
    delay(300);

    setLed(C_OFF);
    delay(300);
  }

  // P0.14 has been released to high impedance by the battery-read routine
  // when BAT_DIVIDER_HIGH_Z_AFTER_READ is enabled.
  batteryDividerDisable();

  // No wake source configured. Reset button or power cycle revives the device.
  sd_power_system_off();

  while (1) {
    __WFE();
  }
}

static void idleCheckCb(TimerHandle_t) {
  const uint32_t idleTime = millis() - lastActivity;

  if (idleTime >= (uint32_t)IDLE_OFF_MINUTES * 60000UL) {
    systemOff();
  }
}

#endif

// ============================================================================
// PERIODIC ADVERTISING POWER MODE
// ============================================================================

#if POWER_MODE == POWER_MODE_PERIODIC_ADV

static void wakeLedTask() {
  if (!ledQueue) return;

  // Empty pattern is a harmless queue event that wakes the LED task.
  const LedPattern wake = {nullptr, 0};
  xQueueOverwrite(ledQueue, &wake);
}

static void startAdvertisingWindow() {
  if (connHandle != BLE_CONN_HANDLE_INVALID) return;

  advSleepTimer.stop();
  Bluefruit.Advertising.stop();

  advertisingWindowActive = true;
  Bluefruit.Advertising.start(0);
  advWindowTimer.reset();

  wakeLedTask();
}

static void advertisingWindowCb(TimerHandle_t) {
  if (connHandle != BLE_CONN_HANDLE_INVALID) return;

  Bluefruit.Advertising.stop();
  advertisingWindowActive = false;

  // Next window begins 9m45s after this 15-second window ends.
  advSleepTimer.reset();
  wakeLedTask();
}

static void advertisingSleepCb(TimerHandle_t) {
  startAdvertisingWindow();
}

#endif

// ============================================================================
// BLE CALLBACKS
// ============================================================================

static void wdogCb(TimerHandle_t) {
  LED_PLAY(SEQ_WATCHDOG);

  if (connHandle != BLE_CONN_HANDLE_INVALID) {
    Bluefruit.disconnect(connHandle);
  }
}

static void onWrite(
  uint16_t,
  BLECharacteristic*,
  uint8_t* data,
  uint16_t len
) {
  if (len == 0) return;

  char buffer[24];

  if (len > sizeof(buffer) - 1) {
    len = sizeof(buffer) - 1;
  }

  memcpy(buffer, data, len);
  buffer[len] = 0;

  // Any write, including ping, proves the host is alive.
  wdogTimer.reset();
  markActivity();

  if (strcmp(buffer, "ping") == 0) {
    return;
  }

  float value = strtof(buffer, nullptr);

  if (value < 0.0f) return;
  if (value > 1.0f) value = 1.0f;

  motorSet(value);

  if (value > 0.0f) {
    motorTimer.reset();
  } else {
    motorTimer.stop();
  }
}

static void connectCb(uint16_t handle) {
  connHandle = handle;
  applyTxPower();

#if POWER_MODE == POWER_MODE_PERIODIC_ADV
  advWindowTimer.stop();
  advSleepTimer.stop();
  advertisingWindowActive = false;
  wakeLedTask();
#endif

  markActivity();
  wdogTimer.reset();

  LED_PLAY(SEQ_CONNECTED);
}

static void disconnectCb(uint16_t, uint8_t reason) {
  connHandle = BLE_CONN_HANDLE_INVALID;

  wdogTimer.stop();
  motorTimer.stop();

  // Never leave the motor running after disconnect.
  motorSet(0.0f);
  markActivity();

#if POWER_MODE == POWER_MODE_PERIODIC_ADV
  // A disconnect opens a fresh 15-second discovery window immediately.
  startAdvertisingWindow();
#endif

#if DISCONNECT_BLINK
  if (reason == BLE_HCI_CONNECTION_TIMEOUT) {
    LED_PLAY(SEQ_LINK_LOST);
  } else if (reason == BLE_HCI_REMOTE_USER_TERMINATED_CONNECTION) {
    LED_PLAY(SEQ_HOST_HUNGUP);
  } else if (reason != BLE_HCI_LOCAL_HOST_TERMINATED_CONNECTION) {
    LED_PLAY(SEQ_DISC_OTHER);
  }
#endif

  // In periodic mode, startAdvertisingWindow() above handles restart.
  // In the original mode, Bluefruit restarts advertising automatically.
}

// ============================================================================
// SETUP
// ============================================================================

void setup() {
  // Initialize all four LED channels OFF.
  for (uint8_t i = 0; i < 4; i++) {
    nrf_gpio_pin_write(LED_GPIOS[i], !LED_ON[i]);
    nrf_gpio_cfg_output(LED_GPIOS[i]);
  }

#if LED_SELFTEST
  {
    const uint8_t order[] = {
      C_RED, C_GREEN, C_BLUE, C_WHITE, C_RGB_WHITE
    };

    for (uint8_t color : order) {
      setLed(color);
      delay(400);
      setLed(C_OFF);
      delay(200);
    }
  }
#endif

  // Initialize motor output.
  motorGpio = g_ADigitalPinMap[MOTOR_PIN];

  nrf_gpio_pin_clear(motorGpio);
  nrf_gpio_cfg_output(motorGpio);

  motorMx = xSemaphoreCreateMutex();

  // Mount internal LittleFS and load the persistent motor strength.
  configFSReady = InternalFS.begin();
  if (configFSReady) {
    loadConfiguration();
  } else {
    motorScale = DEFAULT_MOTOR_SCALE;
  }

  // Measure battery before the boot buzz loads the cell.
  nrf_gpio_cfg_output(BAT_ENABLE_GPIO);
  nrf_gpio_pin_clear(BAT_ENABLE_GPIO);

  const uint8_t batColor = batteryColor();

  // LED task and one-entry pattern queue.
  ledQueue = xQueueCreate(1, sizeof(LedPattern));

  xTaskCreate(
    ledTask,
    "led",
    256,
    NULL,
    2,
    &ledTaskHandle
  );

  // Software timers.
  motorTimer.begin(DURATION_LIMIT, motorTimeoutCb, NULL, false);
  wdogTimer.begin(WATCHDOG_LIMIT, wdogCb, NULL, false);
  bootBuzzTimer.begin(BOOT_BUZZ_MS, motorTimeoutCb, NULL, false);

#if (POWER_MODE == POWER_MODE_SYSTEM_OFF) && (IDLE_OFF_MINUTES > 0)
  offTimer.begin(IDLE_POLL_MS, idleCheckCb, NULL, true);
#elif POWER_MODE == POWER_MODE_PERIODIC_ADV
  advWindowTimer.begin(ADV_WINDOW_MS, advertisingWindowCb, NULL, false);
  advSleepTimer.begin(ADV_SLEEP_MS, advertisingSleepCb, NULL, false);
#endif

  // Initialize BLE.
  Bluefruit.autoConnLed(false);
  Bluefruit.begin(1, 0);

  applyTxPower();
  Bluefruit.setName(DEVICE_NAME);

#if USE_DCDC
  sd_power_dcdc_mode_set(NRF_POWER_DCDC_ENABLE);
#endif

  Bluefruit.Periph.setConnectCallback(connectCb);
  Bluefruit.Periph.setDisconnectCallback(disconnectCb);

  Bluefruit.Periph.setConnInterval(
    CONN_INTERVAL_MIN,
    CONN_INTERVAL_MAX
  );

  Bluefruit.Periph.setConnSlaveLatency(SLAVE_LATENCY);
  Bluefruit.Periph.setConnSupervisionTimeout(SUPERVISION_TIMEOUT);

  // GATT service and characteristic.
  svc.begin();

  chr.setProperties(
    CHR_PROPS_READ |
    CHR_PROPS_WRITE |
    CHR_PROPS_WRITE_WO_RESP |
    CHR_PROPS_NOTIFY
  );

  chr.setPermission(SECMODE_OPEN, SECMODE_OPEN);
  chr.setMaxLen(20);
  chr.setWriteCallback(onWrite);
  chr.begin();

  // Optional management channel. Older hosts ignore it; newer hosts discover
  // it opportunistically. Keep notifications <=20 bytes for the default MTU.
  configChr.setProperties(
    CHR_PROPS_READ |
    CHR_PROPS_WRITE |
    CHR_PROPS_NOTIFY
  );
  configChr.setPermission(SECMODE_OPEN, SECMODE_OPEN);
  configChr.setMaxLen(20);
  configChr.setWriteCallback(onConfigWrite);
  configChr.begin();
  char initialInfo[21];
  const uint8_t initialScale =
    (uint8_t)(motorScale * 100.0f + 0.5f);
  snprintf(
    initialInfo,
    sizeof(initialInfo),
    "I,1,255,0,%u,0F",
    initialScale
  );

  configChr.write(initialInfo);

  // Initial transmit power information.
  char initialPower[12];

  snprintf(
    initialPower,
    sizeof(initialPower),
    "P,%d",
    txPowerDbm
  );

  configChr.write(initialPower);

  // Advertising.
  Bluefruit.Advertising.addFlags(
    BLE_GAP_ADV_FLAGS_LE_ONLY_GENERAL_DISC_MODE
  );

  Bluefruit.Advertising.addService(svc);
  Bluefruit.Advertising.addName();
#if POWER_MODE == POWER_MODE_PERIODIC_ADV
  Bluefruit.Advertising.restartOnDisconnect(false);
#else
  Bluefruit.Advertising.restartOnDisconnect(true);
#endif

  Bluefruit.Advertising.setInterval(
    ADV_FAST_INTERVAL,
    ADV_SLOW_INTERVAL
  );

  Bluefruit.Advertising.setFastTimeout(ADV_FAST_TIMEOUT_S);

#if POWER_MODE == POWER_MODE_PERIODIC_ADV
  // First discovery window starts immediately.
  startAdvertisingWindow();
#else
  Bluefruit.Advertising.start(0);
#endif

  // Boot indication and short motor buzz.
  playBoot(batColor);

  motorSet(BOOT_BUZZ_DUTY);
  bootBuzzTimer.reset();

  markActivity();

#if (POWER_MODE == POWER_MODE_SYSTEM_OFF) && (IDLE_OFF_MINUTES > 0)
  offTimer.reset();
#endif

  // Nothing to poll. Let the idle task sleep the CPU.
  suspendLoop();
}

void loop() {
}