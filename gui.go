package main

import (
	"fmt"
	"image/color"
	"math/rand"
	"strconv"
	"strings"
	"time"

	"touchytails/devicestore"

	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// --- Status handling ---
var statusColors = map[string]color.NRGBA{
	"Online":      {0, 200, 0, 255},
	"Offline":     {200, 0, 0, 255},
	"Malfunction": {200, 100, 0, 255},
	"Disabled":    {150, 150, 150, 255},
	"Pending":     {200, 200, 200, 255},
	"BT stuck":    {220, 120, 0, 255},
}

func getStatusColor(status string) color.NRGBA {
	col, ok := statusColors[status]
	if !ok {
		col = statusColors["Pending"]
	}
	return col
}

// --- Console handling ---
type Console struct {
	lines []string
	limit int
	List  widget.List
}

func newConsole(limit int) *Console {
	return &Console{
		lines: nil,
		limit: limit,
		List:  widget.List{List: layout.List{Axis: layout.Vertical}},
	}
}

func (c *Console) append(line string) {
	timestamp := time.Now().Format("15:04:05")
	line = fmt.Sprintf("[%s] %s", timestamp, line)

	// Add newest entries to the top of the slice.
	c.lines = append([]string{line}, c.lines...)
	if len(c.lines) > c.limit {
		c.lines = c.lines[:c.limit]
	}
	c.List.Position.First = len(c.lines)
}

// --- Device UI helpers for Gio ---
type DeviceUI struct {
	idLabel     string
	name        string
	nameEditor  widget.Editor
	event       string
	eventEditor widget.Editor
	status      string
	enabled     bool

	beepBtn          widget.Clickable
	enabledBtn       widget.Bool
	removeBtn        widget.Clickable
	requestInfoBtn   widget.Clickable
	applyScaleBtn    widget.Clickable
	motorScaleEditor widget.Editor

	device *devicestore.Device
}

func newDeviceUI(d *devicestore.Device) *DeviceUI {
	if d.Status == "" {
		d.Status = "Pending"
	}

	du := &DeviceUI{
		idLabel: d.ID,
		name:    d.Name,
		event:   d.Event,
		status:  d.Status,
		enabled: d.Enabled,
		device:  d,
	}

	du.nameEditor = widget.Editor{SingleLine: true}
	du.nameEditor.SetText(d.Name)

	du.eventEditor = widget.Editor{SingleLine: true}
	du.eventEditor.SetText(d.Event)

	du.enabledBtn = widget.Bool{Value: d.Enabled}

	du.motorScaleEditor = widget.Editor{SingleLine: true}
	initialScale := "50"
	if d.DeviceInfoValid {
		initialScale = strconv.Itoa(int(d.DeviceInfo.MotorScalePercent))
	}
	du.motorScaleEditor.SetText(initialScale)

	return du
}

// --- BLE & UI actions ---
func (du *DeviceUI) onBeep(gui *GUIState) {
	if du.device.BLEPtr == nil || !du.device.Online {
		gui.console.append("Device offline, cannot beep: " + du.device.ID)
		return
	}
	val := mapOSCValue(rand.Float32())
	du.device.BLEPtr.Send(fmt.Sprintf("%.2f", val))
	gui.console.append(fmt.Sprintf("Beep: %.2f for %s", val, du.device.ID))
}

func (du *DeviceUI) onToggleEnabled(enabled bool, gui *GUIState) {
	du.device.Enabled = enabled
	_ = gui.store.Save()
	if !enabled {
		if du.device.BLEPtr != nil {
			du.device.BLEPtr.Disconnect()
		}
		du.status = "Disabled"
	} else if du.device.Online {
		du.status = "Online"
	} else {
		du.status = "Pending"
	}
	gui.console.append(fmt.Sprintf("%s for %s", du.status, du.device.ID))
}

func (du *DeviceUI) onRemove(gui *GUIState, store *devicestore.DeviceStore) {
	du.device.Enabled = false
	if du.device.BLEPtr != nil {
		du.device.BLEPtr.Disconnect()
	}
	store.Remove(du.device.ID)
	gui.refreshDevices()
	gui.console.append(fmt.Sprintf("Removed device %s", du.device.ID))
}

func (du *DeviceUI) onRequestInfo(gui *GUIState) {
	if err := gui.store.RequestDeviceInfo(du.device.ID); err != nil {
		gui.console.append(fmt.Sprintf("Could not request info for %s: %v", du.device.ID, err))
		return
	}
	gui.console.append("Requested device information: " + du.device.ID)
}

func (du *DeviceUI) onApplyMotorScale(gui *GUIState) {
	if !du.device.ManagementAvailable {
		gui.console.append("Motor configuration is unavailable for " + du.device.ID)
		return
	}

	value, err := strconv.Atoi(strings.TrimSpace(du.motorScaleEditor.Text()))
	if err != nil || value < 0 || value > 100 {
		gui.console.append("Motor strength must be a whole number from 0 to 100")
		return
	}

	if err := gui.store.SetDeviceMotorScale(du.device.ID, value); err != nil {
		gui.console.append(fmt.Sprintf("Could not set motor strength for %s: %v", du.device.ID, err))
		return
	}
	gui.console.append(fmt.Sprintf("Queued motor strength %d%% for %s", value, du.device.ID))
}

func (gui *GUIState) refreshDevices() {
	gui.deviceUIs = nil
	for _, d := range gui.store.All() {
		du := newDeviceUI(d)
		gui.deviceUIs = append(gui.deviceUIs, du)
	}
}

// --- Device information line ---
func layoutDeviceInfo(gtx layout.Context, th *material.Theme, du *DeviceUI, gui *GUIState) layout.Dimensions {
	dev := du.device

	if !dev.Online {
		lbl := material.Body2(th, "Device information is available when connected")
		lbl.Color = color.NRGBA{160, 160, 160, 255}
		return lbl.Layout(gtx)
	}

	if !dev.ManagementAvailable {
		lbl := material.Body2(th, "Legacy firmware: battery and motor configuration are unavailable")
		lbl.Color = color.NRGBA{160, 160, 160, 255}
		return lbl.Layout(gtx)
	}

	batteryText := "Battery: waiting for reading"
	if dev.DeviceInfoValid {
		info := dev.DeviceInfo
		switch {
		case !info.HasBattery():
			batteryText = "Battery: unsupported"
		case info.BatteryKnown():
			batteryText = fmt.Sprintf("Battery: %d%% (%.2f V)", info.BatteryPercent, float64(info.BatteryMillivolts)/1000.0)
		default:
			batteryText = "Battery: reading unavailable"
		}
	}

	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Flexed(0.32, func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(th, batteryText)
			lbl.Color = color.NRGBA{220, 220, 220, 255}
			return lbl.Layout(gtx)
		}),
		layout.Flexed(0.24, func(gtx layout.Context) layout.Dimensions {
			text := "Motor scale: --"
			if dev.DeviceInfoValid && dev.DeviceInfo.HasRuntimeMotorScale() {
				text = fmt.Sprintf("Motor scale: %d%%", dev.DeviceInfo.MotorScalePercent)
			}
			lbl := material.Body2(th, text)
			lbl.Color = color.NRGBA{220, 220, 220, 255}
			return lbl.Layout(gtx)
		}),
		layout.Flexed(0.14, func(gtx layout.Context) layout.Dimensions {
			btn := material.Button(th, &du.requestInfoBtn, "Refresh")
			btn.TextSize = unit.Sp(11)
			return btn.Layout(gtx)
		}),
		layout.Flexed(0.12, func(gtx layout.Context) layout.Dimensions {
			ed := material.Editor(th, &du.motorScaleEditor, "0-100")
			ed.Color = color.NRGBA{255, 255, 255, 255}
			ed.TextSize = unit.Sp(12)
			return ed.Layout(gtx)
		}),
		layout.Flexed(0.16, func(gtx layout.Context) layout.Dimensions {
			btn := material.Button(th, &du.applyScaleBtn, "Set %")
			btn.TextSize = unit.Sp(11)
			return btn.Layout(gtx)
		}),
		layout.Flexed(0.02, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{}
		}),
	)
}

