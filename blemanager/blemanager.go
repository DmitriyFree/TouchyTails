package blemanager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"tinygo.org/x/bluetooth"
)

var adapter = bluetooth.DefaultAdapter

const (
	serviceUUIDStr        = "0000ab00-0000-1000-8000-00805f9b34fb"
	characteristicUUIDStr = "0000ab01-0000-1000-8000-00805f9b34fb"
	configUUIDStr         = "0000ab02-0000-1000-8000-00805f9b34fb"

	pingInterval   = 2 * time.Second
	pingTimeout    = 3 * time.Second
	minWriteGap    = 20 * time.Millisecond // ~50 motor writes/s max
	connectTimeout = 20 * time.Second
	commandTimeout = 3 * time.Second
)

// Capability flags reported by firmware in the final field of its "I" message.
const (
	CapabilityBattery uint8 = 1 << iota
	CapabilityPersistentConfig
	CapabilityRuntimeMotorScale
	CapabilityRuntimeTxPower
)

// DeviceInfo is the latest information reported by a TouchyTails device.
//
// BatteryPercent is 255 when the device cannot provide a valid estimate.
// BatteryMillivolts is the measured cell voltage, not a percentage-derived value.
type DeviceInfo struct {
	ProtocolVersion   int
	BatteryPercent    uint8
	BatteryMillivolts uint16
	MotorScalePercent uint8
	Capabilities      uint8
	UpdatedAt         time.Time
	TxPowerDBm        int8
	TxPowerValid      bool
}

func (i DeviceInfo) HasBattery() bool {
	return i.Capabilities&CapabilityBattery != 0
}

func (i DeviceInfo) HasPersistentConfig() bool {
	return i.Capabilities&CapabilityPersistentConfig != 0
}

func (i DeviceInfo) HasRuntimeMotorScale() bool {
	return i.Capabilities&CapabilityRuntimeMotorScale != 0
}

func (i DeviceInfo) BatteryKnown() bool {
	return i.BatteryPercent <= 100 && i.BatteryMillivolts > 0
}

func (i DeviceInfo) HasRuntimeTxPower() bool {
	return i.Capabilities&CapabilityRuntimeTxPower != 0
}

// BLEManager owns one device connection.
//
// Haptic values are coalesced: Send only stores the latest value and a single
// writer goroutine pushes it with write-without-response. Management commands
// and pings use write-with-response and are sent by that same goroutine, so
// GATT operations never overlap.
//
// AB02 is optional. Devices running older firmware expose only AB01 and retain
// the original behavior.
type BLEManager struct {
	mu         sync.Mutex
	device     bluetooth.Device
	char       bluetooth.DeviceCharacteristic
	configChar bluetooth.DeviceCharacteristic

	connected       bool // an OS-level GATT session exists and must be closed
	ready           bool
	managementReady bool

	pending    string
	hasPending bool
	kick       chan struct{}
	commands   chan string
	stop       chan struct{}
	stopOnce   sync.Once

	info           DeviceInfo
	infoValid      bool
	infoHandler    func(DeviceInfo)
	messageHandler func(string)
}

// New creates a new BLEManager and enables the adapter.
func New() *BLEManager {
	if err := adapter.Enable(); err != nil {
		fmt.Println("BLE:", err)
	}
	return &BLEManager{
		kick:     make(chan struct{}, 1),
		commands: make(chan string, 8),
		stop:     make(chan struct{}),
	}
}

func (b *BLEManager) ScanDevice(
	deviceName string,
	timeout time.Duration,
	onEvent func(msg string),
	onFound func(addr string),
) {
	go func() {
		onEvent("Starting scan for " + deviceName + "...")

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		go func() {
			<-ctx.Done()
			onEvent("Scanning done (timeout)")
			adapter.StopScan()
		}()

		err := adapter.Scan(func(adapter *bluetooth.Adapter, result bluetooth.ScanResult) {
			if result.LocalName() == deviceName {
				onEvent("Found target: " + result.LocalName() + " [" + result.Address.String() + "]")
				onFound(result.Address.String())
			}
		})
		if err != nil {
			onEvent("Failed to start scan:" + err.Error())
			return
		}
		onEvent("Scan finished")
	}()
}

