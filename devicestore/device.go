package devicestore

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"touchytails/blemanager"
)

// Device represents a BLE device.
// Persistent fields are saved to JSON. Runtime fields are ignored during save/load.
type Device struct {
	// Persistent
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Event   string `json:"event"`

	// Runtime-only
	Online              bool                   `json:"-"`
	Status              string                 `json:"-"`
	BLEPtr              *blemanager.BLEManager `json:"-"`
	LastOSCVal          float32                `json:"-"`
	DeviceInfo          blemanager.DeviceInfo  `json:"-"`
	DeviceInfoValid     bool                   `json:"-"`
	ManagementAvailable bool                   `json:"-"`
}

// DeviceStore manages devices with thread safety and persistence.
type DeviceStore struct {
	mu      sync.Mutex
	path    string
	devices []*Device
}

// New creates a new DeviceStore with a given path for JSON storage.
func New(path string) *DeviceStore {
	return &DeviceStore{path: path, devices: []*Device{}}
}

// Load devices from JSON file.
func (s *DeviceStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	if err := json.Unmarshal(data, &s.devices); err != nil {
		return err
	}

	for _, dev := range s.devices {
		dev.Status = ""
		dev.Online = false
		dev.BLEPtr = nil
		dev.LastOSCVal = 0
		dev.DeviceInfo = blemanager.DeviceInfo{}
		dev.DeviceInfoValid = false
		dev.ManagementAvailable = false
	}
	return nil
}

// Save devices to JSON file (only persistent fields).
func (s *DeviceStore) Save() error {
	s.mu.Lock()
	devicesCopy := make([]*Device, len(s.devices))
	copy(devicesCopy, s.devices)
	s.mu.Unlock()

	data, err := json.MarshalIndent(devicesCopy, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, 0644)
}

// All returns a copy of the device pointer slice. Device objects remain shared,
// matching the existing store API used by the GUI.
func (s *DeviceStore) All() []*Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	copyDevices := make([]*Device, len(s.devices))
	copy(copyDevices, s.devices)
	return copyDevices
}

func (s *DeviceStore) Add(dev *Device) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if d.ID == dev.ID {
			return
		}
	}
	s.devices = append(s.devices, dev)
}

func (s *DeviceStore) Remove(id string) {
	if id == "" {
		fmt.Println("WARNING: Remove called with empty ID")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	newDevices := make([]*Device, 0, len(s.devices))
	for _, d := range s.devices {
		if d.ID != id {
			newDevices = append(newDevices, d)
			continue
		}
		if d.BLEPtr != nil {
			d.BLEPtr.Disconnect()
			d.BLEPtr = nil
		}
		d.Online = false
		d.Status = ""
		d.ManagementAvailable = false
	}
	s.devices = newDevices
}

func (s *DeviceStore) Find(id string) *Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findUnlocked(id)
}

func (s *DeviceStore) Exists(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findUnlocked(id) != nil
}

func (s *DeviceStore) FindByName(name string) *Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func (s *DeviceStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.devices)
}
