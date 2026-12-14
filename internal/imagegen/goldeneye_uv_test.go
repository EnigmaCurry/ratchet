package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Test helpers.
// ---------------------------------------------------------------------------

func testFillRect(img *image.RGBA, size int, u0, u1, v0, v1 float64, c rgbf) {
	x0 := int(u0 * float64(size))
	x1 := int(u1 * float64(size))
	y0 := int(v0 * float64(size))
	y1 := int(v1 * float64(size))
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 >= size {
		x1 = size - 1
	}
	if y1 >= size {
		y1 = size - 1
	}
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}
}

func testShadeEllipse(img *image.RGBA, size int, u0, v0, rx, ry, amount float64) {
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		dy := (v - v0) / ry
		for x := 0; x < size; x++ {
			u := float64(x) / float64(size-1)
			dx := (u - u0) / rx
			d := dx*dx + dy*dy
			if d < 1 {
				f := amount * (1 - d)
				c := img.RGBAAt(x, y)
				img.SetRGBA(x, y, color.RGBA{
					R: uint8(math.Max(0, float64(c.R)-f*float64(c.R))),
					G: uint8(math.Max(0, float64(c.G)-f*float64(c.G))),
					B: uint8(math.Max(0, float64(c.B)-f*float64(c.B))),
					A: 255,
				})
			}
		}
	}
}

func testDrawEye(img *image.RGBA, size int, cu, cv float64, sclera, iris, pupil rgbf) {
	rx, ry := 0.052, 0.026
	for y := int((cv - ry) * float64(size)); y <= int((cv+ry)*float64(size)); y++ {
		v := float64(y) / float64(size-1)
		dy := (v - cv) / ry
		for x := int((cu - rx) * float64(size)); x <= int((cu+rx)*float64(size)); x++ {
			u := float64(x) / float64(size-1)
			dx := (u - cu) / rx
			if dx*dx+dy*dy <= 1 {
				img.SetRGBA(x, y, sclera.rgba())
			}
		}
	}
	drawCircle(cu, cv, 0.021, iris, img, size)
	drawCircle(cu, cv, 0.0095, pupil, img, size)
}

func testCollarTop(u float64) float64 {
	du := math.Abs(u - 0.5)
	switch {
	case du <= 0.08:
		return 0.74
	case du >= 0.20:
		return 0.64
	default:
		return 0.74 - (du-0.08)/(0.20-0.08)*(0.74-0.64)
	}
}

// buildShiftedCollaredPelt builds a 1024x1024 misaligned face pelt mimicking
// OpenAI's failure mode: eyes at v≈0.304 (narrower at u 0.428/0.572), mouth at
// v≈0.466, chin at v≈0.575, hairline≈0.155, and a pitch-black + gold collar
// covering v≈0.64 (sides) / 0.74 (center) down to the bottom.
func buildShiftedCollaredPelt(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	skinTop := hexRGB("#dcb094")
	skinMid := hexRGB("#c79779")
	skinNeck := hexRGB("#b38266")
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		var c rgbf
		if v < 0.5 {
			c = lerpRGB(skinTop, skinMid, v/0.5)
		} else {
			c = lerpRGB(skinMid, skinNeck, (v-0.5)/0.5)
		}
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}

	hair := hexRGB("#463429")
	testFillRect(img, size, 0.30, 0.70, 0.00, 0.155, hair)
	testFillRect(img, size, 0.00, 0.16, 0.00, 0.50, hair)
	testFillRect(img, size, 0.84, 1.00, 0.00, 0.50, hair)
	testFillRect(img, size, 0.245, 0.278, 0.155, 0.40, hair)
	testFillRect(img, size, 0.722, 0.755, 0.155, 0.40, hair)

	brow := hexRGB("#3b2b22")
	testFillRect(img, size, 0.350, 0.440, 0.260, 0.285, brow)
	testFillRect(img, size, 0.560, 0.650, 0.260, 0.285, brow)

	sclera := hexRGB("#eceae4")
	iris := hexRGB("#4a7d8f")
	pupil := hexRGB("#14181f")
	testDrawEye(img, size, 0.428, 0.304, sclera, iris, pupil)
	testDrawEye(img, size, 0.572, 0.304, sclera, iris, pupil)

	testShadeEllipse(img, size, 0.500, 0.392, 0.050, 0.030, 0.16)
	testShadeEllipse(img, size, 0.462, 0.405, 0.022, 0.012, 0.30)
	testShadeEllipse(img, size, 0.538, 0.405, 0.022, 0.012, 0.30)

	lipUpper := hexRGB("#a1655c")
	lipLower := hexRGB("#b6776d")
	seam := hexRGB("#2d1513")
	testFillRect(img, size, 0.408, 0.592, 0.432, 0.466, lipUpper)
	testFillRect(img, size, 0.408, 0.592, 0.466, 0.501, lipLower)
	testFillRect(img, size, 0.408, 0.592, 0.464, 0.468, seam)

	testShadeEllipse(img, size, 0.500, 0.575, 0.110, 0.015, 0.12)

	// Side pelt ears (so EarsPresent == true).
	earFold := hexRGB("#9a6f56")
	testFillRect(img, size, 0.155, 0.255, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.185, 0.220, 0.410, 0.550, earFold)
	testFillRect(img, size, 0.745, 0.845, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.780, 0.815, 0.410, 0.550, earFold)

	// Collar: black + gold, center top 0.74 / side top 0.64.
	black := hexRGB("#101010")
	gold := hexRGB("#d4a017")
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		for x := 0; x < size; x++ {
			u := float64(x) / float64(size-1)
			top := testCollarTop(u)
			if v < top {
				continue
			}
			if v >= top+0.05 && v <= top+0.11 {
				img.SetRGBA(x, y, gold.rgba())
			} else {
				img.SetRGBA(x, y, black.rgba())
			}
		}
	}
	return img
}

func encodeTestPNG(img *image.RGBA) []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func decodeTestPNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode output PNG: %v", err)
	}
	return img
}