// ErrStackTimeout means a WinRT Bluetooth call never returned. The app cannot
// fix that itself: Windows' Bluetooth stack has to be reset.
var ErrStackTimeout = errors.New("Windows Bluetooth did not respond")

// ConnectDevice connects with an overall timeout. WinRT async calls used by
// tinygo have no timeout of their own, so a wedged stack would otherwise hang
// this goroutine forever.
func (b *BLEManager) ConnectDevice(addr string) error {
	done := make(chan error, 1)
	go func() { done <- b.connect(addr) }()
	select {
	case err := <-done:
		return err
	case <-time.After(connectTimeout):
		// If the call completes late, release what it opened.
		go func() {
			if err := <-done; err == nil {
				b.Disconnect()
			}
		}()
		return ErrStackTimeout
	}
}

// connect does the actual work. AB01 is mandatory; AB02 is discovered
// opportunistically and must never make an otherwise valid legacy connection
// fail.
func (b *BLEManager) connect(addr string) (err error) {
	fmt.Println("Connecting to device at", addr)

	var address bluetooth.Address
	address.Set(addr)

	device, err := adapter.Connect(address, bluetooth.ConnectionParams{})
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer func() {
		if err != nil {
			device.Disconnect()
		}
	}()

	services, err := device.DiscoverServices(nil)
	if err != nil {
		return fmt.Errorf("failed to discover services: %w", err)
	}

	var targetService *bluetooth.DeviceService
	for i := range services {
		if services[i].UUID().String() == serviceUUIDStr {
			targetService = &services[i]
			break
		}
	}
	if targetService == nil {
		return fmt.Errorf("service not found")
	}

	chars, err := targetService.DiscoverCharacteristics(nil)
	if err != nil {
		return fmt.Errorf("failed to discover characteristics: %w", err)
	}

	var targetChar *bluetooth.DeviceCharacteristic
	var configChar *bluetooth.DeviceCharacteristic

	for i := range chars {
		switch chars[i].UUID().String() {
		case characteristicUUIDStr:
			targetChar = &chars[i]
		case configUUIDStr:
			configChar = &chars[i]
		}
	}

	if targetChar == nil {
		return fmt.Errorf("motor characteristic AB01 not found")
	}

	// Install the connection state before subscribing: some BLE backends may
	// deliver a notification very soon after CCCD configuration.
	b.mu.Lock()
	b.device = device
	b.char = *targetChar
	b.connected = true
	b.ready = true
	b.managementReady = false
	b.info = DeviceInfo{}
	b.infoValid = false
	b.mu.Unlock()

	if configChar != nil {
		if notifyErr := configChar.EnableNotifications(b.handleConfigNotification); notifyErr != nil {
			log.Println("BLE AB02 notifications unavailable; using legacy mode:", notifyErr)
		} else {
			b.mu.Lock()
			b.configChar = *configChar
			b.managementReady = true
			b.mu.Unlock()
		}
	}

	go b.writer()

	if b.ManagementAvailable() {
		// Ask for the first battery/configuration snapshot after subscribing.
		if err := b.RequestInfo(); err != nil {
			log.Println("BLE: could not queue initial AB02 info request:", err)
		}
		fmt.Println("Connected with AB02 management support:", addr)
	} else {
		fmt.Println("Connected in legacy AB01 mode:", addr)
	}

	return nil
}

// Send queues the latest motor value; it never blocks.
func (b *BLEManager) Send(data string) {
	b.mu.Lock()
	if !b.ready {
		b.mu.Unlock()
		log.Println("BLE device not ready, skipping send:", data)
		return
	}
	b.pending = data
	b.hasPending = true
	b.mu.Unlock()

	select {
	case b.kick <- struct{}{}:
	default: // writer already signalled
	}
}

// RequestInfo asks an AB02-capable device for a fresh battery/configuration
// snapshot. It returns an error if the device is old, disconnected, or the
// management command queue is full.
func (b *BLEManager) RequestInfo() error {
	return b.queueManagementCommand("Q")
}

