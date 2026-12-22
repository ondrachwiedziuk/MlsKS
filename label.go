package main

import (
	"image"
	"image/color"
	"image/draw"

	"github.com/skip2/go-qrcode"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// labelWidth is what the S1 printers can print: 384 dots, which is 48 mm.
const labelWidth = 384

var labelPalette = color.Palette{color.White, color.Black}

// drawLabel makes a black and white label: title, note, QR code and its address.
func drawLabel(c qrCode) (*image.Paletted, error) {
	q, err := qrcode.New(c.URL, qrcode.Medium)
	if err != nil {
		return nil, err
	}
	modules := q.Bitmap() // includes the quiet zone
	scale := labelWidth / len(modules)
	size := scale * len(modules)

	const titleBase, noteBase, qrTop = 46, 84, 92
	img := image.NewPaletted(image.Rect(0, 0, labelWidth, qrTop+size+24), labelPalette)
	if err := drawCentered(img, c.Title, gobold.TTF, 44, titleBase); err != nil {
		return nil, err
	}
	if err := drawCentered(img, c.Note, goregular.TTF, 28, noteBase); err != nil {
		return nil, err
	}
	left := (labelWidth - size) / 2
	for y, row := range modules {
		for x, dark := range row {
			if dark {
				r := image.Rect(x*scale, y*scale, (x+1)*scale, (y+1)*scale).Add(image.Pt(left, qrTop))
				draw.Draw(img, r, image.Black, image.Point{}, draw.Src)
			}
		}
	}
	return img, drawCentered(img, c.URL, goregular.TTF, 18, qrTop+size+12)
}

// drawCentered writes one line of text, smaller than asked if it would not fit.
func drawCentered(img *image.Paletted, text string, ttf []byte, size float64, baseline int) error {
	f, err := opentype.Parse(ttf)
	if err != nil {
		return err
	}
	const maxWidth = labelWidth - 16
	var face font.Face
	var width int
	for {
		if face, err = opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull}); err != nil {
			return err
		}
		width = font.MeasureString(face, text).Ceil()
		if width <= maxWidth || size <= 8 {
			break
		}
		size--
	}
	// The printer has no grey, so the smooth edges are cut at one half.
	grey := image.NewGray(img.Rect)
	d := font.Drawer{Dst: grey, Src: image.White, Face: face, Dot: fixed.P((labelWidth-width)/2, baseline)}
	d.DrawString(text)
	for i, v := range grey.Pix {
		if v >= 128 {
			img.Pix[i] = 1
		}
	}
	return nil
}
