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
	colText   = color.NRGBA{225, 225, 225, 255}
	colMuted  = color.NRGBA{140, 140, 150, 255}
	colBar    = color.NRGBA{26, 26, 30, 255}
	colRow    = color.NRGBA{30, 30, 34, 255}
	colRowAlt = color.NRGBA{36, 36, 41, 255}
	colField  = color.NRGBA{50, 50, 57, 255}
	colBtn    = color.NRGBA{60, 60, 70, 255}
	colAccent = color.NRGBA{0, 170, 145, 255}
	colLow    = color.NRGBA{225, 85, 60, 255}
)

var statusColors = map[string]color.NRGBA{
	"Online":      {0, 200, 0, 255},
	"Offline":     {200, 0, 0, 255},
	"Malfunction": {200, 100, 0, 255},
	"BT stuck":    {220, 120, 0, 255},
	"Disabled":    {110, 110, 110, 255},
	"Pending":     {200, 200, 200, 255},
}

func getStatusColor(status string) color.NRGBA {
	if c, ok := statusColors[status]; ok {
		return c
	}
	return statusColors["Pending"]
}

// ─────────────────────────────────────────────────────────────
// Console (goroutine-safe)
// ─────────────────────────────────────────────────────────────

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
	txPowerEditor    widget.Editor

	enabledBtn      widget.Bool
	expandBtn       widget.Clickable
	beepBtn         widget.Clickable
	removeBtn       widget.Clickable
	requestInfoBtn  widget.Clickable
	applyScaleBtn   widget.Clickable
	applyTxPowerBtn widget.Clickable

	expanded bool // detail line (ID, battery, motor strength) visible
	removed  bool // applied after the input pass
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

	du.txPowerEditor.SingleLine = true

	txPower := "0"
	if d.DeviceInfoValid && d.DeviceInfo.TxPowerValid {
		txPower = strconv.Itoa(int(d.DeviceInfo.TxPowerDBm))
	}

	du.txPowerEditor.SetText(txPower)

	du.enabledBtn.Value = d.Enabled
	return du
}

func (du *DeviceUI) displayStatus() string {
	if !du.device.Enabled {
		return "Disabled"
	}
	return du.device.Status
}

// ─────────────────────────────────────────────────────────────
// Input pass
// ─────────────────────────────────────────────────────────────

func (du *DeviceUI) update(gtx layout.Context, gui *GUIState) {
	if du.expandBtn.Clicked(gtx) {
		du.expanded = !du.expanded
	}
	if du.beepBtn.Clicked(gtx) {
		du.beep(gui)
	}
	if du.requestInfoBtn.Clicked(gtx) {
		du.requestInfo(gui)
	}
	if du.applyScaleBtn.Clicked(gtx) {
		du.applyMotorScale(gui)
	}
	if du.applyTxPowerBtn.Clicked(gtx) {
		du.applyTxPower(gui)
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

func (du *DeviceUI) applyTxPower(gui *GUIState) {
	d := du.device

	if !d.ManagementAvailable {
		gui.console.append("TX power configuration is unavailable for " + d.ID)
		return
	}

	v, err := strconv.Atoi(strings.TrimSpace(du.txPowerEditor.Text()))
	if err != nil {
		gui.console.append("TX power must be a valid integer")
		return
	}

	switch v {
	case -8, -4, 0, 3, 4, 5, 6, 7, 8:
		// Valid.
	default:
		gui.console.append("TX power must be one of -8, -4, 0, 3, 4, 5, 6, 7, 8 dBm")
		return
	}

	if err := gui.store.SetDeviceTxPower(d.ID, v); err != nil {
		gui.console.append(fmt.Sprintf("Could not set TX power for %s: %v", d.ID, err))
		return
	}

	gui.console.append(fmt.Sprintf("Queued TX power %d dBm for %s", v, d.ID))
}

// ─────────────────────────────────────────────────────────────
// Device list management (UI goroutine only)
// ─────────────────────────────────────────────────────────────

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

func (gui *GUIState) counts() (online, total int) {
	for _, du := range gui.deviceUIs {
		total++
		if du.device.Enabled && du.device.Online {
			online++
		}
	}
	return
}

// ─────────────────────────────────────────────────────────────
// Drawing helpers
// ─────────────────────────────────────────────────────────────

func gap(w unit.Dp) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Spacer{Width: w}.Layout(gtx)
	}
}

func nop(gtx layout.Context) layout.Dimensions { return layout.Dimensions{} }

func rounded(gtx layout.Context, col color.NRGBA, radius unit.Dp) layout.Dimensions {
	sz := gtx.Constraints.Min
	paint.FillShape(gtx.Ops, col, clip.UniformRRect(image.Rectangle{Max: sz}, gtx.Dp(radius)).Op(gtx.Ops))
	return layout.Dimensions{Size: sz}
}

