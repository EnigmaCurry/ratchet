package shader

import (
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

func solid(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestFrameStats(t *testing.T) {
	img := solid(4, 2, color.NRGBA{0, 0, 0, 255})
	for x := 2; x < 4; x++ {
		for y := 0; y < 2; y++ {
			img.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
		}
	}
	s := FrameStats(img)
	if !near(s.AvgR, 0.5) || !near(s.AvgG, 0.5) || !near(s.AvgB, 0.5) || !near(s.NearBlack, 0.5) || !near(s.Contrast, 0.5) || !near(s.MinLuma, 0) || !near(s.MaxLuma, 1) {
		t.Fatalf("%+v", s)
	}
	red := FrameStats(solid(3, 3, color.NRGBA{255, 0, 0, 255}))
	if !near(red.AvgR, 1) || red.AvgG != 0 || red.NearBlack != 0 || red.Contrast != 0 {
		t.Fatalf("%+v", red)
	}
	if w := Warnings(red); len(w) != 1 || !strings.Contains(w[0], "flat") {
		t.Fatalf("warnings %v", w)
	}
	if w := Warnings(FrameStats(solid(3, 3, color.NRGBA{0, 0, 0, 255}))); len(w) != 1 || !strings.Contains(w[0], "black") {
		t.Fatalf("warnings %v", w)
	}
	if w := Warnings(s); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	if !strings.Contains(FormatStats(s), "near_black=50.0%") {
		t.Fatal(FormatStats(s))
	}
}

func TestMotion(t *testing.T) {
	a := solid(2, 2, color.NRGBA{10, 10, 10, 255})
	b := solid(2, 2, color.NRGBA{10, 10, 10, 255})
	c := solid(2, 2, color.NRGBA{200, 10, 10, 255})
	if MeanAbsDiff(a, b) != 0 || !near(MeanAbsDiff(a, c), 190.0/3/255) || MeanAbsDiff(a, solid(3, 2, color.NRGBA{})) != 1 {
		t.Fatal("MeanAbsDiff")
	}
	_, s := MotionSummary([]Frame{{Time: 0, Image: a}, {Time: 1, Image: b}})
	if !strings.Contains(s, "identical") {
		t.Fatal(s)
	}
	lines, s := MotionSummary([]Frame{{Time: 0, Image: a}, {Time: 1, Image: c}, {Time: 2, Image: a}})
	if !strings.Contains(s, "every frame differs") || len(lines) != 2 || !strings.Contains(lines[0], "t=0 -> t=1: differ") {
		t.Fatal(s, lines)
	}
	_, s = MotionSummary([]Frame{{Time: 0, Image: a}, {Time: 1, Image: b}, {Time: 2, Image: c}})
	if s != "1 of 2 consecutive pairs differ" {
		t.Fatal(s)
	}
	if MotionWord(0.001) != "nearly identical" {
		t.Fatal("tiny")
	}
	if _, s := MotionSummary([]Frame{{Image: a}}); s != "" {
		t.Fatal("one frame has no motion line")
	}
	r := Report([]Frame{{Time: 0.5, MS: 12, Image: a}, {Time: 1, MS: 3, Image: c}})
	if !strings.Contains(r, "t=0.5 (iFrame 30, drawn in 12 ms)") || !strings.Contains(r, "motion: every frame differs") {
		t.Fatal(r)
	}
}