// SetMotorScale asks the device to persist a new motor strength, 0..100%.
// Completion is asynchronous; listen with SetMessageHandler and SetInfoHandler.
func (b *BLEManager) SetMotorScale(percent int) error {
	if percent < 0 || percent > 100 {
		return fmt.Errorf("motor scale must be between 0 and 100")
	}
	return b.queueManagementCommand(fmt.Sprintf("S,%d", percent))
}

func (b *BLEManager) queueManagementCommand(command string) error {
	b.mu.Lock()
	available := b.ready && b.managementReady
	b.mu.Unlock()

	if !available {
		return errors.New("device does not support AB02 management or is not ready")
	}

	select {
	case <-b.stop:
		return errors.New("BLE connection is closed")
	default:
	}

	select {
	case b.commands <- command:
		return nil
	default:
		return errors.New("BLE management command queue is full")
	}
}

// SetTxPower asks the device to persist a new BLE transmit power.
func (b *BLEManager) SetTxPower(dbm int) error {
	if !isValidTxPower(dbm) {
		return fmt.Errorf("TX power must be one of -8, -4, 0, 3, 4, 5, 6, 7, 8 dBm")
	}

	return b.queueManagementCommand(fmt.Sprintf("T,%d", dbm))
}

// ManagementAvailable reports whether AB02 was discovered and notifications
// were successfully enabled for this connection.
func (b *BLEManager) ManagementAvailable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ready && b.managementReady
}

// Info returns the most recently received device information, if available.
func (b *BLEManager) Info() (DeviceInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.info, b.infoValid
}

// SetInfoHandler registers a callback for parsed "I,..." information messages.
// If information was already received, the callback is immediately called
// with the cached snapshot.
func (b *BLEManager) SetInfoHandler(handler func(DeviceInfo)) {
	b.mu.Lock()
	b.infoHandler = handler
	info, valid := b.info, b.infoValid
	b.mu.Unlock()

	if handler != nil && valid {
		handler(info)
	}
}

// SetMessageHandler registers a callback for AB02 acknowledgements and errors,
// such as "A,S,OK", "A,S,ERR", and "A,S,NOFS".
func (b *BLEManager) SetMessageHandler(handler func(string)) {
	b.mu.Lock()
	b.messageHandler = handler
	b.mu.Unlock()
}

func isValidTxPower(dbm int) bool {
	switch dbm {
	case -8, -4, 0, 3, 4, 5, 6, 7, 8:
		return true
	default:
		return false
	}
}

func (b *BLEManager) handleConfigNotification(buf []byte) {
	message := strings.TrimSpace(strings.TrimRight(string(append([]byte(nil), buf...)), "\x00\r\n"))
	if message == "" {
		return
	}

	if info, ok := parseDeviceInfo(message); ok {
		b.mu.Lock()
		b.info = info
		b.infoValid = true
		handler := b.infoHandler
		b.mu.Unlock()

		if handler != nil {
			handler(info)
		}
		return
	}
	// P,<dBm> = current BLE transmit power.
	if strings.HasPrefix(message, "P,") {
		parts := strings.Split(message, ",")
		if len(parts) == 2 {
			power, err := strconv.Atoi(parts[1])
			if err == nil && isValidTxPower(power) {
				b.mu.Lock()

				b.info.TxPowerDBm = int8(power)
				b.info.TxPowerValid = true

				// The firmware normally sends I before P.
				// Only publish a complete snapshot if I was received.
				valid := b.infoValid
				if valid {
					b.info.UpdatedAt = time.Now()
				}

				info := b.info
				handler := b.infoHandler

				b.mu.Unlock()

				if valid && handler != nil {
					handler(info)
				}
				return
			}
		}
	}

	b.mu.Lock()
	handler := b.messageHandler
	b.mu.Unlock()

	if handler != nil {
		handler(message)
	} else {
		log.Println("BLE AB02:", message)
	}
}

