//go:build windows

package main

import (
	"syscall"

	"gioui.org/app"
	"gioui.org/io/event"
)

// Gio can minimize but cannot remove a window from the taskbar,
// so on Windows we hide/show the native window directly.

var (
	user32                  = syscall.NewLazyDLL("user32.dll")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

const (
	swHide    = 0
	swRestore = 9
)

// platformEvent captures the native window handle. Returns true if consumed.
func (gui *GUIState) platformEvent(e event.Event) bool {
	if v, ok := e.(app.Win32ViewEvent); ok {
		gui.hwnd.Store(v.HWND)
		return true
	}
	return false
}

func (gui *GUIState) hideWindow() {
	if h := gui.hwnd.Load(); h != 0 {
		procShowWindow.Call(h, swHide)
		gui.visible.Store(false)
	}
}

func (gui *GUIState) showWindow() {
	if h := gui.hwnd.Load(); h != 0 {
		procShowWindow.Call(h, swRestore)
		procSetForegroundWindow.Call(h)
		gui.visible.Store(true)
		gui.window.Invalidate()
	}
}