// --- Build device UI frame ---
func layoutDevice(gtx layout.Context, th *material.Theme, du *DeviceUI, gui *GUIState) layout.Dimensions {
	inset := layout.UniformInset(unit.Dp(4))

	// Process actions before laying out their controls.
	if du.beepBtn.Clicked(gtx) {
		du.onBeep(gui)
	}
	if du.removeBtn.Clicked(gtx) {
		du.onRemove(gui, gui.store)
	}
	if du.requestInfoBtn.Clicked(gtx) {
		du.onRequestInfo(gui)
	}
	if du.applyScaleBtn.Clicked(gtx) {
		du.onApplyMotorScale(gui)
	}

	return inset.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					// ID column
					layout.Flexed(0.2, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Body1(th, du.idLabel)
							lbl.Color = color.NRGBA{255, 255, 255, 255}
							lbl.TextSize = unit.Sp(8)
							return lbl.Layout(gtx)
						})
					}),
					// Name editor
					layout.Flexed(0.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							ed := material.Editor(th, &du.nameEditor, "")
							ed.Color = color.NRGBA{255, 255, 255, 255}
							d := ed.Layout(gtx)
							newName := du.nameEditor.Text()
							if newName != du.device.Name {
								du.device.Name = newName
								_ = gui.store.Save()
							}
							return d
						})
					}),
					// Status column
					layout.Flexed(0.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Body1(th, du.device.Status)
							lbl.Color = getStatusColor(du.device.Status)
							lbl.TextSize = unit.Sp(14)
							return lbl.Layout(gtx)
						})
					}),
					// Enabled checkbox
					layout.Flexed(0.10, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							chk := material.CheckBox(th, &du.enabledBtn, "")
							chk.Color = color.NRGBA{255, 255, 255, 255}
							d := chk.Layout(gtx)
							if du.device.Enabled != du.enabledBtn.Value {
								du.onToggleEnabled(du.enabledBtn.Value, gui)
							}
							return d
						})
					}),
					// Event editor
					layout.Flexed(0.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							ed := material.Editor(th, &du.eventEditor, "Event name...")
							ed.Color = color.NRGBA{255, 255, 255, 255}
							ed.Hint = "-Event-"
							ed.HintColor = color.NRGBA{150, 150, 150, 255}
							minW := gtx.Dp(unit.Dp(100))
							if gtx.Constraints.Min.X < minW {
								gtx.Constraints.Min.X = minW
							}
							paint.FillShape(gtx.Ops, color.NRGBA{R: 40, G: 40, B: 40, A: 255},
								clip.Rect{Max: gtx.Constraints.Min}.Op())
							d := ed.Layout(gtx)
							newEvent := du.eventEditor.Text()
							if newEvent != du.device.Event {
								du.device.Event = newEvent
								_ = gui.store.Save()
							}
							return d
						})
					}),
					// Beep button
					layout.Flexed(0.10, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return material.Button(th, &du.beepBtn, "Beep").Layout(gtx)
						})
					}),
					// Remove button
					layout.Flexed(0.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return material.Button(th, &du.removeBtn, "Remove").Layout(gtx)
						})
					}),
				)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(3), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layoutDeviceInfo(gtx, th, du, gui)
				})
			}),
		)
	})
}
