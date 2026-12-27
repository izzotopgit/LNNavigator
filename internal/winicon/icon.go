// Package winicon sets and restores the host X11 terminal window's
// _NET_WM_ICON property while lnn is running, using pure Go without CGO.
package winicon

import (
	"bytes"
	"fmt"
	"image/color"
	"image/png"

	"github.com/izzotopgit/lnn/assets"
)

// encodeNetWMIcon converts one or more PNG images into the EWMH
// _NET_WM_ICON format: for each icon, width, height, and width*height
// non-premultiplied ARGB pixels packed as 32-bit CARDINAL values.
func encodeNetWMIcon(pngs ...[]byte) ([]uint32, error) {
	var out []uint32
	for _, raw := range pngs {
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("decode icon png: %w", err)
		}
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		if w <= 0 || h <= 0 {
			continue
		}
		out = append(out, uint32(w), uint32(h))
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				argb := uint32(c.A)<<24 | uint32(c.R)<<16 | uint32(c.G)<<8 | uint32(c.B)
				out = append(out, argb)
			}
		}
	}
	return out, nil
}

func defaultIconData() ([]uint32, error) {
	return encodeNetWMIcon(assets.Icon32PNG, assets.Icon48PNG)
}
