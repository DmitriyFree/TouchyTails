package main

import (
	"fmt"
	"image"
	"image/color"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"time"

	"touchytails/devicestore"

	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// ─────────────────────────────────────────────────────────────
// Palette
// ─────────────────────────────────────────────────────────────

var (
	colText     = color.NRGBA{235, 235, 235, 255}
	colMuted    = color.NRGBA{150, 150, 150, 255}
	colCard     = color.NRGBA{34, 34, 38, 255}
	colField    = color.NRGBA{48, 48, 54, 255}
	colDisabled = color.NRGBA{150, 150, 150, 255}
)

var statusColors = map[string]color.NRGBA{
	"Online":      {0, 200, 0, 255},
	"Offline":     {200, 0, 0, 255},
	"Malfunction": {200, 100, 0, 255},
	"BT stuck":    {220, 120, 0, 255},
	"Disabled":    colDisabled,
	"Pending":     {200, 200, 200, 255},
}

func getStatusColor(status string) color.NRGBA {
	if c, ok := statusColors[status]; ok {
		return c
	}
	return statusColors["Pending"]
}

// ─────────────────────────────────────────────────────────────
// Console
// ─────────────────────────────────────────────────────────────

// Console is appended to from BLE/OSC goroutines and read by the UI,
// so access goes through a mutex.
type Console struct {
	mu    sync.Mutex
	lines []string // newest first
	limit int
	List  widget.List
}

func newConsole(limit int) *Console {
	return &Console{
		limit: limit,
		List:  widget.List{List: layout.List{Axis: layout.Vertical}},
	}
}

func (c *Console) append(line string) {
	line = fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), line)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append([]string{line}, c.lines...)
	if len(c.lines) > c.limit {
		c.lines = c.lines[:c.limit]
	}
}

// snapshot returns a copy that is safe to use for a whole frame.
func (c *Console) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

// ─────────────────────────────────────────────────────────────
// Per-device UI state
// ─────────────────────────────────────────────────────────────

type DeviceUI struct {
	device *devicestore.Device

	nameEditor       widget.Editor
	eventEditor      widget.Editor
	motorScaleEditor widget.Editor

	enabledBtn     widget.Bool
	beepBtn        widget.Clickable
	removeBtn      widget.Clickable
	requestInfoBtn widget.Clickable
	applyScaleBtn  widget.Clickable

	removed bool // set by the Remove button, applied after the input pass
}

func newDeviceUI(d *devicestore.Device) *DeviceUI {
	if d.Status == "" {
		d.Status = "Pending"
	}
	du := &DeviceUI{device: d}

	du.nameEditor.SingleLine = true
	du.nameEditor.SetText(d.Name)

	du.eventEditor.SingleLine = true
	du.eventEditor.SetText(d.Event)

	du.motorScaleEditor.SingleLine = true
	scale := "50"
	if d.DeviceInfoValid {
		scale = strconv.Itoa(int(d.DeviceInfo.MotorScalePercent))
	}
	du.motorScaleEditor.SetText(scale)

	du.enabledBtn.Value = d.Enabled
	return du
}

// displayStatus is derived, so there is no second copy to keep in sync.
func (du *DeviceUI) displayStatus() string {
	if !du.device.Enabled {
		return "Disabled"
	}
	return du.device.Status
}

// ─────────────────────────────────────────────────────────────
// Input pass: all clicks and edits are handled here, never while drawing
// ─────────────────────────────────────────────────────────────

func (du *DeviceUI) update(gtx layout.Context, gui *GUIState) {
	if du.beepBtn.Clicked(gtx) {
		du.beep(gui)
	}
	if du.requestInfoBtn.Clicked(gtx) {
		du.requestInfo(gui)
	}
	if du.applyScaleBtn.Clicked(gtx) {
		du.applyMotorScale(gui)
	}
	if du.removeBtn.Clicked(gtx) {
		du.removed = true
	}

	if du.enabledBtn.Value != du.device.Enabled {
		du.setEnabled(du.enabledBtn.Value, gui)
	}
	if t := du.nameEditor.Text(); t != du.device.Name {
		du.device.Name = t
		_ = gui.store.Save()
	}
	if t := du.eventEditor.Text(); t != du.device.Event {
		du.device.Event = t
		_ = gui.store.Save()
	}
}

func (du *DeviceUI) beep(gui *GUIState) {
	d := du.device
	if d.BLEPtr == nil || !d.Online {
		gui.console.append("Device offline, cannot beep: " + d.ID)
		return
	}
	val := mapOSCValue(rand.Float32())
	d.BLEPtr.Send(fmt.Sprintf("%.2f", val))
	gui.console.append(fmt.Sprintf("Beep: %.2f for %s", val, d.ID))
}

