package main

import (
	_ "embed"
	"fmt"
	"image/color"
	"log"
	"os"
	"sync/atomic"
	"time"
	"touchytails/blemanager"
	"touchytails/devicestore"
	"touchytails/oscmanager"

	"gioui.org/app"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

var oscChan = make(chan oscmanager.OSCMessage, 1)

type GUIState struct {
	window      *app.Window
	console     *Console
	deviceUIs   []*DeviceUI // touched only from the UI goroutine
	devList     widget.List
	discoverBtn widget.Clickable
	store       *devicestore.DeviceStore

	// Set from any goroutine; the frame loop rebuilds deviceUIs when true.
	needSync atomic.Bool
}

// requestSync is the goroutine-safe way to ask the UI to rebuild its device list.
func (gui *GUIState) requestSync() {
	gui.needSync.Store(true)
	gui.window.Invalidate()
}

func main() {
	go func() {
		window := new(app.Window)
		window.Option(app.Title("Touchy Tails"))

		gui := &GUIState{
			window:  window,
			console: newConsole(200),
			store:   devicestore.New("devices.json"),
		}
		gui.devList.Axis = layout.Vertical

		if err := run(window, gui); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}()
	app.Main()
}

func run(w *app.Window, gui *GUIState) error {
	th := material.NewTheme()

	gui.console.append("Running initial scan")

	go gui.bleScan()
	go gui.loadDevices()
	go startRuntimeManagers(gui)

	var ops op.Ops
	for {
		switch e := w.Event().(type) {
		case app.DestroyEvent:
			return e.Err
		case app.FrameEvent:
			gtx := app.NewContext(&ops, e)
			paint.Fill(gtx.Ops, color.NRGBA{R: 20, G: 20, B: 20, A: 255})

			if gui.needSync.Swap(false) {
				gui.syncDevices()
			}
			drawUI(gtx, th, gui)
			e.Frame(gtx.Ops)
		}
	}
}

// ------------------- Layout -------------------
//
//   [ device cards (scrolls) ........................ ]
//   [ Discover Devices ]
//   [ console ........................................ ]

func drawUI(gtx layout.Context, th *material.Theme, gui *GUIState) layout.Dimensions {
	if gui.discoverBtn.Clicked(gtx) {
		gui.console.append("Discovery triggered")
		go gui.bleScan()
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return gui.layoutDevices(gtx, th)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.UniformInset(unit.Dp(8)).Layout(gtx,
				material.Button(th, &gui.discoverBtn, "Discover Devices").Layout)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layoutConsole(gtx, th, gui.console)
		}),
	)
}

func layoutConsole(gtx layout.Context, th *material.Theme, c *Console) layout.Dimensions {
	h := gtx.Dp(200)
	gtx.Constraints.Min.Y = h
	gtx.Constraints.Max.Y = h

	lines := c.snapshot()
	return layout.UniformInset(unit.Dp(8)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return material.List(th, &c.List).Layout(gtx, len(lines),
			func(gtx layout.Context, i int) layout.Dimensions {
				lbl := material.Body2(th, lines[i])
				lbl.Color = color.NRGBA{200, 200, 200, 255}
				lbl.TextSize = unit.Sp(12)
				return lbl.Layout(gtx)
			})
	})
}

// ------------------- Load Devices -------------------

func (gui *GUIState) loadDevices() {
	if err := gui.store.Load(); err != nil {
		gui.console.append("Failed to load devices: " + err.Error())
	}
	gui.console.append(fmt.Sprintf("Loaded %d devices", len(gui.store.All())))
	gui.requestSync()
}

// ------------------- BLE Discovery -------------------

func (gui *GUIState) bleScan() {
	ble := blemanager.New()
	ble.ScanDevice("TouchyTails", 5*time.Second,
		func(msg string) {
			gui.console.append(msg)
			gui.window.Invalidate()
		},
		func(addr string) {
			// The scan reports every advertisement, so check first.
			if gui.store.Find(addr) != nil {
				return
			}
			gui.console.append("Found " + addr)
			gui.store.Add(&devicestore.Device{
				ID:      addr,
				Name:    "Device " + devicestore.NextDeviceLetter(gui.store),
				Enabled: true,
				Status:  "Pending",
			})
			_ = gui.store.Save()
			// Rebuild from the in-memory store, never reload from disk here:
			// that replaced Device objects and wiped Online/BLEPtr.
			gui.requestSync()
		},
	)
}

// ------------------- Runtime Managers -------------------

func startRuntimeManagers(gui *GUIState) {
	proxy := &GUIConsoleProxy{gui: gui}
	runtimeMgr := devicestore.NewRuntimeManager(proxy)
	runtimeMgr.Run(gui.store)

	oscMgr := oscmanager.New("127.0.0.1:9001", oscChan)
	go oscMgr.Run(func(msg string) {
		gui.console.append(msg)
	})

	go processOSC(gui)
}

// ------------------- OSC Handling -------------------

func processOSC(gui *GUIState) {
	for msg := range oscChan {
		for _, dev := range gui.store.All() {
			if !dev.Enabled || !dev.Online || dev.Event != msg.Name || dev.BLEPtr == nil {
				continue
			}
			if msg.Value == 0 && dev.LastOSCVal == 0 {
				continue
			}
			dev.LastOSCVal = msg.Value

			valueStr := fmt.Sprintf("%.2f", mapOSCValue(msg.Value))
			dev.BLEPtr.Send(valueStr)
			gui.console.append(fmt.Sprintf("%s: %s -> %s", dev.Name, dev.Event, valueStr))
		}
	}
}

func mapOSCValue(val float32) float32 {
	if val == 0 {
		return 0
	}
	mapped := 0.8 + val*0.2
	if mapped < 0.8 {
		mapped = 0.8
	}
	return mapped
}

type GUIConsoleProxy struct {
	gui *GUIState
}

func (p *GUIConsoleProxy) Log(msg string) {
	p.gui.console.append(msg)
	p.gui.window.Invalidate()
}

// SetStatus no longer walks gui.deviceUIs (that slice belongs to the UI goroutine).
// DeviceUI reads device.Status directly, so setting it on the device is enough.
func (p *GUIConsoleProxy) SetStatus(dev *devicestore.Device, status string) {
	dev.Status = status
	p.gui.console.append(fmt.Sprintf("%s → %s", dev.Name, status))
	p.gui.window.Invalidate()
}
