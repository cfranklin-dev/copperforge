package store

import (
	"bytes"
	"image"
	"image/color/palette"
	"image/gif"
	"image/png"
)

// testPNG returns a valid PNG of w×h pixels followed by pad zero bytes
// (after the image end, to reach a size).
func testPNG(w, h, pad int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return append(b.Bytes(), make([]byte, pad)...)
}

func testGIF() []byte {
	var b bytes.Buffer
	_ = gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, 2, 2), palette.Plan9), nil)
	return b.Bytes()
}
