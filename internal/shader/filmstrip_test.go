package shader

import (
	"image/color"
	"testing"
)

func TestFilmLayout(t *testing.T) {
	for n, want := range map[int][2]int{0: {0, 0}, 1: {1, 1}, 3: {3, 1}, 4: {4, 1}, 5: {4, 2}, 8: {4, 2}, 9: {4, 3}, 16: {4, 4}} {
		c, r := FilmLayout(n)
		if c != want[0] || r != want[1] {
			t.Errorf("FilmLayout(%d) = %d,%d want %v", n, c, r, want)
		}
	}
}

func TestFilmstripPlacesFramesUnderLabels(t *testing.T) {
	const w, h = 40, 20
	cols := []color.NRGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}, {0, 255, 255, 255}}
	var frames []Frame
	for i, c := range cols {
		frames = append(frames, Frame{Time: float64(i) / 2, Image: solid(w, h, c)})
	}
	img := Filmstrip(frames)
	wantW := FilmGap + 4*(w+FilmGap)
	wantH := FilmGap + 2*(h+LabelHeight+FilmGap)
	if img.Bounds().Dx() != wantW || img.Bounds().Dy() != wantH {
		t.Fatalf("size %v, want %dx%d", img.Bounds(), wantW, wantH)
	}
	for i, c := range cols {
		o := CellOrigin(i, w, h, len(frames))
		if got := img.NRGBAAt(o.X+w/2, o.Y+LabelHeight+h/2); got != c {
			t.Errorf("frame %d centre = %v, want %v", i, got, c)
		}
		// The label bar holds white text on black.
		white := 0
		for y := o.Y; y < o.Y+LabelHeight; y++ {
			for x := o.X; x < o.X+w; x++ {
				if img.NRGBAAt(x, y) == labelInk {
					white++
				}
			}
		}
		if white == 0 {
			t.Errorf("frame %d has no label", i)
		}
	}
	if CellOrigin(4, w, h, 5).Y <= CellOrigin(3, w, h, 5).Y {
		t.Error("fifth frame should start a second row")
	}
	// Gaps keep the background colour.
	if img.NRGBAAt(1, 1) != filmBackground {
		t.Error("background")
	}
	for _, r := range "t=0123456789.-s" {
		if _, ok := glyphs[r]; !ok {
			t.Errorf("no glyph for %q", r)
		}
	}
}
