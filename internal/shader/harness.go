package shader

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"strings"
)

//go:embed harness.html
var harnessHTML string

const (
	configMarker = "@@CONFIG@@"
	resultOpen   = `<pre id="ratchet-shader-result">`
	frameOpen    = `<pre id="ratchet-shader-frame-%d">`
	resultClose  = `</pre>`
)

// harnessConfig is what the harness page reads (as base64 JSON, so nothing in
// the shader source can close a tag or forge the result element).
type harnessConfig struct {
	Fragment  string    `json:"fragment"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Times     []float64 `json:"times"`
	FrameRate float64   `json:"frameRate"`
}

// BuildPage returns the self-contained harness HTML that renders the wrapped
// fragment source at each time.
func BuildPage(fragment string, width, height int, times []float64) ([]byte, error) {
	if err := CheckDims(width, height); err != nil {
		return nil, err
	}
	if err := CheckBudget(width, height, len(times)); err != nil {
		return nil, err
	}
	for _, t := range times {
		if err := CheckTime(t); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(harnessConfig{Fragment: fragment, Width: width, Height: height, Times: times, FrameRate: FrameRate})
	if err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	return []byte(strings.Replace(harnessHTML, configMarker, enc, 1)), nil
}

// MaxOutputBytes bounds what the renderer may print for one call: the frames'
// RGB as base64, plus the echoed page and the result.
func MaxOutputBytes(width, height, frames int) int {
	px := width * height * 3 * frames
	return px*4/3 + 4*MaxSourceBytes + 2<<20
}

// Frame is one rendered moment, top row first.
type Frame struct {
	Time  float64
	MS    float64
	Image *image.NRGBA
}

// Result is the parsed outcome of one harness run.
type Result struct {
	Renderer   string
	Version    string
	Compiled   bool
	CompileLog string
	Linked     bool
	LinkLog    string
	OK         bool
	Stage      string
	Error      string
	Frames     []Frame
}

type harnessFrame struct {
	Time float64 `json:"time"`
	MS   float64 `json:"ms"`
}

type harnessOut struct {
	OK         bool           `json:"ok"`
	Renderer   string         `json:"renderer"`
	Version    string         `json:"version"`
	Compiled   bool           `json:"compiled"`
	CompileLog string         `json:"compileLog"`
	Linked     bool           `json:"linked"`
	LinkLog    string         `json:"linkLog"`
	Stage      string         `json:"stage"`
	Error      string         `json:"error"`
	Frames     []harnessFrame `json:"frames"`
}

// ParseResult extracts the harness result from Chromium's --dump-dom output.
// width and height are the requested frame size; frames of any other size are
// rejected.
func ParseResult(dump []byte, width, height int) (Result, error) {
	i := bytes.LastIndex(dump, []byte(resultOpen))
	if i < 0 {
		return Result{}, fmt.Errorf("the renderer printed no result (Chromium did not run the harness)")
	}
	rest := dump[i+len(resultOpen):]
	j := bytes.Index(rest, []byte(resultClose))
	if j < 0 {
		return Result{}, fmt.Errorf("the renderer's result is truncated")
	}
	raw, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(rest[:j])))
	if err != nil {
		return Result{}, fmt.Errorf("the renderer's result is not base64: %w", err)
	}
	var ho harnessOut
	if err := json.Unmarshal(raw, &ho); err != nil {
		return Result{}, fmt.Errorf("the renderer's result is not JSON: %w", err)
	}
	res := Result{
		Renderer:   ho.Renderer,
		Version:    ho.Version,
		Compiled:   ho.Compiled,
		CompileLog: ho.CompileLog,
		Linked:     ho.Linked,
		LinkLog:    ho.LinkLog,
		OK:         ho.OK,
		Stage:      ho.Stage,
		Error:      ho.Error,
	}
	want := width * height * 3
	for i, f := range ho.Frames {
		open := []byte(fmt.Sprintf(frameOpen, i))
		k := bytes.Index(dump, open)
		if k < 0 {
			return Result{}, fmt.Errorf("frame %d (t=%s) is missing from the renderer's output", i, FormatTime(f.Time))
		}
		body := dump[k+len(open):]
		e := bytes.Index(body, []byte(resultClose))
		if e < 0 {
			return Result{}, fmt.Errorf("frame %d is truncated", i)
		}
		px, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(body[:e])))
		if err != nil {
			return Result{}, fmt.Errorf("frame at t=%s is not base64: %w", FormatTime(f.Time), err)
		}
		if len(px) != want {
			return Result{}, fmt.Errorf("frame at t=%s has %d bytes, want %d", FormatTime(f.Time), len(px), want)
		}
		res.Frames = append(res.Frames, Frame{Time: f.Time, MS: f.MS, Image: flipRGB(px, width, height)})
	}
	return res, nil
}

// flipRGB turns WebGL's bottom-up RGB rows into a top-down opaque image.
func flipRGB(px []byte, w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		src := px[(h-1-y)*w*3 : (h-y)*w*3]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			dst[x*4] = src[x*3]
			dst[x*4+1] = src[x*3+1]
			dst[x*4+2] = src[x*3+2]
			dst[x*4+3] = 0xff
		}
	}
	return img
}