func (du *DeviceUI) setEnabled(enabled bool, gui *GUIState) {
	d := du.device
	d.Enabled = enabled
	_ = gui.store.Save()
	if !enabled && d.BLEPtr != nil {
		d.BLEPtr.Disconnect()
	}
	gui.console.append(fmt.Sprintf("%s for %s", du.displayStatus(), d.ID))
}

func (du *DeviceUI) requestInfo(gui *GUIState) {
	if err := gui.store.RequestDeviceInfo(du.device.ID); err != nil {
		gui.console.append(fmt.Sprintf("Could not request info for %s: %v", du.device.ID, err))
		return
	}
	gui.console.append("Requested device information: " + du.device.ID)
}

func (du *DeviceUI) applyMotorScale(gui *GUIState) {
	d := du.device
	if !d.ManagementAvailable {
		gui.console.append("Motor configuration is unavailable for " + d.ID)
		return
	}
	v, err := strconv.Atoi(strings.TrimSpace(du.motorScaleEditor.Text()))
	if err != nil || v < 0 || v > 100 {
		gui.console.append("Motor strength must be a whole number from 0 to 100")
		return
	}
	if err := gui.store.SetDeviceMotorScale(d.ID, v); err != nil {
		gui.console.append(fmt.Sprintf("Could not set motor strength for %s: %v", d.ID, err))
		return
	}
	gui.console.append(fmt.Sprintf("Queued motor strength %d%% for %s", v, d.ID))
}

// ─────────────────────────────────────────────────────────────
// Device list management
// ─────────────────────────────────────────────────────────────

// syncDevices rebuilds the list but keeps existing DeviceUIs (and their
// editor state / cursor position) for devices that are still in the store.
func (gui *GUIState) syncDevices() {
	existing := make(map[string]*DeviceUI, len(gui.deviceUIs))
	for _, du := range gui.deviceUIs {
		existing[du.device.ID] = du
	}
	gui.deviceUIs = gui.deviceUIs[:0]
	for _, d := range gui.store.All() {
		if du, ok := existing[d.ID]; ok {
			du.device = d
			gui.deviceUIs = append(gui.deviceUIs, du)
		} else {
			gui.deviceUIs = append(gui.deviceUIs, newDeviceUI(d))
		}
	}
}

// pruneRemoved applies Remove clicks after the input pass,
// so the slice is never modified while it is being laid out.
func (gui *GUIState) pruneRemoved() {
	changed := false
	for _, du := range gui.deviceUIs {
		if !du.removed {
			continue
		}
		d := du.device
		d.Enabled = false
		if d.BLEPtr != nil {
			d.BLEPtr.Disconnect()
		}
		gui.store.Remove(d.ID)
		gui.console.append("Removed device " + d.ID)
		changed = true
	}
	if changed {
		gui.syncDevices()
	}
}

// layoutDevices needs a `devList widget.List` field on GUIState
// (Axis: layout.Vertical).
func (gui *GUIState) layoutDevices(gtx layout.Context, th *material.Theme) layout.Dimensions {
	for _, du := range gui.deviceUIs {
		du.update(gtx, gui)
	}
	gui.pruneRemoved()

	return material.List(th, &gui.devList).Layout(gtx, len(gui.deviceUIs),
		func(gtx layout.Context, i int) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(8), Right: unit.Dp(8)}.
				Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return gui.deviceUIs[i].layout(gtx, th)
				})
		})
}

// ─────────────────────────────────────────────────────────────
// Small drawing helpers
// ─────────────────────────────────────────────────────────────

func gap(w unit.Dp) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Spacer{Width: w}.Layout(gtx)
	}
}

func vgap(h unit.Dp) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Spacer{Height: h}.Layout(gtx)
	}
}

func rounded(gtx layout.Context, col color.NRGBA, radius unit.Dp) layout.Dimensions {
	sz := gtx.Constraints.Min
	rr := gtx.Dp(radius)
	paint.FillShape(gtx.Ops, col, clip.UniformRRect(image.Rectangle{Max: sz}, rr).Op(gtx.Ops))
	return layout.Dimensions{Size: sz}
}

// panel draws content on a rounded background that hugs the content.
func panel(gtx layout.Context, col color.NRGBA, radius unit.Dp, pad unit.Dp, content layout.Widget) layout.Dimensions {
	return layout.Background{}.Layout(gtx,
		func(gtx layout.Context) layout.Dimensions { return rounded(gtx, col, radius) },
		func(gtx layout.Context) layout.Dimensions {
			return layout.UniformInset(pad).Layout(gtx, content)
		})
}

// textField is an editor on a darker background.
func textField(gtx layout.Context, th *material.Theme, ed *widget.Editor, hint string) layout.Dimensions {
	return panel(gtx, colField, 4, 6, func(gtx layout.Context) layout.Dimensions {
		e := material.Editor(th, ed, hint)
		e.Color = colText
		e.HintColor = colMuted
		return e.Layout(gtx)
	})
}

