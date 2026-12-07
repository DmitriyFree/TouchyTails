package devicestore

import (
	"fmt"

	"touchytails/blemanager"
)

func (s *DeviceStore) SetBLE(id string, ble *blemanager.BLEManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil {
		dev.BLEPtr = ble
		dev.ManagementAvailable = false
	}
}

func (s *DeviceStore) ClearBLE(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil {
		dev.BLEPtr = nil
		dev.ManagementAvailable = false
	}
}

// ClearBLEFor prevents an old connection's cleanup from clearing a newer manager.
func (s *DeviceStore) ClearBLEFor(id string, ble *blemanager.BLEManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil && dev.BLEPtr == ble {
		dev.BLEPtr = nil
		dev.ManagementAvailable = false
	}
}

func (s *DeviceStore) SetOnline(id string, online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil {
		dev.Online = online
	}
}

func (s *DeviceStore) IsEnabled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil {
		return dev.Enabled
	}
	return false
}

func (s *DeviceStore) HasBLE(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil {
		return dev.BLEPtr != nil
	}
	return false
}

func (s *DeviceStore) SetManagementAvailable(id string, ble *blemanager.BLEManager, available bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil && dev.BLEPtr == ble {
		dev.ManagementAvailable = available
	}
}

func (s *DeviceStore) UpdateDeviceInfo(id string, ble *blemanager.BLEManager, info blemanager.DeviceInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev := s.findUnlocked(id); dev != nil && dev.BLEPtr == ble {
		dev.DeviceInfo = info
		dev.DeviceInfoValid = true
	}
}

// RequestDeviceInfo requests a fresh battery/configuration snapshot from a connected AB02 device.
func (s *DeviceStore) RequestDeviceInfo(id string) error {
	s.mu.Lock()
	dev := s.findUnlocked(id)
	var ble *blemanager.BLEManager
	if dev != nil {
		ble = dev.BLEPtr
	}
	s.mu.Unlock()

	if ble == nil {
		return fmt.Errorf("device %q is not connected", id)
	}
	return ble.RequestInfo()
}

// SetDeviceMotorScale queues a persistent motor-scale update (0..100 percent).
// The result arrives asynchronously through the runtime's AB02 message callback.
func (s *DeviceStore) SetDeviceMotorScale(id string, percent int) error {
	s.mu.Lock()
	dev := s.findUnlocked(id)
	var ble *blemanager.BLEManager
	if dev != nil {
		ble = dev.BLEPtr
	}
	s.mu.Unlock()

	if ble == nil {
		return fmt.Errorf("device %q is not connected", id)
	}
	return ble.SetMotorScale(percent)
}

// SetDeviceTxPower queues a persistent BLE transmit-power update.
func (s *DeviceStore) SetDeviceTxPower(id string, dbm int) error {
	s.mu.Lock()
	dev := s.findUnlocked(id)
	var ble *blemanager.BLEManager
	if dev != nil {
		ble = dev.BLEPtr
	}
	s.mu.Unlock()

	if ble == nil {
		return fmt.Errorf("device %q is not connected", id)
	}

	return ble.SetTxPower(dbm)
}

func (s *DeviceStore) findUnlocked(id string) *Device {
	for _, d := range s.devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// NextDeviceLetter assigns a unique display name such as "Device A".
func NextDeviceLetter(store *DeviceStore) string {
	for i := 0; i < 26; i++ {
		id := fmt.Sprintf("%c", 'A'+i)
		if store.FindByName("Device "+id) == nil {
			return id
		}
	}
	return fmt.Sprintf("%d", store.Count()+1)
}
