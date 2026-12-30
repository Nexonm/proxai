package main

import (
	"bytes"
	"image/png"
	"testing"
)

// macOS renders these as template images, so only alpha may distinguish
// their shapes and states. Catch opaque backgrounds, wrong scale and
// accidentally identical frames before building the bundle.
func TestMenuTemplateIcons(t *testing.T) {
	names := []string{"connected", "pinned", "off", "alert", "reconnecting", "reconnecting2"}
	seen := map[string]string{}
	for _, name := range names {
		data := icon(name)
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bounds := img.Bounds()
		if bounds.Dx() != 44 || bounds.Dy() != 44 {
			t.Fatalf("%s: unexpected size %v", name, bounds)
		}
		alpha := make([]byte, 0, 44*44)
		clear, solid := false, false
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				r, g, b, a := img.At(x, y).RGBA()
				if r != 0 || g != 0 || b != 0 {
					t.Fatalf("%s: not a monochrome black template at %d,%d", name, x, y)
				}
				alpha = append(alpha, byte(a>>8))
				clear = clear || a == 0
				solid = solid || a == 0xffff
			}
		}
		if !clear || !solid {
			t.Fatalf("%s: missing transparent background or solid mark", name)
		}
		if other, ok := seen[string(alpha)]; ok {
			t.Fatalf("%s and %s have identical template shapes", name, other)
		}
		seen[string(alpha)] = name
	}
}