func statusDot(gtx layout.Context, col color.NRGBA) layout.Dimensions {
	d := gtx.Dp(10)
	paint.FillShape(gtx.Ops, col, clip.Ellipse{Max: image.Pt(d, d)}.Op(gtx.Ops))
	return layout.Dimensions{Size: image.Pt(d, d)}
}

func smallButton(th *material.Theme, c *widget.Clickable, text string) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		b := material.Button(th, c, text)
		b.TextSize = unit.Sp(12)
		b.Inset = layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(12), Right: unit.Dp(12)}
		return b.Layout(gtx)
	}
}

func label(th *material.Theme, text string, size unit.Sp, col color.NRGBA) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		l := material.Body2(th, text)
		l.TextSize = size
		l.Color = col
		return l.Layout(gtx)
	}
}

// ─────────────────────────────────────────────────────────────
// Device card: pure drawing, no state changes
//
//   ● [ name ............... ]  Online   [x] Enabled
//   ID · Battery 87% (4.01 V) · Motor 50%
//   [ event ........ ]  [ 50 ] % [Set]
//                          [Refresh] [Beep] [Remove]
// ─────────────────────────────────────────────────────────────

func (du *DeviceUI) layout(gtx layout.Context, th *material.Theme) layout.Dimensions {
	return panel(gtx, colCard, 8, 10, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return du.layoutHeader(gtx, th) }),
			layout.Rigid(vgap(4)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return du.layoutSummary(gtx, th) }),
			layout.Rigid(vgap(8)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return du.layoutControls(gtx, th) }),
		)
	})
}

func (du *DeviceUI) layoutHeader(gtx layout.Context, th *material.Theme) layout.Dimensions {
	status := du.displayStatus()
	col := getStatusColor(status)

	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions { return statusDot(gtx, col) }),
		layout.Rigid(gap(8)),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return textField(gtx, th, &du.nameEditor, "Name")
		}),
		layout.Rigid(gap(12)),
		layout.Rigid(label(th, status, 14, col)),
		layout.Rigid(gap(12)),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			chk := material.CheckBox(th, &du.enabledBtn, "Enabled")
			chk.Color = colText
			chk.TextSize = unit.Sp(13)
			return chk.Layout(gtx)
		}),
	)
}

func (du *DeviceUI) layoutSummary(gtx layout.Context, th *material.Theme) layout.Dimensions {
	return label(th, du.summaryText(), 12, colMuted)(gtx)
}

func (du *DeviceUI) summaryText() string {
	d := du.device
	switch {
	case !d.Online:
		return d.ID + " · not connected"
	case !d.ManagementAvailable:
		return d.ID + " · legacy firmware, battery and motor settings unavailable"
	case !d.DeviceInfoValid:
		return d.ID + " · waiting for device info"
	}

	info := d.DeviceInfo
	battery := "reading unavailable"
	switch {
	case !info.HasBattery():
		battery = "unsupported"
	case info.BatteryKnown():
		battery = fmt.Sprintf("%d%% (%.2f V)", info.BatteryPercent, float64(info.BatteryMillivolts)/1000)
	}
	motor := "--"
	if info.HasRuntimeMotorScale() {
		motor = fmt.Sprintf("%d%%", info.MotorScalePercent)
	}
	return fmt.Sprintf("%s · Battery %s · Motor %s", d.ID, battery, motor)
}

func (du *DeviceUI) layoutControls(gtx layout.Context, th *material.Theme) layout.Dimensions {
	d := du.device
	canConfigure := d.Online && d.ManagementAvailable

	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		// Event name takes the leftover width
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return textField(gtx, th, &du.eventEditor, "Event name")
		}),
		layout.Rigid(gap(12)),

		// Motor strength, only when the firmware supports it
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !canConfigure {
				return layout.Dimensions{}
			}
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					gtx.Constraints.Max.X = gtx.Dp(56)
					gtx.Constraints.Min.X = gtx.Constraints.Max.X
					return textField(gtx, th, &du.motorScaleEditor, "0-100")
				}),
				layout.Rigid(gap(4)),
				layout.Rigid(label(th, "%", 12, colMuted)),
				layout.Rigid(gap(4)),
				layout.Rigid(smallButton(th, &du.applyScaleBtn, "Set")),
				layout.Rigid(gap(12)),
			)
		}),

		// Actions
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !canConfigure {
				return layout.Dimensions{}
			}
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(smallButton(th, &du.requestInfoBtn, "Refresh")),
				layout.Rigid(gap(6)),
			)
		}),
		layout.Rigid(smallButton(th, &du.beepBtn, "Beep")),
		layout.Rigid(gap(6)),
		layout.Rigid(smallButton(th, &du.removeBtn, "Remove")),
	)
}
