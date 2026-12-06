package devicestore

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"touchytails/blemanager"
)

// RuntimeManager continuously manages BLE connections for enabled devices.
type RuntimeManager struct {
	console ConsoleProxy
	active  map[string]struct{}
	mu      sync.Mutex
}

// ConsoleProxy is a minimal interface between the runtime and the GUI.
type ConsoleProxy interface {
	Log(msg string)
	SetStatus(dev *Device, status string)
}

func NewRuntimeManager(console ConsoleProxy) *RuntimeManager {
	return &RuntimeManager{console: console, active: make(map[string]struct{})}
}

// Run periodically checks all devices in the store and starts managers for enabled ones.
func (rm *RuntimeManager) Run(store *DeviceStore) {
	go func() {
		for {
			for _, dev := range store.All() {
				if !store.IsEnabled(dev.ID) || store.HasBLE(dev.ID) {
					continue
				}

				rm.mu.Lock()
				_, running := rm.active[dev.ID]
				if running {
					rm.mu.Unlock()
					continue
				}
				rm.active[dev.ID] = struct{}{}
				rm.mu.Unlock()

				go rm.manageDevice(store, dev)
			}
			time.Sleep(3 * time.Second)
		}
	}()
}

func (rm *RuntimeManager) manageDevice(store *DeviceStore, dev *Device) {
	defer func() {
		rm.mu.Lock()
		delete(rm.active, dev.ID)
		rm.mu.Unlock()
	}()

	rm.console.Log(fmt.Sprintf("Managing device %s (%s)", dev.Name, dev.ID))
	failures := 0

	for store.IsEnabled(dev.ID) {
		rm.console.Log(fmt.Sprintf("Connecting to %s...", dev.Name))

		ble := blemanager.New()
		// Register callbacks before connecting: the first AB02 notification can
		// arrive immediately after notification subscription is enabled.
		ble.SetInfoHandler(func(info blemanager.DeviceInfo) {
			store.UpdateDeviceInfo(dev.ID, ble, info)
		})
		ble.SetMessageHandler(func(message string) {
			rm.console.Log(fmt.Sprintf("%s: %s", dev.Name, message))
		})
		store.SetBLE(dev.ID, ble)

		if err := ble.ConnectDevice(dev.ID); err != nil {
			failures++
			rm.console.Log(fmt.Sprintf("Failed to connect %s: %v", dev.Name, err))
			if errors.Is(err, blemanager.ErrStackTimeout) || failures%5 == 0 {
				rm.console.Log("Bluetooth stack looks stuck: run bt-reset.ps1 or turn Bluetooth off/on in Windows (no reboot needed)")
				rm.console.SetStatus(dev, "BT stuck")
			}
			ble.Disconnect()
			store.ClearBLEFor(dev.ID, ble)
			time.Sleep(5 * time.Second)
			continue
		}

		failures = 0
		store.SetOnline(dev.ID, true)
		store.SetManagementAvailable(dev.ID, ble, ble.ManagementAvailable())
		rm.console.Log(fmt.Sprintf("%s connected", dev.Name))
		rm.console.SetStatus(dev, "Online")

		// BLEManager pings the device itself and clears Ready() when the link dies.
		for store.IsEnabled(dev.ID) && ble.Ready() {
			time.Sleep(500 * time.Millisecond)
		}

		ble.Disconnect()
		store.SetOnline(dev.ID, false)
		store.ClearBLEFor(dev.ID, ble)
		rm.console.SetStatus(dev, "Offline")

		if !store.IsEnabled(dev.ID) {
			rm.console.SetStatus(dev, "Disabled")
			return
		}
		time.Sleep(2 * time.Second)
	}
}
