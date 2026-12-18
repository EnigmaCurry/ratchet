package shader

import (
	"fmt"
	"image"
	"math"
	"strings"
)

// NearBlackLuma is the luma (0..1) under which a pixel counts as near black.
const NearBlackLuma = 0.05

// Stats summarises one frame for models without vision.
type Stats struct {
	AvgR, AvgG, AvgB float64 // mean of each channel, 0..1
	NearBlack        float64 // fraction of pixels with luma < NearBlackLuma
	Contrast         float64 // RMS contrast: standard deviation of luma, 0..0.5
	MinLuma, MaxLuma float64
}

func luma(r, g, b uint8) float64 {
	return (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 255
}

// FrameStats computes Stats over every pixel of img.
func FrameStats(img *image.NRGBA) Stats {
	b := img.Bounds()
	n := float64(b.Dx() * b.Dy())
	if n == 0 {
		return Stats{}
	}
	var sr, sg, sb, sl, sll float64
	var black int
	minL, maxL := 1.0, 0.0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row := img.Pix[(y-b.Min.Y)*img.Stride:]
		for x := 0; x < b.Dx(); x++ {
			r, g, bl := row[x*4], row[x*4+1], row[x*4+2]
			sr += float64(r)
			sg += float64(g)
			sb += float64(bl)
			l := luma(r, g, bl)
			sl += l
			sll += l * l
			if l < NearBlackLuma {
				black++
			}
			minL = math.Min(minL, l)
			maxL = math.Max(maxL, l)
		}
	}
	mean := sl / n
	variance := sll/n - mean*mean
	if variance < 0 {
		variance = 0
	}
	return Stats{
		AvgR:      sr / n / 255,
		AvgG:      sg / n / 255,
		AvgB:      sb / n / 255,
		NearBlack: float64(black) / n,
		Contrast:  math.Sqrt(variance),
		MinLuma:   minL,
		MaxLuma:   maxL,
	}
}

// MeanAbsDiff is the mean absolute difference of the RGB channels of two
// equally sized frames, 0..1. Frames of different sizes return 1.
func MeanAbsDiff(a, b *image.NRGBA) float64 {
	if a.Bounds().Size() != b.Bounds().Size() {
		return 1
	}
	w, h := a.Bounds().Dx(), a.Bounds().Dy()
	if w*h == 0 {
		return 0
	}
	var sum int64
	for y := 0; y < h; y++ {
		ra := a.Pix[y*a.Stride:]
		rb := b.Pix[y*b.Stride:]
		for x := 0; x < w*4; x++ {
			if x%4 == 3 {
				continue
			}
			d := int64(ra[x]) - int64(rb[x])
			if d < 0 {
				d = -d
			}
			sum += d
		}
	}
	return float64(sum) / float64(w*h*3) / 255
}

// Motion thresholds for the "frames differ / identical" hint.
const (
	identicalDiff = 0.0
	tinyDiff      = 0.002
)

// MotionWord describes the difference between two consecutive frames.
func MotionWord(d float64) string {
	switch {
	case d <= identicalDiff:
		return "identical"
	case d < tinyDiff:
		return "nearly identical"
	default:
		return "differ"
	}
}

// FormatStats renders one frame's statistics as one line of text.
func FormatStats(s Stats) string {
	return fmt.Sprintf("avg_rgb=(%.3f, %.3f, %.3f) near_black=%.1f%% contrast=%.3f luma=%.3f..%.3f",
		s.AvgR, s.AvgG, s.AvgB, s.NearBlack*100, s.Contrast, s.MinLuma, s.MaxLuma)
}

// Warnings returns plain hints about a frame that looks wrong.
func Warnings(s Stats) []string {
	var w []string
	switch {
	case s.NearBlack >= 0.999:
		w = append(w, "the frame is entirely (or almost entirely) black")
	case s.Contrast < 0.002 && s.MaxLuma-s.MinLuma < 0.01:
		w = append(w, "the frame is one flat colour")
	}
	return w
}

// MotionSummary describes a sequence of frames' consecutive differences.
func MotionSummary(frames []Frame) (lines []string, summary string) {
	if len(frames) < 2 {
		return nil, ""
	}
	moving := 0
	for i := 1; i < len(frames); i++ {
		d := MeanAbsDiff(frames[i-1].Image, frames[i].Image)
		word := MotionWord(d)
		if word == "differ" {
			moving++
		}
		lines = append(lines, fmt.Sprintf("t=%s -> t=%s: %s (mean abs diff %.4f)",
			FormatTime(frames[i-1].Time), FormatTime(frames[i].Time), word, d))
	}
	switch {
	case moving == 0:
		summary = "all frames are identical or nearly so: nothing visible moves over these times"
	case moving == len(frames)-1:
		summary = "every frame differs from the one before: the image is animated"
	default:
		summary = fmt.Sprintf("%d of %d consecutive pairs differ", moving, len(frames)-1)
	}
	return lines, summary
}

// Report formats the statistics of every frame (and motion, for several).
func Report(frames []Frame) string {
	var b strings.Builder
	for _, f := range frames {
		s := FrameStats(f.Image)
		fmt.Fprintf(&b, "t=%s (iFrame %d, drawn in %.0f ms): %s\n", FormatTime(f.Time), FrameIndex(f.Time), f.MS, FormatStats(s))
		for _, w := range Warnings(s) {
			fmt.Fprintf(&b, "  warning: %s\n", w)
		}
	}
	if lines, summary := MotionSummary(frames); summary != "" {
		b.WriteString("motion: " + summary + "\n")
		for _, l := range lines {
			b.WriteString("  " + l + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