// parseDeviceInfo parses the firmware message:
// I,<protocol-version>,<battery-percent>,<battery-millivolts>,<motor-scale-percent>,<capability-hex>
func parseDeviceInfo(message string) (DeviceInfo, bool) {
	parts := strings.Split(message, ",")
	if len(parts) != 6 || parts[0] != "I" {
		return DeviceInfo{}, false
	}

	version, err := strconv.Atoi(parts[1])
	if err != nil {
		return DeviceInfo{}, false
	}
	batteryPercent, err := strconv.Atoi(parts[2])
	if err != nil || batteryPercent < 0 || batteryPercent > 255 {
		return DeviceInfo{}, false
	}
	millivolts, err := strconv.Atoi(parts[3])
	if err != nil || millivolts < 0 || millivolts > 65535 {
		return DeviceInfo{}, false
	}
	scale, err := strconv.Atoi(parts[4])
	if err != nil || scale < 0 || scale > 100 {
		return DeviceInfo{}, false
	}
	capabilities, err := strconv.ParseUint(parts[5], 16, 8)
	if err != nil {
		return DeviceInfo{}, false
	}

	return DeviceInfo{
		ProtocolVersion:   version,
		BatteryPercent:    uint8(batteryPercent),
		BatteryMillivolts: uint16(millivolts),
		MotorScalePercent: uint8(scale),
		Capabilities:      uint8(capabilities),
		UpdatedAt:         time.Now(),
	}, true
}

func (b *BLEManager) writer() {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	lastWrite := time.Now()

	for {
		select {
		case <-b.stop:
			return

		case <-b.kick:
			if gap := time.Since(lastWrite); gap < minWriteGap {
				time.Sleep(minWriteGap - gap)
			}

			b.mu.Lock()
			data, ok, char := b.pending, b.hasPending, b.char
			b.hasPending = false
			b.mu.Unlock()

			if !ok {
				continue
			}

			if _, err := char.WriteWithoutResponse([]byte(data)); err != nil {
				b.fail("motor write: " + err.Error())
				return
			}
			lastWrite = time.Now()

		case command := <-b.commands:
			b.mu.Lock()
			char, ready := b.configChar, b.ready && b.managementReady
			b.mu.Unlock()

			if !ready {
				continue
			}

			if err := writeWithTimeout(char, []byte(command), commandTimeout, b.stop); err != nil {
				b.fail("AB02 write: " + err.Error())
				return
			}
			lastWrite = time.Now()

		case <-ticker.C:
			// Write with response: the only reliable way to notice a dead link.
			b.mu.Lock()
			char := b.char
			ready := b.ready
			b.mu.Unlock()
			if !ready {
				return
			}

			if err := writeWithTimeout(char, []byte("ping"), pingTimeout, b.stop); err != nil {
				b.fail("ping: " + err.Error())
				return
			}
			lastWrite = time.Now()
		}
	}
}

// writeWithTimeout isolates GATT writes because some Windows WinRT operations
// can stall indefinitely. A timed-out call cannot be cancelled by TinyGo BLE;
// the result channel is buffered so its goroutine can finish later safely.
func writeWithTimeout(
	char bluetooth.DeviceCharacteristic,
	data []byte,
	timeout time.Duration,
	stop <-chan struct{},
) error {
	done := make(chan error, 1)
	payload := append([]byte(nil), data...)

	go func() {
		_, err := char.Write(payload)
		done <- err
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("write timeout after %s", timeout)
	case <-stop:
		return errors.New("connection closed")
	}
}

func (b *BLEManager) fail(reason string) {
	log.Println("BLE link lost:", reason)
	b.mu.Lock()
	b.ready = false
	b.managementReady = false
	b.mu.Unlock()
}

// Disconnect always closes the GATT session if one exists, even when the link
// is already marked as not ready.
func (b *BLEManager) Disconnect() {
	if b == nil {
		return
	}
	b.stopOnce.Do(func() { close(b.stop) })

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.connected {
		// Disable notifications before dropping the GATT session.
		if b.managementReady {
			_ = b.configChar.EnableNotifications(nil)
		}
		if err := b.device.Disconnect(); err != nil {
			log.Println("BLE disconnect:", err)
		}
		b.device = bluetooth.Device{}
		b.connected = false
	}

	b.ready = false
	b.managementReady = false
	b.hasPending = false
}

func (b *BLEManager) Ready() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ready
}
