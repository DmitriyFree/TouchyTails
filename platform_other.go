//go:build !windows

package main

import (
	"gioui.org/app"
	"gioui.org/io/event"
	"gioui.org/io/system"
)

func (gui *GUIState) platformEvent(e event.Event) bool { return false }

// Best effort: minimize instead of a true hide.
func (gui *GUIState) hideWindow() {
	gui.window.Option(app.Minimized.Option())
	gui.visible.Store(false)
}

func (gui *GUIState) showWindow() {
	gui.window.Option(app.Windowed.Option())
	gui.window.Perform(system.ActionRaise)
	gui.visible.Store(true)
	gui.window.Invalidate()
}
