package shader

import (
	"image"
	"image/color"
	"image/draw"
)

// Filmstrip layout: frames left to right in rows of at most FilmColumns, each
// under a label bar that reads "t=<seconds>s".
const (
	FilmColumns = 4
	FilmGap     = 4 // pixels between and around cells
	labelScale  = 2 // font pixel size
	labelPad    = 3
	glyphW      = 5
	glyphH      = 7
)

// LabelHeight is the height of the label bar above each filmstrip frame.
const LabelHeight = glyphH*labelScale + 2*labelPad

var (
	filmBackground  = color.NRGBA{0x20, 0x20, 0x20, 0xff}
	labelBackground = color.NRGBA{0x00, 0x00, 0x00, 0xff}
	labelInk        = color.NRGBA{0xff, 0xff, 0xff, 0xff}
)

// FilmLayout returns the number of columns and rows for n frames.
func FilmLayout(n int) (cols, rows int) {
	if n <= 0 {
		return 0, 0
	}
	cols = n
	if cols > FilmColumns {
		cols = FilmColumns
	}
	rows = (n + cols - 1) / cols
	return cols, rows
}

// CellOrigin is the top-left corner of frame i's label bar in the filmstrip.
func CellOrigin(i, w, h, n int) image.Point {
	cols, _ := FilmLayout(n)
	c, r := i%cols, i/cols
	return image.Pt(FilmGap+c*(w+FilmGap), FilmGap+r*(h+LabelHeight+FilmGap))
}

// Filmstrip composes equally sized frames into one labelled image.
func Filmstrip(frames []Frame) *image.NRGBA {
	if len(frames) == 0 {
		return image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}
	w, h := frames[0].Image.Bounds().Dx(), frames[0].Image.Bounds().Dy()
	cols, rows := FilmLayout(len(frames))
	out := image.NewNRGBA(image.Rect(0, 0, FilmGap+cols*(w+FilmGap), FilmGap+rows*(h+LabelHeight+FilmGap)))
	draw.Draw(out, out.Bounds(), &image.Uniform{filmBackground}, image.Point{}, draw.Src)
	for i, f := range frames {
		o := CellOrigin(i, w, h, len(frames))
		bar := image.Rect(o.X, o.Y, o.X+w, o.Y+LabelHeight)
		draw.Draw(out, bar, &image.Uniform{labelBackground}, image.Point{}, draw.Src)
		drawText(out, o.X+labelPad, o.Y+labelPad, "t="+FormatTime(f.Time)+"s", bar)
		dst := image.Rect(o.X, o.Y+LabelHeight, o.X+w, o.Y+LabelHeight+h)
		draw.Draw(out, dst, f.Image, f.Image.Bounds().Min, draw.Src)
	}
	return out
}

// glyphs is a 5x7 bitmap font for the characters a time label uses.
var glyphs = map[rune][glyphH]string{
	'0': {".###.", "#...#", "#..##", "#.#.#", "##..#", "#...#", ".###."},
	'1': {"..#..", ".##..", "..#..", "..#..", "..#..", "..#..", ".###."},
	'2': {".###.", "#...#", "....#", "...#.", "..#..", ".#...", "#####"},
	'3': {"#####", "...#.", "..#..", "...#.", "....#", "#...#", ".###."},
	'4': {"...#.", "..##.", ".#.#.", "#..#.", "#####", "...#.", "...#."},
	'5': {"#####", "#....", "####.", "....#", "....#", "#...#", ".###."},
	'6': {"..##.", ".#...", "#....", "####.", "#...#", "#...#", ".###."},
	'7': {"#####", "....#", "...#.", "..#..", ".#...", ".#...", ".#..."},
	'8': {".###.", "#...#", "#...#", ".###.", "#...#", "#...#", ".###."},
	'9': {".###.", "#...#", "#...#", ".####", "....#", "...#.", ".##.."},
	'.': {".....", ".....", ".....", ".....", ".....", ".##..", ".##.."},
	'-': {".....", ".....", ".....", "#####", ".....", ".....", "....."},
	'=': {".....", ".....", "#####", ".....", "#####", ".....", "....."},
	't': {".#...", ".#...", "####.", ".#...", ".#...", ".#..#", "..##."},
	's': {".....", ".....", ".####", "#....", ".###.", "....#", "####."},
}

// drawText draws s at (x, y) with the bitmap font, clipped to clip.
func drawText(img *image.NRGBA, x, y int, s string, clip image.Rectangle) {
	for _, r := range s {
		g, ok := glyphs[r]
		if ok {
			for gy := 0; gy < glyphH; gy++ {
				for gx := 0; gx < glyphW; gx++ {
					if g[gy][gx] != '#' {
						continue
					}
					for dy := 0; dy < labelScale; dy++ {
						for dx := 0; dx < labelScale; dx++ {
							p := image.Pt(x+gx*labelScale+dx, y+gy*labelScale+dy)
							if p.In(clip) {
								img.SetNRGBA(p.X, p.Y, labelInk)
							}
						}
					}
				}
			}
		}
		x += (glyphW + 1) * labelScale
	}
}
