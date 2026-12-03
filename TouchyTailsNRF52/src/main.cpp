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

// ============================================================================
// CONFIGURATION
// ============================================================================

// ---- BLE ----
#define DEVICE_NAME             "TouchyTails"
#define SERVICE_UUID16          0xAB00
#define CHAR_UUID16             0xAB01

#define TX_POWER_DBM            0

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
#define MOTOR_SCALE             0.5f    // Host value 1.0 = 50% duty
#define BOOT_BUZZ_MS            500
#define BOOT_BUZZ_DUTY          1.0f

// ---- Power ----
#define USE_DCDC                1

// Enter System OFF after this many minutes without BLE activity.
// Set to 0 to disable.
#define IDLE_OFF_MINUTES        10
#define IDLE_POLL_MS            30000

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
BLECharacteristic chr(CHAR_UUID16);

// ============================================================================
// STATE
// ============================================================================

static SoftwareTimer motorTimer;
static SoftwareTimer wdogTimer;
static SoftwareTimer offTimer;
static SoftwareTimer bootBuzzTimer;

static SemaphoreHandle_t motorMx;

static volatile uint16_t connHandle = BLE_CONN_HANDLE_INVALID;
static volatile uint32_t lastActivity = 0;

static uint32_t motorGpio = 0;
static bool pwmRunning = false;
static uint8_t pwmDuty = 0;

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
  const float scaled = value * MOTOR_SCALE * 255.0f + 0.5f;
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

static float readBatteryVoltage() {
  // Enable the onboard battery voltage divider.
  nrf_gpio_cfg_output(BAT_ENABLE_GPIO);
  nrf_gpio_pin_clear(BAT_ENABLE_GPIO);
  delay(2);

  analogReadResolution(12);

  // Discard the first conversion after enabling the divider.
  analogRead(BAT_ADC_PIN);
  delay(2);

  uint32_t accumulator = 0;

  for (uint8_t i = 0; i < 16; i++) {
    accumulator += analogRead(BAT_ADC_PIN);
    delay(2);
  }

  const float average = accumulator / 16.0f;

  // Reject implausible ADC readings.
  if (average < 100.0f || average > 4095.0f) {
    return -1.0f;
  }

  // 12-bit ADC with nominal 3.6 V full-scale input.
  const float adcVoltage = average * 3.6f / 4095.0f;

  return adcVoltage * BAT_DIVIDER_RATIO;
}

static uint8_t batteryColor() {
  const float voltage = readBatteryVoltage();

  if (voltage < 0.0f)          return C_MAGENTA;
  if (voltage >= BAT_GREEN_V)  return C_GREEN;
  if (voltage >= BAT_YELLOW_V) return C_YELLOW;

  return C_RED;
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

#if IDLE_OFF_MINUTES > 0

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

#if DISCONNECT_BLINK
  if (reason == BLE_HCI_CONNECTION_TIMEOUT) {
    LED_PLAY(SEQ_LINK_LOST);
  } else if (reason == BLE_HCI_REMOTE_USER_TERMINATED_CONNECTION) {
    LED_PLAY(SEQ_HOST_HUNGUP);
  } else if (reason != BLE_HCI_LOCAL_HOST_TERMINATED_CONNECTION) {
    LED_PLAY(SEQ_DISC_OTHER);
  }
#endif

  // Advertising restarts automatically.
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

  // Measure battery before the boot buzz loads the cell.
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

#if IDLE_OFF_MINUTES > 0
  offTimer.begin(IDLE_POLL_MS, idleCheckCb, NULL, true);
#endif

  // Initialize BLE.
  Bluefruit.autoConnLed(false);
  Bluefruit.begin(1, 0);

  Bluefruit.setTxPower(TX_POWER_DBM);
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

  // Advertising.
  Bluefruit.Advertising.addFlags(
    BLE_GAP_ADV_FLAGS_LE_ONLY_GENERAL_DISC_MODE
  );

  Bluefruit.Advertising.addService(svc);
  Bluefruit.Advertising.addName();
  Bluefruit.Advertising.restartOnDisconnect(true);

  Bluefruit.Advertising.setInterval(
    ADV_FAST_INTERVAL,
    ADV_SLOW_INTERVAL
  );

  Bluefruit.Advertising.setFastTimeout(ADV_FAST_TIMEOUT_S);
  Bluefruit.Advertising.start(0);

  // Boot indication and short motor buzz.
  playBoot(batColor);

  motorSet(BOOT_BUZZ_DUTY);
  bootBuzzTimer.reset();

  markActivity();

#if IDLE_OFF_MINUTES > 0
  offTimer.reset();
#endif

  // Nothing to poll. Let the idle task sleep the CPU.
  suspendLoop();
}

void loop() {
}