// fixed gives a widget a fixed-width cell and centers it in it.
func fixed(w unit.Dp, wd layout.Widget) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		px := gtx.Dp(w)
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = px, px
		return layout.Center.Layout(gtx, wd)
	}
}

// box gives a widget a fixed width and lets it fill the cell.
func box(w unit.Dp, wd layout.Widget) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		px := gtx.Dp(w)
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = px, px
		return wd(gtx)
	}
}

func label(th *material.Theme, text string, size unit.Sp, col color.NRGBA) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		l := material.Label(th, size, text)
		l.Color = col
		l.MaxLines = 1
		return l.Layout(gtx)
	}
}

func field(gtx layout.Context, th *material.Theme, ed *widget.Editor, hint string) layout.Dimensions {
	return layout.Background{}.Layout(gtx,
		func(gtx layout.Context) layout.Dimensions { return rounded(gtx, colField, 3) },
		func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: 2, Bottom: 2, Left: 4, Right: 4}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				e := material.Editor(th, ed, hint)
				e.Color = colText
				e.HintColor = colMuted
				return e.Layout(gtx)
			})
		})
}

func miniBtn(th *material.Theme, c *widget.Clickable, text string, dim bool) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		txt := colText
		if dim {
			txt = colMuted
		}
		return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
			return layout.Background{}.Layout(gtx,
				func(gtx layout.Context) layout.Dimensions { return rounded(gtx, colBtn, 3) },
				func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: 2, Bottom: 2, Left: 6, Right: 6}.Layout(gtx, label(th, text, 11, txt))
				})
		})
	}
}

func miniCheck(gtx layout.Context, b *widget.Bool) layout.Dimensions {
	return b.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.UniformInset(3).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			s := gtx.Dp(12)
			outer := image.Rect(0, 0, s, s)
			inner := image.Rect(1, 1, s-1, s-1)
			paint.FillShape(gtx.Ops, colMuted, clip.UniformRRect(outer, gtx.Dp(2)).Op(gtx.Ops))
			fill := colField
			if b.Value {
				fill = colAccent
			}
			paint.FillShape(gtx.Ops, fill, clip.UniformRRect(inner, gtx.Dp(1)).Op(gtx.Ops))
			return layout.Dimensions{Size: outer.Size()}
		})
	})
}

func statusDot(gtx layout.Context, col color.NRGBA) layout.Dimensions {
	d := gtx.Dp(9)
	paint.FillShape(gtx.Ops, col, clip.Ellipse{Max: image.Pt(d, d)}.Op(gtx.Ops))
	return layout.Dimensions{Size: image.Pt(d, d)}
}

// ─────────────────────────────────────────────────────────────
// Table
//
//   ● [x] Name ........ Event ............ Bat  >  [Beep] [×]
//         ID · Online                       (expanded only)
//         Battery 87% (4.01 V) · Motor 50%   [50]% [Set] [Refresh]
// ─────────────────────────────────────────────────────────────

const (
	colDotW  = 14
	colChkW  = 20
	colBattW = 30
	colExpW  = 22
	colBeepW = 40
	colRmW   = 22
)

func tableRow(gtx layout.Context, dot, chk, name, event, batt, expand, beep, remove layout.Widget) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(fixed(colDotW, dot)),
		layout.Rigid(fixed(colChkW, chk)),
		layout.Flexed(0.4, name),
		layout.Rigid(gap(4)),
		layout.Flexed(0.6, event),
		layout.Rigid(gap(4)),
		layout.Rigid(fixed(colBattW, batt)),
		layout.Rigid(fixed(colExpW, expand)),
		layout.Rigid(fixed(colBeepW, beep)),
		layout.Rigid(fixed(colRmW, remove)),
	)
}

func (gui *GUIState) layoutDevices(gtx layout.Context, th *material.Theme) layout.Dimensions {
	for _, du := range gui.deviceUIs {
		du.update(gtx, gui)
	}
	gui.pruneRemoved()

	header := func(gtx layout.Context) layout.Dimensions {
		hdr := func(s string) layout.Widget {
			return func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Left: 4}.Layout(gtx, label(th, s, 10, colMuted))
			}
		}
		return layout.Inset{Top: 2, Bottom: 1, Left: 8, Right: 8}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return tableRow(gtx, nop, nop, hdr("Name"), hdr("Event"), label(th, "Batt", 10, colMuted), nop, nop, nop)
		})
	}

	list := func(gtx layout.Context) layout.Dimensions {
		if len(gui.deviceUIs) == 0 {
			return layout.Inset{Top: 12, Left: 8}.Layout(gtx, label(th, "No devices yet. Press Scan.", 11, colMuted))
		}
		return material.List(th, &gui.devList).Layout(gtx, len(gui.deviceUIs),
			func(gtx layout.Context, i int) layout.Dimensions {
				return gui.deviceUIs[i].layout(gtx, th, i)
			})
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(header),
		layout.Flexed(1, list),
	)
}

