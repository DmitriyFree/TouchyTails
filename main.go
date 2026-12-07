package main

import (
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"log"
	"os"
	"sync/atomic"
	"time"
	"touchytails/blemanager"
	"touchytails/devicestore"
	"touchytails/oscmanager"

	"gioui.org/app"
	"gioui.org/io/system"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

const (
	winW     = 380 // dp
	winH     = 240
	consoleH = 110
)

var oscChan = make(chan oscmanager.OSCMessage, 1)

type GUIState struct {
	window    *app.Window
	console   *Console
	deviceUIs []*DeviceUI // UI goroutine only
	devList   widget.List
	store     *devicestore.DeviceStore

	scanBtn, logBtn, hideBtn widget.Clickable
	showConsole              bool // UI goroutine only

	needSync atomic.Bool    // set from any goroutine, handled in the frame loop
	scanning atomic.Bool    // a BLE scan is in progress
	visible  atomic.Bool    // window currently shown (false = in tray)
	hwnd     atomic.Uintptr // Windows only, see platform_windows.go
}

func (gui *GUIState) requestSync() {
	gui.needSync.Store(true)
	gui.window.Invalidate()
}

// windowHeight is the normal window height, taller while the console is shown.
func (gui *GUIState) windowHeight() int {
	if gui.showConsole {
		return winH + consoleH
	}
	return winH
}

func (gui *GUIState) toggleWindow() {
	if gui.visible.Load() {
		gui.hideWindow()
	} else {
		gui.showWindow()
	}
}

func main() {
	go func() {
		window := new(app.Window)
		window.Option(
			app.Title("Touchy Tails"),
			app.Size(unit.Dp(winW), unit.Dp(winH)),
			app.Decorated(false), // we draw our own slim title bar
		)

		gui := &GUIState{
			window:  window,
			console: newConsole(200),
			store:   devicestore.New("devices.json"),
		}
		gui.devList.Axis = layout.Vertical
		gui.visible.Store(true)

		if err := run(window, gui); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}()
	app.Main()
}

func run(w *app.Window, gui *GUIState) error {
	th := material.NewTheme()
	th.TextSize = unit.Sp(11)

	gui.console.append("Running initial scan")

	gui.startTray()
	go gui.bleScan()
	go gui.loadDevices()
	go startRuntimeManagers(gui)

	var ops op.Ops
	for {
		ev := w.Event()
		if gui.platformEvent(ev) {
			continue
		}
		switch e := ev.(type) {
		case app.DestroyEvent:
			return e.Err
		case app.ConfigEvent:
			// Double-clicking the drag area maximizes the window, and with no
			// native title bar there is no way back. Snap straight back.
			if e.Config.Mode == app.Maximized {
				w.Option(app.Windowed.Option(), app.Size(unit.Dp(winW), unit.Dp(gui.windowHeight())))
			}
		case app.FrameEvent:
			gtx := app.NewContext(&ops, e)
			paint.Fill(gtx.Ops, color.NRGBA{R: 20, G: 20, B: 22, A: 255})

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
//   Touchy Tails  3/5 online      [Scan] [Log] [×]   <- drag here
//   ● [x] Name   Event   Bat  >  [Beep] [×]
//   ...                                                (scrolls)
//   console (only when toggled)

func drawUI(gtx layout.Context, th *material.Theme, gui *GUIState) layout.Dimensions {
	if gui.scanBtn.Clicked(gtx) {
		if gui.scanning.Load() {
			gui.console.append("Scan already running")
		} else {
			gui.console.append("Discovery triggered")
			go gui.bleScan()
		}
	}
	if gui.logBtn.Clicked(gtx) {
		gui.showConsole = !gui.showConsole
		gui.window.Option(app.Size(unit.Dp(winW), unit.Dp(gui.windowHeight())))
	}
	if gui.hideBtn.Clicked(gtx) {
		// Must not run on the frame goroutine: ShowWindow(SW_HIDE) makes Windows
		// call Gio's window proc synchronously, which waits for this very
		// goroutine to process events, so the UI freezes (logs keep running).
		go gui.hideWindow()
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions { return gui.layoutTitleBar(gtx, th) }),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return gui.layoutDevices(gtx, th) }),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !gui.showConsole {
				return layout.Dimensions{}
			}
			return layoutConsole(gtx, th, gui.console)
		}),
	)
}

func (gui *GUIState) layoutTitleBar(gtx layout.Context, th *material.Theme) layout.Dimensions {
	online, total := gui.counts()
	scanText := "Scan"
	if gui.scanning.Load() {
		scanText = "Scanning"
	}

	return layout.Background{}.Layout(gtx,
		func(gtx layout.Context) layout.Dimensions { return rounded(gtx, colBar, 0) },
		func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: 3, Bottom: 3, Left: 8, Right: 4}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if iconOp() == nil {
							return layout.Dimensions{}
						}
						return layout.Inset{Right: 6}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return layoutIcon(gtx, 14)
						})
					}),
					// Title doubles as the window drag handle.
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						d := label(th, fmt.Sprintf("Touchy Tails  %d/%d online", online, total), 11, colText)(gtx)
						size := image.Pt(gtx.Constraints.Max.X, d.Size.Y)
						defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
						system.ActionInputOp(system.ActionMove).Add(gtx.Ops)
						return layout.Dimensions{Size: size}
					}),
					layout.Rigid(miniBtn(th, &gui.scanBtn, scanText, gui.scanning.Load())),
					layout.Rigid(gap(4)),
					layout.Rigid(miniBtn(th, &gui.logBtn, "Log", false)),
					layout.Rigid(gap(4)),
					layout.Rigid(miniBtn(th, &gui.hideBtn, "×", false)), // hides to tray
				)
			})
		})
}

func layoutConsole(gtx layout.Context, th *material.Theme, c *Console) layout.Dimensions {
	h := gtx.Dp(consoleH)
	gtx.Constraints.Min.Y, gtx.Constraints.Max.Y = h, h

	lines := c.snapshot()
	return layout.Background{}.Layout(gtx,
		func(gtx layout.Context) layout.Dimensions { return rounded(gtx, colBar, 0) },
		func(gtx layout.Context) layout.Dimensions {
			return layout.UniformInset(4).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return material.List(th, &c.List).Layout(gtx, len(lines),
					func(gtx layout.Context, i int) layout.Dimensions {
						return label(th, lines[i], 10, color.NRGBA{190, 190, 190, 255})(gtx)
					})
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
	if !gui.scanning.CompareAndSwap(false, true) {
		return
	}
	gui.window.Invalidate()
	defer func() {
		gui.scanning.Store(false)
		gui.window.Invalidate()
	}()

	ble := blemanager.New()
	ble.ScanDevice("TouchyTails", 5*time.Second,
		func(msg string) {
			gui.console.append(msg)
			gui.window.Invalidate()
		},
		func(addr string) {
			if gui.store.Find(addr) != nil {
				return // scan reports every advertisement
			}
			gui.console.append("Found " + addr)
			gui.store.Add(&devicestore.Device{
				ID:      addr,
				Name:    "Device " + devicestore.NextDeviceLetter(gui.store),
				Enabled: true,
				Status:  "Pending",
			})
			_ = gui.store.Save()
			// Rebuild from the in-memory store; reloading from disk would
			// replace Device objects and wipe Online/BLEPtr.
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

func (p *GUIConsoleProxy) SetStatus(dev *devicestore.Device, status string) {
	dev.Status = status
	p.gui.console.append(fmt.Sprintf("%s → %s", dev.Name, status))
	p.gui.window.Invalidate()
}
