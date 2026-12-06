package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"runtime"
	"time"

	"fyne.io/systray"
)

// startTray runs the tray icon in its own goroutine.
// Left click toggles the window; the menu has Show/Hide and Quit.
// The tooltip shows how many enabled devices are online.
func (gui *GUIState) startTray() {
	go systray.Run(func() {
		systray.SetIcon(trayIcon())
		systray.SetTooltip("Touchy Tails")
		systray.SetOnTapped(gui.toggleWindow)

		mShow := systray.AddMenuItem("Show / hide", "")
		systray.AddSeparator()
		mQuit := systray.AddMenuItem("Quit", "")

		go func() {
			for {
				select {
				case <-mShow.ClickedCh:
					gui.toggleWindow()
				case <-mQuit.ClickedCh:
					systray.Quit()
					os.Exit(0)
				}
			}
		}()

		go func() {
			for range time.Tick(3 * time.Second) {
				on, total := 0, 0
				for _, d := range gui.store.All() {
					if !d.Enabled {
						continue
					}
					total++
					if d.Online {
						on++
					}
				}
				systray.SetTooltip(fmt.Sprintf("Touchy Tails: %d/%d online", on, total))
			}
		}()
	}, func() {})
}

// trayIcon uses the embedded icon.ico. Windows takes the ICO as-is; other
// platforms want PNG, so it is decoded and re-encoded. If anything fails it
// falls back to a generated dot.
func trayIcon() []byte {
	if runtime.GOOS == "windows" && len(iconICO) > 0 {
		return iconICO
	}
	if img := appIcon(); img != nil {
		var p bytes.Buffer
		if png.Encode(&p, img) == nil {
			return p.Bytes()
		}
	}
	return generatedIcon()
}

// generatedIcon draws a teal dot at runtime (fallback, no asset needed).
// Windows wants .ico, so the PNG is wrapped in a one-image ICO container.
func generatedIcon() []byte {
	const n = 32
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	c := color.NRGBA{0, 190, 160, 255}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			dx, dy := float64(x)-15.5, float64(y)-15.5
			if dx*dx+dy*dy <= 14*14 {
				img.SetNRGBA(x, y, c)
			}
		}
	}
	var p bytes.Buffer
	_ = png.Encode(&p, img)
	if runtime.GOOS != "windows" {
		return p.Bytes()
	}

	var ico bytes.Buffer
	le := binary.LittleEndian
	_ = binary.Write(&ico, le, []uint16{0, 1, 1})                 // reserved, type=icon, count
	ico.Write([]byte{n, n, 0, 0})                                 // w, h, palette, reserved
	_ = binary.Write(&ico, le, []uint16{1, 32})                   // planes, bpp
	_ = binary.Write(&ico, le, []uint32{uint32(p.Len()), 6 + 16}) // size, offset
	ico.Write(p.Bytes())
	return ico.Bytes()
}