func (du *DeviceUI) layout(gtx layout.Context, th *material.Theme, idx int) layout.Dimensions {
	bg := colRow
	if idx%2 == 1 {
		bg = colRowAlt
	}
	return layout.Background{}.Layout(gtx,
		func(gtx layout.Context) layout.Dimensions { return rounded(gtx, bg, 0) },
		func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: 2, Bottom: 2, Left: 8, Right: 8}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions { return du.layoutMainRow(gtx, th) }),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if !du.expanded {
							return layout.Dimensions{}
						}
						return du.layoutDetails(gtx, th)
					}),
				)
			})
		})
}

func (du *DeviceUI) layoutMainRow(gtx layout.Context, th *material.Theme) layout.Dimensions {
	col := getStatusColor(du.displayStatus())
	batt, battCol := du.batteryShort()
	arrow := ">"
	if du.expanded {
		arrow = "v"
	}
	return tableRow(gtx,
		func(gtx layout.Context) layout.Dimensions { return statusDot(gtx, col) },
		func(gtx layout.Context) layout.Dimensions { return miniCheck(gtx, &du.enabledBtn) },
		func(gtx layout.Context) layout.Dimensions { return field(gtx, th, &du.nameEditor, "Name") },
		func(gtx layout.Context) layout.Dimensions { return field(gtx, th, &du.eventEditor, "Event") },
		label(th, batt, 10, battCol),
		miniBtn(th, &du.expandBtn, arrow, false),
		miniBtn(th, &du.beepBtn, "Beep", !du.device.Online),
		miniBtn(th, &du.removeBtn, "×", false),
	)
}

func (du *DeviceUI) layoutDetails(gtx layout.Context, th *material.Theme) layout.Dimensions {
	d := du.device
	canConfigure := d.Online && d.ManagementAvailable
	canSetTxPower := canConfigure &&
		d.DeviceInfoValid &&
		d.DeviceInfo.HasRuntimeTxPower()

	return layout.Inset{Left: 34, Top: 1, Bottom: 2}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(label(th, du.displayStatus()+" · "+d.ID, 10, colMuted)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				flexChildren := []layout.FlexChild{
					// Motor strength
					layout.Rigid(box(38, func(gtx layout.Context) layout.Dimensions {
						return field(gtx, th, &du.motorScaleEditor, "0-100")
					})),
					layout.Rigid(gap(2)),
					layout.Rigid(label(th, "%", 10, colMuted)),
					layout.Rigid(gap(3)),
					layout.Rigid(miniBtn(th, &du.applyScaleBtn, "Set", false)),
				}

				if canSetTxPower {
					flexChildren = append(flexChildren,
						layout.Rigid(gap(8)),
						layout.Rigid(box(34, func(gtx layout.Context) layout.Dimensions {
							return field(gtx, th, &du.txPowerEditor, "-8..8")
						})),
						layout.Rigid(gap(2)),
						layout.Rigid(label(th, "dBm", 10, colMuted)),
						layout.Rigid(gap(3)),
						layout.Rigid(miniBtn(th, &du.applyTxPowerBtn, "Set", false)),
					)
				}

				// Refresh
				flexChildren = append(flexChildren,
					layout.Rigid(gap(4)),
					layout.Rigid(miniBtn(th, &du.requestInfoBtn, "Refresh", false)),
				)

				return layout.Flex{
					Axis:      layout.Horizontal,
					Alignment: layout.Middle,
				}.Layout(gtx, flexChildren...)
			}),
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (du *DeviceUI) batteryShort() (string, color.NRGBA) {
	d := du.device
	if !d.Online || !d.ManagementAvailable || !d.DeviceInfoValid {
		return "", colMuted
	}
	info := d.DeviceInfo
	if info.HasBattery() && info.BatteryKnown() {
		c := colText
		if info.BatteryPercent < 20 {
			c = colLow
		}
		return fmt.Sprintf("%d%%", info.BatteryPercent), c
	}
	return "--", colMuted
}

func (du *DeviceUI) infoText() string {
	d := du.device
	switch {
	case !d.Online:
		return "not connected"
	case !d.ManagementAvailable:
		return "legacy firmware: no battery/motor settings"
	case !d.DeviceInfoValid:
		return "waiting for device info"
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
	txPower := "--"
	if info.HasRuntimeTxPower() && info.TxPowerValid {
		txPower = fmt.Sprintf("%d dBm", info.TxPowerDBm)
	}
	return fmt.Sprintf("Battery %s · Motor %s · TX %s", battery, motor, txPower)
}
