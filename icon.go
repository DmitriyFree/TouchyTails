package main

import (
	"bytes"
	_ "embed"
	"image"
	"sync"

	_ "github.com/biessek/golang-ico" // registers the "ico" decoder for image.Decode

	"gioui.org/layout"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
)

// icon.ico must sit next to main.go (same package folder).
//
//go:embed icon.ico
var iconICO []byte

// appIcon decodes the embedded ICO once. Returns nil if it can't be decoded.
var appIcon = sync.OnceValue(func() image.Image {
	img, _, err := image.Decode(bytes.NewReader(iconICO))
	if err != nil {
		return nil
	}
	return img
})

var iconOp = sync.OnceValue(func() *paint.ImageOp {
	img := appIcon()
	if img == nil {
		return nil
	}
	op := paint.NewImageOp(img)
	return &op
})

// layoutIcon draws the app icon as a square of the given size.
func layoutIcon(gtx layout.Context, size unit.Dp) layout.Dimensions {
	op := iconOp()
	if op == nil {
		return layout.Dimensions{}
	}
	px := gtx.Dp(size)
	gtx.Constraints = layout.Exact(image.Pt(px, px))
	return widget.Image{Src: *op, Fit: widget.Contain}.Layout(gtx)
}