func pxAt(img image.Image, u, v float64) color.RGBA {
	b := img.Bounds()
	x := b.Min.X + int(u*float64(b.Dx()))
	y := b.Min.Y + int(v*float64(b.Dy()))
	if x >= b.Max.X {
		x = b.Max.X - 1
	}
	if y >= b.Max.Y {
		y = b.Max.Y - 1
	}
	r, g, bl, _ := img.At(x, y).RGBA()
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), 255}
}

func lumAt(img image.Image, u, v float64) float64 {
	c := pxAt(img, u, v)
	return 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
}

// ---------------------------------------------------------------------------
// Template renderer test.
// ---------------------------------------------------------------------------

func TestRenderGoldeneyeUVTemplatePNG(t *testing.T) {
	raw, err := RenderGoldeneyeUVTemplatePNG(1024)
	if err != nil {
		t.Fatalf("RenderGoldeneyeUVTemplatePNG: %v", err)
	}
	img := decodeTestPNG(t, raw)
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 1024 {
		t.Fatalf("size = %dx%d, want 1024x1024", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// Eye iris (blue-gray) at (0.393, 0.445); center is the dark pupil/iris.
	c := pxAt(img, 0.393, 0.445)
	if lumAt(img, 0.393, 0.445) > 150 {
		t.Fatalf("eye center too bright: %+v", c)
	}
	irisRing := pxAt(img, 0.393+0.016, 0.445)
	if float64(irisRing.G) <= float64(irisRing.R) || float64(irisRing.B) <= float64(irisRing.R) {
		t.Fatalf("iris ring not blue-gray: %+v", irisRing)
	}

	// Dark lip seam at (0.500, 0.680).
	if lumAt(img, 0.500, 0.680) > 80 {
		t.Fatalf("lip seam not dark: %+v", pxAt(img, 0.500, 0.680))
	}

	// Bare neck skin (not dark collar) across v 0.85..0.98.
	for _, u := range []float64{0.20, 0.50, 0.80} {
		for v := 0.85; v <= 0.98; v += 0.01 {
			c := pxAt(img, u, v)
			if c.R < 90 || lumAt(img, u, v) < 60 {
				t.Fatalf("neck not bare warm skin at (%.2f, %.2f): %+v", u, v, c)
			}
		}
	}

	// Hair crown at (0.500, 0.12).
	c = pxAt(img, 0.500, 0.12)
	if c.R > 100 {
		t.Fatalf("hair crown not dark: %+v", c)
	}
}

func TestRenderGoldeneyeTorsoUVTemplatePNG(t *testing.T) {
	raw, err := RenderGoldeneyeTorsoUVTemplatePNG(1024)
	if err != nil {
		t.Fatalf("RenderGoldeneyeTorsoUVTemplatePNG: %v", err)
	}
	img := decodeTestPNG(t, raw)
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 1024 {
		t.Fatalf("size = %dx%d, want 1024x1024", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// Collar strip (u 0.06..0.94, v 0..0.30) is dark cloth, not bare skin.
	c := pxAt(img, 0.50, 0.15)
	if lumAt(img, 0.50, 0.15) > 90 {
		t.Fatalf("collar strip not dark: %+v", c)
	}
	// Top collar rim highlight is brighter than the collar body.
	if lumAt(img, 0.50, 0.021) <= lumAt(img, 0.50, 0.15) {
		t.Fatalf("collar rim not highlighted: rim=%.0f body=%.0f", lumAt(img, 0.50, 0.021), lumAt(img, 0.50, 0.15))
	}
	// Collar-to-shoulder seam at v = 0.28 is darker than the collar above it.
	if lumAt(img, 0.50, 0.279) >= lumAt(img, 0.50, 0.26) {
		t.Fatalf("collar seam not dark: seam=%.0f above=%.0f", lumAt(img, 0.50, 0.279), lumAt(img, 0.50, 0.26))
	}

	// Front undershirt V-panel (u 0.34..0.66, v 0.30..0.78) is lighter than the
	// dark outer coat lapels beside it.
	if lumAt(img, 0.50, 0.55) <= lumAt(img, 0.20, 0.55) {
		t.Fatalf("undershirt panel not lighter than coat lapel: panel=%.0f lapel=%.0f", lumAt(img, 0.50, 0.55), lumAt(img, 0.20, 0.55))
	}

	// Outer lapels (u < 0.34 / u > 0.66) are dark coat cloth to the bottom edge.
	for _, u := range []float64{0.15, 0.85} {
		for _, v := range []float64{0.55, 0.80, 0.95} {
			if lumAt(img, u, v) > 100 {
				t.Fatalf("lapel at (%.2f, %.2f) not dark coat: %+v", u, v, pxAt(img, u, v))
			}
		}
	}

	// No bare skin / no face anywhere: the whole atlas is dark cloth tones.
	for _, u := range []float64{0.10, 0.30, 0.50, 0.70, 0.90} {
		for _, v := range []float64{0.10, 0.40, 0.60, 0.90} {
			if lumAt(img, u, v) > 130 {
				t.Fatalf("torso template too bright (face/skin leak?) at (%.2f, %.2f): %+v", u, v, pxAt(img, u, v))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Alignment test (vision + heuristic).
// ---------------------------------------------------------------------------

func assertAlignedGoldeneyeOutput(t *testing.T, raw []byte) {
	t.Helper()
	img := decodeTestPNG(t, raw)
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 1024 {
		t.Fatalf("output size = %dx%d, want 1024x1024", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// Eyes land around u ≈ 0.393 / 0.607 and v ∈ [0.425..0.465].
	leftEyeV := darkestV(img, 0.393, 0.40, 0.49)
	rightEyeV := darkestV(img, 0.607, 0.40, 0.49)
	if leftEyeV < 0.425 || leftEyeV > 0.465 {
		t.Fatalf("left eye v = %.3f, want [0.425..0.465]", leftEyeV)
	}
	if rightEyeV < 0.425 || rightEyeV > 0.465 {
		t.Fatalf("right eye v = %.3f, want [0.425..0.465]", rightEyeV)
	}

	// The forehead at v = 0.304 is now smooth forehead skin, NOT eyes.
	for _, u := range []float64{0.393, 0.500, 0.607} {
		if lumAt(img, u, 0.304) < 120 {
			t.Fatalf("forehead at (%.3f, 0.304) is dark (eye remnant): %+v", u, pxAt(img, u, 0.304))
		}
	}

	// Lip parting seam lands at v ∈ [0.665..0.695].
	mouthV := darkestV(img, 0.500, 0.63, 0.72)
	if mouthV < 0.665 || mouthV > 0.695 {
		t.Fatalf("mouth seam v = %.3f, want [0.665..0.695]", mouthV)
	}

	// Bottom neck band v ∈ [0.82..0.98] across center and sides is warm bare
	// skin with zero black #101010 collar pixels.
	for u := 0.0; u <= 1.0; u += 0.02 {
		for v := 0.82; v <= 0.98; v += 0.02 {
			c := pxAt(img, u, v)
			if c.R <= 25 && c.G <= 25 && c.B <= 25 {
				t.Fatalf("black collar pixel remains at (%.2f, %.2f): %+v", u, v, c)
			}
		}
	}
	for _, u := range []float64{0.10, 0.50, 0.90} {
		for _, v := range []float64{0.85, 0.92, 0.97} {
			c := pxAt(img, u, v)
			if c.R <= 90 {
				t.Fatalf("neck skin too dark at (%.2f, %.2f): %+v", u, v, c)
			}
		}
	}

	// Rear seam pixels at u = 0.075 and u = 0.925 match identically.
	for _, v := range []float64{0.30, 0.50, 0.70, 0.90} {
		l := pxAt(img, 0.075, v)
		r := pxAt(img, 0.925, v)
		if l != r {
			t.Fatalf("rear seam mismatch at v=%.2f: %+v != %+v", v, l, r)
		}
	}
}

// darkestV returns the v (normalized) of the darkest pixel along column u within [vLo, vHi].
func darkestV(img image.Image, u, vLo, vHi float64) float64 {
	bestV := vLo
	bestLum := math.Inf(1)
	for v := vLo; v <= vHi; v += 0.002 {
		l := lumAt(img, u, v)
		if l < bestLum {
			bestLum = l
			bestV = v
		}
	}
	return bestV
}

// ---------------------------------------------------------------------------
// Regression tests for the four visual-distortion bugs.
// ---------------------------------------------------------------------------

func TestGoldeneyeUVNoNoseStretchAndNeckTexture(t *testing.T) {
	pelt := buildShiftedCollaredPelt(1024)
	res, err := AlignGoldeneyeUVTexture(context.Background(), encodeTestPNG(pelt), GoldeneyeAlignOptions{OutSize: 1024})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture: %v", err)
	}
	lm := res.Landmarks

	// Bug A1: the inner canthi must never pinch the nose bridge more than 1.6×.
	maxLeftInner := lm.LeftEyeU + 0.62*(lm.CenterU-lm.LeftEyeU)
	if lm.LeftEyeInnerU > maxLeftInner {
		t.Fatalf("nose bridge stretched: LeftEyeInnerU=%.4f > %.4f (CenterU=%.4f LeftEyeU=%.4f)",
			lm.LeftEyeInnerU, maxLeftInner, lm.CenterU, lm.LeftEyeU)
	}
	minRightInner := lm.RightEyeU - 0.62*(lm.RightEyeU-lm.CenterU)
	if lm.RightEyeInnerU < minRightInner {
		t.Fatalf("nose bridge stretched: RightEyeInnerU=%.4f < %.4f (CenterU=%.4f RightEyeU=%.4f)",
			lm.RightEyeInnerU, minRightInner, lm.CenterU, lm.RightEyeU)
	}

	img := decodeTestPNG(t, res.PNG)

	// Bug A4: neck rows v=0.85..0.98 must have zero dark collar pixels and
	// non-zero vertical texture variance (not identical 1D barcode rows).
	var neckLums []float64
	for u := 0.05; u <= 0.95; u += 0.02 {
		for v := 0.85; v <= 0.98; v += 0.01 {
			c := pxAt(img, u, v)
			if c.R <= 25 && c.G <= 25 && c.B <= 25 {
				t.Fatalf("dark collar pixel remains at (%.2f, %.2f): %+v", u, v, c)
			}
			neckLums = append(neckLums, lumAt(img, u, v))
		}
	}
	if variance(neckLums) <= 0 {
		t.Fatalf("neck region has zero vertical texture variance (barcode rows)")
	}

	// Also verify against the real OpenAI-generated misaligned texture when it is
	// present on this machine; otherwise skip gracefully.
	if raw := readOptionalScratchGoldeneye(t); raw != nil {
		res2, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{OutSize: 1024})
		if err != nil {
			t.Fatalf("AlignGoldeneyeUVTexture (real texture): %v", err)
		}
		lm2 := res2.Landmarks
		if lm2.LeftEyeInnerU > lm2.LeftEyeU+0.62*(lm2.CenterU-lm2.LeftEyeU) {
			t.Fatalf("real texture nose bridge stretched: LeftEyeInnerU=%.4f", lm2.LeftEyeInnerU)
		}
	}
}

// variance returns the population variance of xs.
func variance(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	mean := sum / float64(len(xs))
	var ss float64
	for _, x := range xs {
		d := x - mean
		ss += d * d
	}
	return ss / float64(len(xs))
}

// readOptionalScratchGoldeneye loads the user's real misaligned texture from the
// agent scratch directory when present, returning nil otherwise (so the test
// skips gracefully on machines without that path).
func readOptionalScratchGoldeneye(t *testing.T) []byte {
	t.Helper()
	const p = "/home/ryan/.local/share/mjolnir/workers/b36d1ce3a5ee8b7e2cf9670b704959c8/profile/antigravity-cli/brain/2be62ce1-b2ae-4934-b6b6-2154986c4ccb/scratch/goldeneye-raw-generated.png"
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return raw
}

func TestAlignGoldeneyeUVTextureShiftedAndCollaredPelt(t *testing.T) {
	pelt := buildShiftedCollaredPelt(1024)
	raw := encodeTestPNG(pelt)

	// (a) Mock OpenAI /chat/completions vision server.
	visionRT := &mockVisionRT{t: t, resp: shiftedCollaredVisionJSON()}
	httpc := &http.Client{Transport: visionRT}
	res, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{
		OpenAIBaseURL: "https://api.openai.com/v1",
		OpenAIAPIKey:  "sk-test",
		HTTPClient:    httpc,
		OutSize:       1024,
	})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture (vision): %v", err)
	}
	if res.Method != "vision" {
		t.Fatalf("method = %q, want vision", res.Method)
	}
	if !visionRT.receivedRulerPNG() {
		t.Fatalf("vision server did not receive the numbered ruler PNG")
	}
	assertAlignedGoldeneyeOutput(t, res.PNG)

	// (b) Zero vision endpoints: pure-Go heuristic fallback.
	res2, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{OutSize: 1024})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture (heuristic): %v", err)
	}
	if res2.Method != "heuristic" {
		t.Fatalf("method = %q, want heuristic", res2.Method)
	}
	assertAlignedGoldeneyeOutput(t, res2.PNG)
}

// mockVisionRT intercepts the OpenAI /chat/completions call and validates the
// numbered ruler PNG was sent.
type mockVisionRT struct {
	t         *testing.T
	resp      string
	mu        sync.Mutex
	got       bool
	detail    string
	detailSet bool
}

func (m *mockVisionRT) receivedRulerPNG() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.got
}

func (m *mockVisionRT) imageDetail() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.detail, m.detailSet
}

func (m *mockVisionRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.Contains(req.URL.Path, "chat/completions") {
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("not found"))}, nil
	}
	var body struct {
		Model    string `json:"model"`
		Messages []struct {
			Content []struct {
				Type     string `json:"type"`
				ImageURL *struct {
					URL    string `json:"url"`
					Detail string `json:"detail"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		m.t.Fatalf("decode vision request: %v", err)
	}
	found := false
	for _, msg := range body.Messages {
		for _, part := range msg.Content {
			if part.Type != "image_url" || part.ImageURL == nil {
				continue
			}
			u := part.ImageURL.URL
			if !strings.HasPrefix(u, "data:image/png;base64,") {
				short := u
				if len(short) > 40 {
					short = short[:40]
				}
				m.t.Fatalf("image_url is not a PNG data URL: %s", short)
			}
			b64 := strings.TrimPrefix(u, "data:image/png;base64,")
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				m.t.Fatalf("decode ruler base64: %v", err)
			}
			if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
				m.t.Fatalf("ruler PNG invalid: %v", err)
			}
			m.mu.Lock()
			m.detail = part.ImageURL.Detail
			m.detailSet = true
			m.mu.Unlock()
			found = true
		}
	}
	if !found {
		m.t.Fatalf("vision request had no image_url part")
	}
	m.mu.Lock()
	m.got = true
	m.mu.Unlock()

	header := http.Header{"Content-Type": []string{"application/json"}}
	return &http.Response{
		StatusCode: 200,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(m.resp)),
		Request:    req,
	}, nil
}

func shiftedCollaredVisionJSON() string {
	inner, _ := json.Marshal(map[string]any{
		"pelt_left_u": 0, "pelt_right_u": 100,
		"left_ear_u": 20.5, "right_ear_u": 79.5, "ears_present": true,
		"left_eye_outer_u": 37.6, "left_eye_u": 42.8, "left_eye_inner_u": 48.0, "center_u": 50,
		"right_eye_inner_u": 52.0, "right_eye_u": 57.2, "right_eye_outer_u": 62.4,
		"mouth_left_u": 40.8, "mouth_right_u": 59.2,
		"hair_top_v": 1.5, "hairline_v": 15.5, "brow_v": 27.2,
		"eye_top_v": 28.8, "eye_v": 30.4, "eye_bottom_v": 32.0,
		"nose_tip_v": 39.2, "upper_lip_top_v": 43.2, "mouth_v": 46.6, "lower_lip_bottom_v": 50.1,
		"chin_v": 57.5, "neck_skin_end_center_v": 72, "ear_top_v": 28.4, "ear_bottom_v": 43.2,
		"neck_skin_end_side_v": 62,
	})
	resp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": string(inner)}},
		},
	})
	return string(resp)
}

// ---------------------------------------------------------------------------
// Canonical bearded/stubble pelt (d.ry failure mode) + idempotence regression.
// ---------------------------------------------------------------------------

// buildCanonicalBeardedPelt builds a 1024x1024 canonical-proportioned face pelt
// reproducing the d.ry failure mode: eyes at v=0.440, two pitch-black nostrils
// at v=0.580, dark 5-o'clock mustache/beard stubble across v=0.60..0.84, rosy
// closed lips at v=0.650..0.715 with a parting seam at v=0.682, and bare neck
// skin all the way to v=1.00 (no collar).
func buildCanonicalBeardedPelt(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	skinTop := hexRGB("#dcb094")
	skinMid := hexRGB("#c79779")
	skinNeck := hexRGB("#b38266")
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		var c rgbf
		if v < 0.5 {
			c = lerpRGB(skinTop, skinMid, v/0.5)
		} else {
			c = lerpRGB(skinMid, skinNeck, (v-0.5)/0.5)
		}
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}

	hair := hexRGB("#463429")
	testFillRect(img, size, 0.30, 0.70, 0.00, 0.250, hair)    // frontal crown
	testFillRect(img, size, 0.245, 0.278, 0.250, 0.485, hair) // left sideburn
	testFillRect(img, size, 0.722, 0.755, 0.250, 0.485, hair) // right sideburn
	testFillRect(img, size, 0.00, 0.158, 0.00, 0.625, hair)   // rear occiput
	testFillRect(img, size, 0.842, 1.00, 0.00, 0.625, hair)   // rear occiput

	brow := hexRGB("#3b2b22")
	testFillRect(img, size, 0.328, 0.444, 0.348, 0.380, brow)
	testFillRect(img, size, 0.556, 0.672, 0.348, 0.380, brow)

	sclera := hexRGB("#eceae4")
	iris := hexRGB("#617d89")
	pupil := hexRGB("#14181f")
	testDrawEye(img, size, 0.393, 0.440, sclera, iris, pupil)
	testDrawEye(img, size, 0.607, 0.440, sclera, iris, pupil)

	// Sub-nasal shadow (nose tip) just above the nostrils.
	testShadeEllipse(img, size, 0.500, 0.558, 0.06, 0.035, 0.10)
	// Two pitch-black nostrils with a bright columella between them.
	nostril := hexRGB("#120c09")
	drawCircle(0.468, 0.580, 0.012, nostril, img, size)
	drawCircle(0.532, 0.580, 0.012, nostril, img, size)
	testFillRect(img, size, 0.494, 0.506, 0.572, 0.588, skinTop)

	// Dark 5-o'clock mustache & beard stubble (darker than forehead skin so the
	// old top-down detectNeckEnd would have fired at v≈0.62).
	stubble := hexRGB("#5a4034")
	testFillRect(img, size, 0.38, 0.62, 0.60, 0.84, stubble)

	// Rosy closed lips on top of the stubble, with a dark parting seam.
	lipUpper := hexRGB("#a1655c")
	lipLower := hexRGB("#b6776d")
	seam := hexRGB("#2d1513")
	testFillRect(img, size, 0.408, 0.592, 0.650, 0.680, lipUpper)
	testFillRect(img, size, 0.408, 0.592, 0.680, 0.685, seam)
	testFillRect(img, size, 0.408, 0.592, 0.685, 0.715, lipLower)

	// Subtle chin crease.
	testShadeEllipse(img, size, 0.500, 0.798, 0.10, 0.015, 0.08)

	// Side pelt ears (so EarsPresent == true and the side warp stays sane).
	earFold := hexRGB("#9a6f56")
	testFillRect(img, size, 0.155, 0.255, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.185, 0.220, 0.410, 0.550, earFold)
	testFillRect(img, size, 0.745, 0.845, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.780, 0.815, 0.410, 0.550, earFold)

	return img
}

func TestAlignCanonicalBeardedStubbleFaceAndIdempotence(t *testing.T) {
	pelt := buildCanonicalBeardedPelt(1024)
	raw := encodeTestPNG(pelt)

	res, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{OutSize: 1024})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture (bearded canonical): %v", err)
	}
	if res.Method != "heuristic" {
		t.Fatalf("method = %q, want heuristic", res.Method)
	}
	lm := res.Landmarks

	if lm.NeckSkinEndV < 0.95 {
		t.Fatalf("NeckSkinEndV = %.3f, want >= 0.95 (must NOT stop at mustache/lips)", lm.NeckSkinEndV)
	}
	if lm.NoseTipV < 0.54 || lm.NoseTipV > 0.61 {
		t.Fatalf("NoseTipV = %.3f, want [0.54..0.61]", lm.NoseTipV)
	}
	if lm.MouthV < 0.655 || lm.MouthV > 0.705 {
		t.Fatalf("MouthV = %.3f, want [0.655..0.705] (must NOT pick nostrils at 0.580)", lm.MouthV)
	}
	if lm.ChinV < 0.76 || lm.ChinV > 0.84 {
		t.Fatalf("ChinV = %.3f, want [0.76..0.84]", lm.ChinV)
	}

	img := decodeTestPNG(t, res.PNG)

	// Row v=0.680 must be a dark, continuous lip seam (not two black nostrils
	// flanking a bright columella center).
	if lumAt(img, 0.50, 0.680) > 130 {
		t.Fatalf("center at (0.50, 0.680) is bright %.0f, want dark lip seam (not nostril columella)", lumAt(img, 0.50, 0.680))
	}
	for _, u := range []float64{0.44, 0.47, 0.53, 0.56} {
		if lumAt(img, u, 0.680) > 150 {
			t.Fatalf("lip seam not continuous at (%.2f, 0.680): lum %.0f", u, lumAt(img, u, 0.680))
		}
	}
	// Lips must NOT be pushed down to v=0.90..1.00 (bottom stays warm neck skin).
	for _, v := range []float64{0.90, 0.95, 0.98} {
		if lumAt(img, 0.50, v) < 110 {
			t.Fatalf("lips pushed to bottom at v=%.2f (lum %.0f)", v, lumAt(img, 0.50, v))
		}
	}

	// Idempotence: re-aligning the aligned PNG must land on canonical V1.
	res2, err := AlignGoldeneyeUVTexture(context.Background(), res.PNG, GoldeneyeAlignOptions{OutSize: 1024})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture (idempotence): %v", err)
	}
	lm2 := res2.Landmarks
	assertNear(t, "EyeV", lm2.EyeV, 0.445, 0.025)
	assertNear(t, "NoseTipV", lm2.NoseTipV, 0.558, 0.025)
	assertNear(t, "MouthV", lm2.MouthV, 0.680, 0.025)
	assertNear(t, "ChinV", lm2.ChinV, 0.798, 0.025)

	// Best-effort visual-verification artifacts for the coordinator.
	saveGoldeneyeArtifact(t, "canonical-bearded.png", img)
	saveGoldeneyeArtifact(t, "canonical-bearded-grid.png", goldeneyeGridOverlay(img))
	if raw2 := readOptionalScratchGoldeneye(t); raw2 != nil {
		resRaw, err := AlignGoldeneyeUVTexture(context.Background(), raw2, GoldeneyeAlignOptions{OutSize: 1024})
		if err == nil {
			imgRaw := decodeTestPNG(t, resRaw.PNG)
			saveGoldeneyeArtifact(t, "recheck-first-user.png", imgRaw)
			saveGoldeneyeArtifact(t, "recheck-first-user-grid.png", goldeneyeGridOverlay(imgRaw))
		} else {
			t.Logf("align raw-generated scratch texture: %v", err)
		}
	}
}

func assertNear(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.3f, want %.3f ± %.3f", name, got, want, tol)
	}
}

// goldeneyeGridOverlay draws the 5% grid and GOLDENEYE_UV_V1 target boxes used
// by scratch/overlay.go so a human can visually verify the aligned landmarks.
func goldeneyeGridOverlay(src image.Image) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(b)
	draw.Draw(out, b, src, b.Min, draw.Src)
	w, h := b.Dx(), b.Dy()
	for i := 1; i < 20; i++ {
		x := w * i / 20
		y := h * i / 20
		c := color.RGBA{90, 90, 90, 255}
		if i%2 == 0 {
			c = color.RGBA{0, 220, 255, 255}
		}
		for yy := 0; yy < h; yy++ {
			out.SetRGBA(x, yy, c)
		}
		for xx := 0; xx < w; xx++ {
			out.SetRGBA(xx, y, c)
		}
	}
	drawBox := func(u0, v0, u1, v1 float64, c color.RGBA) {
		x0, y0 := int(u0*float64(w)), int(v0*float64(h))
		x1, y1 := int(u1*float64(w)), int(v1*float64(h))
		for x := x0; x <= x1; x++ {
			for dt := -1; dt <= 1; dt++ {
				out.SetRGBA(x, y0+dt, c)
				out.SetRGBA(x, y1+dt, c)
			}
		}
		for y := y0; y <= y1; y++ {
			for dt := -1; dt <= 1; dt++ {
				out.SetRGBA(x0+dt, y, c)
				out.SetRGBA(x1+dt, y, c)
			}
		}
	}
	green := color.RGBA{50, 255, 80, 255}
	mag := color.RGBA{255, 40, 200, 255}
	drawBox(0.340, 0.420, 0.444, 0.470, green)
	drawBox(0.556, 0.420, 0.660, 0.470, green)
	drawBox(0.328, 0.346, 0.444, 0.392, mag)
	drawBox(0.556, 0.346, 0.672, 0.392, mag)
	drawBox(0.442, 0.365, 0.558, 0.610, green)
	drawBox(0.408, 0.645, 0.592, 0.715, mag)
	drawBox(0.408, 0.679, 0.592, 0.681, green)
	drawBox(0.426, 0.770, 0.574, 0.802, green)
	drawBox(0.155, 0.388, 0.255, 0.575, mag)
	drawBox(0.745, 0.388, 0.845, 0.575, mag)
	return out
}

// goldeneyeReportDir is this worker's report directory, where visual
// verification artifacts are written for the coordinator.
const goldeneyeReportDir = "/home/ryan/git/vendor/enigmacurry/ratchet/.mj/clones/b36d1ce3a5ee8b7e2cf9670b704959c8/.mj/agents/b3d43dccf11d2057c5eb33ab63af2101"

// saveGoldeneyeArtifact best-effort writes an image PNG into the report dir.
func saveGoldeneyeArtifact(t *testing.T, name string, img image.Image) {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Logf("encode artifact %s: %v", name, err)
		return
	}
	if err := os.MkdirAll(goldeneyeReportDir, 0o755); err != nil {
		t.Logf("mkdir report dir: %v", err)
		return
	}
	if err := os.WriteFile(goldeneyeReportDir+"/"+name, buf.Bytes(), 0o644); err != nil {
		t.Logf("write artifact %s: %v", name, err)
	}
}

// ---------------------------------------------------------------------------
// GoldenEye UV alignment fixes: parroted-vision rejection, jittered-vision
// refinement, prompt/detail hygiene, and textured-hair corner cleanup.
// ---------------------------------------------------------------------------

// canonicalVisionJSON returns the exact GOLDENEYE_UV_V1 canonical coordinates as
// a [0..100] vision response — the failure mode where a small VLM parrots the
// canonical numbers instead of reading the actual (shifted) image.
func canonicalVisionJSON() string {
	inner, _ := json.Marshal(map[string]any{
		"pelt_left_u": 0, "pelt_right_u": 100,
		"left_ear_u": 20, "right_ear_u": 80, "ears_present": true,
		"left_eye_outer_u": 34, "left_eye_u": 39, "left_eye_inner_u": 44, "center_u": 50,
		"right_eye_inner_u": 56, "right_eye_u": 61, "right_eye_outer_u": 66,
		"mouth_left_u": 41, "mouth_right_u": 59,
		"hair_top_v": 2, "hairline_v": 25, "brow_v": 36,
		"eye_top_v": 42, "eye_v": 45, "eye_bottom_v": 47,
		"nose_tip_v": 56, "upper_lip_top_v": 65, "mouth_v": 68, "lower_lip_bottom_v": 72,
		"chin_v": 80, "neck_skin_end_center_v": 99, "ear_top_v": 39, "ear_bottom_v": 57,
		"neck_skin_end_side_v": 99,
	})
	resp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": string(inner)}},
		},
	})
	return string(resp)
}

// jitteredVisionJSON returns the true buildShiftedCollaredPelt landmarks jittered
// by ~2% (still inside the vision-verification local windows), which must be
// accepted and refined back onto the true landmarks.
func jitteredVisionJSON() string {
	inner, _ := json.Marshal(map[string]any{
		"pelt_left_u": 0, "pelt_right_u": 100,
		"left_ear_u": 20.8, "right_ear_u": 79.2, "ears_present": true,
		"left_eye_outer_u": 37.9, "left_eye_u": 43.6, "left_eye_inner_u": 48.6, "center_u": 50,
		"right_eye_inner_u": 51.4, "right_eye_u": 58.0, "right_eye_outer_u": 62.1,
		"mouth_left_u": 41.6, "mouth_right_u": 58.4,
		"hair_top_v": 1.6, "hairline_v": 15.8, "brow_v": 27.4,
		"eye_top_v": 29.0, "eye_v": 31.0, "eye_bottom_v": 32.2,
		"nose_tip_v": 39.4, "upper_lip_top_v": 43.5, "mouth_v": 47.5, "lower_lip_bottom_v": 50.3,
		"chin_v": 57.7, "neck_skin_end_center_v": 72, "ear_top_v": 28.6, "ear_bottom_v": 43.4,
		"neck_skin_end_side_v": 62,
	})
	resp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": string(inner)}},
		},
	})
	return string(resp)
}

// darkRegionCentroid returns the darkness-weighted centroid of the near-darkest
// pixels in the box — the center of a flat dark disc (pupil/seam), not its top
// edge. This is the right way to measure "where a pupil/mouth seam landed".
func darkRegionCentroid(img image.Image, u0, u1, v0, v1 float64) (float64, float64) {
	b := img.Bounds()
	x0 := int(u0 * float64(b.Dx()))
	x1 := int(u1 * float64(b.Dx()))
	y0 := int(v0 * float64(b.Dy()))
	y1 := int(v1 * float64(b.Dy()))
	minL := math.Inf(1)
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			l := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(bl>>8)
			if l < minL {
				minL = l
			}
		}
	}
	thresh := minL + 30
	var sumW, sumU, sumV float64
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			l := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(bl>>8)
			if l <= thresh {
				w := (thresh - l) * (thresh - l)
				sumW += w
				sumU += w * float64(x)
				sumV += w * float64(y)
			}
		}
	}
	if sumW == 0 {
		return u0, v0
	}
	return (sumU / sumW) / float64(b.Dx()), (sumV / sumW) / float64(b.Dy())
}

// buildImg1LikePelt builds a 1024x1024 misaligned face pelt mimicking the real
// OpenAI-generated /tmp/img1.png failure: tan skin, dark hair, low brows at
// v≈0.33, eyes at v≈0.371 (u 0.409/0.591), mouth at v≈0.592 (u 0.420..0.580),
// chin at v≈0.725, hairline at v≈0.181, and bare neck skin to v=1.0 (no collar).
func buildImg1LikePelt(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	skinTop := hexRGB("#dcb094")
	skinMid := hexRGB("#c79779")
	skinNeck := hexRGB("#b38266")
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		var c rgbf
		if v < 0.5 {
			c = lerpRGB(skinTop, skinMid, v/0.5)
		} else {
			c = lerpRGB(skinMid, skinNeck, (v-0.5)/0.5)
		}
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}

	hair := hexRGB("#2c2019")
	testFillRect(img, size, 0.30, 0.70, 0.00, 0.181, hair)
	testFillRect(img, size, 0.00, 0.16, 0.00, 0.50, hair)
	testFillRect(img, size, 0.84, 1.00, 0.00, 0.50, hair)
	testFillRect(img, size, 0.245, 0.278, 0.181, 0.40, hair)
	testFillRect(img, size, 0.722, 0.755, 0.181, 0.40, hair)

	// Low-set brows.
	brow := hexRGB("#3b2b22")
	testFillRect(img, size, 0.350, 0.440, 0.318, 0.342, brow)
	testFillRect(img, size, 0.560, 0.650, 0.318, 0.342, brow)

	// Eyes at v≈0.371, u 0.409/0.591.
	sclera := hexRGB("#eceae4")
	iris := hexRGB("#4a7d8f")
	pupil := hexRGB("#14181f")
	testDrawEye(img, size, 0.409, 0.371, sclera, iris, pupil)
	testDrawEye(img, size, 0.591, 0.371, sclera, iris, pupil)

	// Nose tip sub-nasal shadow and two nostril shadows.
	testShadeEllipse(img, size, 0.500, 0.514, 0.050, 0.030, 0.16)
	testShadeEllipse(img, size, 0.462, 0.528, 0.022, 0.012, 0.30)
	testShadeEllipse(img, size, 0.538, 0.528, 0.022, 0.012, 0.30)

	// Mouth at v≈0.592 spanning u 0.420..0.580 (half-width 0.080).
	lipUpper := hexRGB("#a1655c")
	lipLower := hexRGB("#b6776d")
	seam := hexRGB("#2d1513")
	testFillRect(img, size, 0.420, 0.580, 0.560, 0.590, lipUpper)
	testFillRect(img, size, 0.420, 0.580, 0.594, 0.624, lipLower)
	testFillRect(img, size, 0.420, 0.580, 0.590, 0.594, seam)

	// Chin crease at v≈0.725.
	testShadeEllipse(img, size, 0.500, 0.725, 0.10, 0.015, 0.10)

	// Side pelt ears (so EarsPresent == true).
	earFold := hexRGB("#9a6f56")
	testFillRect(img, size, 0.155, 0.255, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.185, 0.220, 0.410, 0.550, earFold)
	testFillRect(img, size, 0.745, 0.845, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
	testFillRect(img, size, 0.780, 0.815, 0.410, 0.550, earFold)

	return img
}

func TestGoldeneyeVisionPromptHasNoCanonicalCoordsAndHighDetail(t *testing.T) {
	if strings.Contains(visionPrompt, `"eye_v": 45`) {
		t.Fatalf("visionPrompt still parrots canonical eye_v 45")
	}
	if strings.Contains(visionPrompt, `"mouth_v": 68`) {
		t.Fatalf("visionPrompt still parrots canonical mouth_v 68")
	}
	// The prompt must still enumerate the exact 29-key contract.
	for _, key := range []string{
		"pelt_left_u", "pelt_right_u", "left_ear_u", "right_ear_u", "ears_present",
		"left_eye_outer_u", "left_eye_u", "left_eye_inner_u", "center_u",
		"right_eye_inner_u", "right_eye_u", "right_eye_outer_u",
		"mouth_left_u", "mouth_right_u", "hair_top_v", "hairline_v", "brow_v",
		"eye_top_v", "eye_v", "eye_bottom_v", "nose_tip_v", "upper_lip_top_v",
		"mouth_v", "lower_lip_bottom_v", "chin_v", "neck_skin_end_center_v",
		"ear_top_v", "ear_bottom_v", "neck_skin_end_side_v",
	} {
		if !strings.Contains(visionPrompt, `"`+key+`"`) {
			t.Fatalf("visionPrompt missing key %q", key)
		}
	}

	// openAIVision must send "detail": "high" in the image_url payload.
	rulerPNG := renderInspectionPNG(buildShiftedCollaredPelt(256), 768)
	visionRT := &mockVisionRT{t: t, resp: shiftedCollaredVisionJSON()}
	_, err := openAIVision(context.Background(), GoldeneyeAlignOptions{
		OpenAIBaseURL: "https://api.openai.com/v1",
		OpenAIAPIKey:  "sk-test",
		HTTPClient:    &http.Client{Transport: visionRT},
	}, rulerPNG, visionPrompt)
	if err != nil {
		t.Fatalf("openAIVision: %v", err)
	}
	detail, ok := visionRT.imageDetail()
	if !ok || detail != "high" {
		t.Fatalf("image_url detail = %q (set=%v), want %q", detail, ok, "high")
	}
}

func TestAlignGoldeneyeUVTextureRejectsParrotedVision(t *testing.T) {
	for _, tc := range []struct {
		name string
		pelt *image.RGBA
	}{
		{"shiftedCollared", buildShiftedCollaredPelt(1024)},
		{"img1Like", buildImg1LikePelt(1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := encodeTestPNG(tc.pelt)
			visionRT := &mockVisionRT{t: t, resp: canonicalVisionJSON()}
			httpc := &http.Client{Transport: visionRT}
			res, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{
				OpenAIBaseURL: "https://api.openai.com/v1",
				OpenAIAPIKey:  "sk-test",
				HTTPClient:    httpc,
				OutSize:       1024,
			})
			if err != nil {
				t.Fatalf("AlignGoldeneyeUVTexture: %v", err)
			}
			if res.Method != "heuristic" {
				t.Fatalf("method = %q, want heuristic (parroted vision must be rejected)", res.Method)
			}
			img := decodeTestPNG(t, res.PNG)

			// Pupils land within ±0.008 of (0.393/0.607, 0.445).
			lu, lv := darkRegionCentroid(img, 0.373, 0.413, 0.425, 0.465)
			assertNear(t, "left pupil u", lu, 0.393, 0.008)
			assertNear(t, "left pupil v", lv, 0.445, 0.008)
			ru, rv := darkRegionCentroid(img, 0.587, 0.627, 0.425, 0.465)
			assertNear(t, "right pupil u", ru, 0.607, 0.008)
			assertNear(t, "right pupil v", rv, 0.445, 0.008)

			// Mouth seam lands within ±0.008 of 0.680.
			_, mv := darkRegionCentroid(img, 0.40, 0.60, 0.66, 0.70)
			assertNear(t, "mouth v", mv, 0.680, 0.008)

			// Mouth width is NOT over-stretched (source mouthHalf ~0.092).
			mouthHalf := 0.5 * (res.Landmarks.MouthRightU - res.Landmarks.MouthLeftU)
			assertNear(t, "mouthHalf", mouthHalf, 0.092, 0.018)
		})
	}
}

func TestAlignGoldeneyeUVTextureRefinesJitteredVision(t *testing.T) {
	pelt := buildShiftedCollaredPelt(1024)
	raw := encodeTestPNG(pelt)
	visionRT := &mockVisionRT{t: t, resp: jitteredVisionJSON()}
	httpc := &http.Client{Transport: visionRT}
	res, err := AlignGoldeneyeUVTexture(context.Background(), raw, GoldeneyeAlignOptions{
		OpenAIBaseURL: "https://api.openai.com/v1",
		OpenAIAPIKey:  "sk-test",
		HTTPClient:    httpc,
		OutSize:       1024,
	})
	if err != nil {
		t.Fatalf("AlignGoldeneyeUVTexture: %v", err)
	}
	if res.Method != "vision" {
		t.Fatalf("method = %q, want vision (accurate-but-jittered vision must be accepted)", res.Method)
	}
	img := decodeTestPNG(t, res.PNG)

	lu, lv := darkRegionCentroid(img, 0.373, 0.413, 0.425, 0.465)
	assertNear(t, "left pupil u", lu, 0.393, 0.008)
	assertNear(t, "left pupil v", lv, 0.445, 0.008)
	ru, rv := darkRegionCentroid(img, 0.587, 0.627, 0.425, 0.465)
	assertNear(t, "right pupil u", ru, 0.607, 0.008)
	assertNear(t, "right pupil v", rv, 0.445, 0.008)
	_, mv := darkRegionCentroid(img, 0.40, 0.60, 0.66, 0.70)
	assertNear(t, "mouth v", mv, 0.680, 0.008)
}

func TestTopCornerCleanupPreservesDarkTexturedHair(t *testing.T) {
	s := 512

	// (a) Dark textured hair (lum 10..20, strand variation) must be preserved —
	// it must not be overwritten into flat horizontal stripes.
	img := image.NewRGBA(image.Rect(0, 0, s, s))
	for y := 0; y < int(0.12*float64(s)); y++ {
		for x := 0; x < int(0.08*float64(s)); x++ {
			v := byte(10 + (x*7+y*3)%11)
			img.SetRGBA(x, y, color.RGBA{v, v + 1, v, 255})
		}
	}
	before := img.RGBAAt(4, 4)
	topCornerCleanup(img, s)
	if after := img.RGBAAt(4, 4); after != before {
		t.Fatalf("textured hair pixel was overwritten: before=%+v after=%+v", before, after)
	}
	var distinct int
	first := img.RGBAAt(0, 4)
	for x := 1; x < int(0.08*float64(s)); x++ {
		if img.RGBAAt(x, 4) != first {
			distinct++
		}
	}
	if distinct == 0 {
		t.Fatalf("corner row was flattened into a constant stripe")
	}

	// (b) A flat #000000 corner frame IS cleaned via mirror-copy (not left black).
	img2 := image.NewRGBA(image.Rect(0, 0, s, s))
	for y := 0; y < s; y++ {
		for x := 0; x < s; x++ {
			img2.SetRGBA(x, y, color.RGBA{120, 120, 120, 255})
		}
	}
	for y := 0; y < int(0.12*float64(s)); y++ {
		for x := 0; x < int(0.08*float64(s)); x++ {
			img2.SetRGBA(x, y, color.RGBA{0, 0, 0, 255})
		}
	}
	brown := color.RGBA{0x5a, 0x40, 0x34, 255}
	for y := 0; y < int(0.12*float64(s)); y++ {
		for x := int(0.10 * float64(s)); x < int(0.20*float64(s)); x++ {
			img2.SetRGBA(x, y, brown)
		}
	}
	topCornerCleanup(img2, s)
	if c := img2.RGBAAt(4, 4); c.R <= 8 && c.G <= 8 && c.B <= 8 {
		t.Fatalf("flat black corner frame not cleaned: %+v", c)
	}
	if c := img2.RGBAAt(int(0.02*float64(s)), 4); c != brown {
		t.Fatalf("cleaned corner not mirror-copied hair: got %+v want %+v", c, brown)
	}
}
