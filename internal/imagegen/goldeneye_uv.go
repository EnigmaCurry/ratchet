package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/origin"
)

// ---------------------------------------------------------------------------
// GOLDENEYE_UV_V1 canonical face-pelt UV landmark positions (normalized 0..1,
// origin top-left). These mirror the V_SPEC / feature regions in web/goldeneye.js.
// ---------------------------------------------------------------------------

const (
	gUVHairTop        = 0.015
	gUVHairline       = 0.250
	gUVBrow           = 0.362
	gUVEyeTop         = 0.420
	gUVEye            = 0.445
	gUVEyeBottom      = 0.470
	gUVNoseTip        = 0.558
	gUVUpperLipTop    = 0.646
	gUVMouth          = 0.680
	gUVLowerLipBottom = 0.715
	gUVChin           = 0.798

	gUVLeftEyeU       = 0.393
	gUVLeftEyeOuterU  = 0.340
	gUVLeftEyeInnerU  = 0.444
	gUVRightEyeU      = 0.607
	gUVRightEyeInnerU = 0.556
	gUVRightEyeOuterU = 0.660
	gUVCenterU        = 0.500

	gUVLeftEarU  = 0.202
	gUVRightEarU = 0.798
	gUVEarTopV   = 0.388
	gUVEarBotV   = 0.575

	gUVMouthLeftU  = 0.408
	gUVMouthRightU = 0.592
)

// GoldeneyeDetectedLandmarks holds normalized [0..1] UV landmark positions
// detected in a source face pelt, prior to warping onto GOLDENEYE_UV_V1.
type GoldeneyeDetectedLandmarks struct {
	PeltLeftU  float64
	PeltRightU float64

	LeftEarU    float64
	RightEarU   float64
	EarsPresent bool

	LeftEyeOuterU  float64
	LeftEyeU       float64
	LeftEyeInnerU  float64
	CenterU        float64
	RightEyeInnerU float64
	RightEyeU      float64
	RightEyeOuterU float64

	MouthLeftU  float64
	MouthRightU float64

	HairTopV        float64
	HairlineV       float64
	BrowV           float64
	EyeTopV         float64
	EyeV            float64
	EyeBottomV      float64
	NoseTipV        float64
	UpperLipTopV    float64
	MouthV          float64
	LowerLipBottomV float64
	ChinV           float64
	NeckSkinEndV    float64
	EarTopV         float64
	EarBottomV      float64
	SideNeckEndV    float64
}

// GoldeneyeAlignOptions configures AlignGoldeneyeUVTexture.
type GoldeneyeAlignOptions struct {
	// OpenAIBaseURL is the OpenAI-compatible v1 API root (may include "/v1").
	OpenAIBaseURL string
	// OpenAIAPIKey enables the Tier 1A gpt-4o-mini vision ruler pass.
	OpenAIAPIKey string
	// HTTPClient overrides the default client used for the OpenAI vision call.
	HTTPClient *http.Client
	// FallbackVision, when non-nil, is tried after the OpenAI vision pass (and
	// instead of it when OpenAI is not configured). It receives the numbered
	// ruler inspection PNG bytes and the vision prompt, and returns raw JSON.
	FallbackVision func(ctx context.Context, rulerPNG []byte, prompt string) (string, error)
	// OutSize is the output texture width/height in pixels (default 1024).
	OutSize int
}

// GoldeneyeAlignResult is the aligned GOLDENEYE_UV_V1 texture and metadata.
type GoldeneyeAlignResult struct {
	PNG              []byte
	DetectedEyeColor string // "#rrggbb" or "" when unreadable
	Method           string // "vision" | "heuristic"
	Landmarks        GoldeneyeDetectedLandmarks
}

// ---------------------------------------------------------------------------
// Canonical GOLDENEYE_UV_V1 template renderer (pure-Go procedural fallback).
// ---------------------------------------------------------------------------

var (
	templateOnce     sync.Once
	templateCachePNG []byte
	templateCacheErr error

	torsoTemplateOnce     sync.Once
	torsoTemplateCachePNG []byte
	torsoTemplateCacheErr error
)

// RenderGoldeneyeUVTemplatePNG renders a clean, high-clarity GOLDENEYE_UV_V1
// neutral human diffuse-albedo face pelt as a PNG. size <= 0 defaults to 1024;
// the 1024 result is cached forever (sync.Once).
func RenderGoldeneyeUVTemplatePNG(size int) ([]byte, error) {
	if size <= 0 {
		size = 1024
	}
	if size == 1024 {
		templateOnce.Do(func() {
			templateCachePNG, templateCacheErr = renderGoldeneyeTemplatePNG(1024)
		})
		return templateCachePNG, templateCacheErr
	}
	return renderGoldeneyeTemplatePNG(size)
}

// RenderGoldeneyeTorsoUVTemplatePNG renders a clean, high-clarity
// GOLDENEYE_TORSO_UV_V1 neutral upper-torso/cloth diffuse-albedo atlas as a PNG.
// size <= 0 defaults to 1024; the 1024 result is cached forever (sync.Once).
func RenderGoldeneyeTorsoUVTemplatePNG(size int) ([]byte, error) {
	if size <= 0 {
		size = 1024
	}
	if size == 1024 {
		torsoTemplateOnce.Do(func() {
			torsoTemplateCachePNG, torsoTemplateCacheErr = renderGoldeneyeTorsoTemplatePNG(1024)
		})
		return torsoTemplateCachePNG, torsoTemplateCacheErr
	}
	return renderGoldeneyeTorsoTemplatePNG(size)
}

type rgbf struct{ r, g, b float64 }

func lerp(a, b, t float64) float64 { return a + (b-a)*t }

func hexRGB(s string) rgbf {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 {
		return rgbf{}
	}
	var v [3]byte
	for i := 0; i < 3; i++ {
		hi := hexVal(s[2*i])
		lo := hexVal(s[2*i+1])
		v[i] = hi<<4 | lo
	}
	return rgbf{float64(v[0]) / 255, float64(v[1]) / 255, float64(v[2]) / 255}
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}

func (c rgbf) clamp01() rgbf {
	cl := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return rgbf{cl(c.r), cl(c.g), cl(c.b)}
}

func (c rgbf) rgba() color.RGBA {
	cl := func(v float64) uint8 {
		v *= 255
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v + 0.5)
	}
	return color.RGBA{R: cl(c.r), G: cl(c.g), B: cl(c.b), A: 255}
}

func lerpRGB(a, b rgbf, t float64) rgbf {
	return rgbf{lerp(a.r, b.r, t), lerp(a.g, b.g, t), lerp(a.b, b.b, t)}
}

// renderGoldeneyeTemplatePNG draws the procedural GOLDENEYE_UV_V1 pelt.
func renderGoldeneyeTemplatePNG(size int) ([]byte, error) {
	if size <= 0 {
		size = 1024
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	px := func(v float64) int {
		n := int(v * float64(size))
		if n < 0 {
			n = 0
		}
		if n >= size {
			n = size - 1
		}
		return n
	}
	set := func(u, v float64, c rgbf) {
		img.SetRGBA(px(u), px(v), c.rgba())
	}

	skinTop := hexRGB("#dcb094")
	skinMid := hexRGB("#c79779")
	skinNeck := hexRGB("#b38266")

	// Full-bleed vertical skin gradient (bare neck skin to v = 1.0).
	for y := 0; y < size; y++ {
		v := float64(y) / float64(size-1)
		var c rgbf
		switch {
		case v < 0.5:
			c = lerpRGB(skinTop, skinMid, v/0.5)
		default:
			c = lerpRGB(skinMid, skinNeck, (v-0.5)/0.5)
		}
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}

	// Soft symmetric radial shading contours.
	shade := func(u0, v0, rx, ry, amount float64) {
		for y := 0; y < size; y++ {
			v := float64(y) / float64(size-1)
			dy := (v - v0) / ry
			for x := 0; x < size; x++ {
				u := float64(x) / float64(size-1)
				dx := (u - u0) / rx
				d := dx*dx + dy*dy
				if d < 1 {
					f := amount * (1 - d) * (1 - d)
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
	shade(0.500, 0.300, 0.24, 0.06, 0.10)   // forehead
	shade(0.500, 0.435, 0.07, 0.05, 0.08)   // nose bridge
	shade(0.500, 0.558, 0.06, 0.035, 0.12)  // nose tip
	shade(0.458, 0.592, 0.030, 0.016, 0.20) // left nostril
	shade(0.542, 0.592, 0.030, 0.016, 0.20) // right nostril
	shade(0.365, 0.565, 0.06, 0.05, 0.07)   // left cheekbone
	shade(0.635, 0.565, 0.06, 0.05, 0.07)   // right cheekbone
	shade(0.500, 0.735, 0.13, 0.02, 0.10)   // chin crease
	shade(0.500, 0.785, 0.07, 0.02, 0.06)   // chin highlight
	shade(0.202, 0.485, 0.05, 0.09, 0.08)   // left ear
	shade(0.798, 0.485, 0.05, 0.09, 0.08)   // right ear

	// Hair cap (#463429 with subtle strand lines).
	hair := hexRGB("#463429")
	hairDark := hexRGB("#3a2b21")
	hairLight := hexRGB("#54402f")
	fillRect := func(u0, u1, v0, v1 float64, c rgbf) {
		for y := px(v0); y <= px(v1); y++ {
			for x := px(u0); x <= px(u1); x++ {
				img.SetRGBA(x, y, c.rgba())
			}
		}
	}
	// Frontal hair crown (v 0..0.25 across u 0.30..0.70).
	fillRect(0.30, 0.70, 0.00, 0.250, hair)
	// Sideburns down to v 0.485.
	fillRect(0.245, 0.278, 0.250, 0.485, hair)
	fillRect(0.722, 0.755, 0.250, 0.485, hair)
	// Rear occiput wrap (u < 0.158 and u > 0.842) down to v 0.625.
	fillRect(0.00, 0.158, 0.00, 0.625, hair)
	fillRect(0.842, 1.00, 0.00, 0.625, hair)
	// Curving above ears.
	fillRect(0.202, 0.255, 0.250, 0.375, hair)
	fillRect(0.745, 0.798, 0.250, 0.375, hair)
	// Subtle strand lines.
	for y := px(0.01); y <= px(0.24); y += 5 {
		c := hair
		if (y/5)%2 == 0 {
			c = hairLight
		}
		for x := px(0.30); x <= px(0.70); x++ {
			img.SetRGBA(x, y, c.rgba())
		}
	}
	_ = hairDark

	// Eyebrows (#3b2b22).
	brow := hexRGB("#3b2b22")
	fillRect(0.328, 0.444, 0.348, 0.380, brow)
	fillRect(0.556, 0.672, 0.348, 0.380, brow)

	// Almond eyes with sclera / iris / pupil / lash.
	sclera := hexRGB("#eceae4")
	iris := hexRGB("#617d89")
	pupil := hexRGB("#14181f")
	drawEye := func(cu, cv float64) {
		// Almond sclera ellipse.
		rx, ry := 0.052, 0.026
		for y := px(cv - ry); y <= px(cv+ry); y++ {
			v := float64(y) / float64(size-1)
			dy := (v - cv) / ry
			for x := px(cu - rx); x <= px(cu+rx); x++ {
				u := float64(x) / float64(size-1)
				dx := (u - cu) / rx
				if dx*dx+dy*dy <= 1 {
					img.SetRGBA(x, y, sclera.rgba())
				}
			}
		}
		// Iris circle.
		drawCircle(cu, cv, 0.021, iris, img, size)
		// Pupil circle.
		drawCircle(cu, cv, 0.0095, pupil, img, size)
		// Crisp upper lash line along v = eye top.
		for x := px(cu - rx); x <= px(cu+rx); x++ {
			img.SetRGBA(x, px(cv-ry), color.RGBA{0x14, 0x18, 0x1f, 255})
		}
	}
	drawEye(gUVLeftEyeU, gUVEye)
	drawEye(gUVRightEyeU, gUVEye)

	// Closed neutral lips.
	lipUpper := hexRGB("#a1655c")
	lipLower := hexRGB("#b6776d")
	lipLine := hexRGB("#2d1513")
	fillRect(0.408, 0.592, 0.646, 0.680, lipUpper)
	fillRect(0.408, 0.592, 0.680, 0.715, lipLower)
	fillRect(0.408, 0.592, 0.680, 0.680, lipLine)

	// Ears (subtle pinna folds) centered at u = 0.202 / 0.798.
	earFold := hexRGB("#9a6f56")
	drawEar := func(cu float64) {
		fillRect(cu-0.05, cu+0.05, 0.388, 0.575, lerpRGB(skinMid, skinNeck, 0.5))
		fillRect(cu-0.018, cu+0.018, 0.410, 0.550, earFold)
	}
	drawEar(gUVLeftEarU)
	drawEar(gUVRightEarU)

	_ = set
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// renderGoldeneyeTorsoTemplatePNG draws the procedural GOLDENEYE_TORSO_UV_V1
// upper-torso/cloth diffuse-albedo atlas: a full-bleed coat with a stood-up
// collar strip (v 0..0.30), a ribbed front undershirt V-panel (u 0.34..0.66,
// v 0.30..0.78), and tailored left/right lapels + shoulders (u<0.34 / u>0.66).
func renderGoldeneyeTorsoTemplatePNG(size int) ([]byte, error) {
	if size <= 0 {
		size = 1024
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	px := func(v float64) int {
		n := int(v * float64(size))
		if n < 0 {
			n = 0
		}
		if n >= size {
			n = size - 1
		}
		return n
	}
	fillRect := func(u0, u1, v0, v1 float64, c rgbf) {
		for y := px(v0); y <= px(v1); y++ {
			for x := px(u0); x <= px(u1); x++ {
				img.SetRGBA(x, y, c.rgba())
			}
		}
	}
	// Horizontal seam line spanning u0..u1 at v (2px tall).
	hSeam := func(u0, u1, v float64, c rgbf) {
		y := px(v)
		for x := px(u0); x <= px(u1); x++ {
			img.SetRGBA(x, y, c.rgba())
			img.SetRGBA(x, y+1, c.rgba())
		}
	}
	// Vertical seam line spanning v0..v1 at u (2px wide).
	vSeam := func(u, v0, v1 float64, c rgbf) {
		x := px(u)
		for y := px(v0); y <= px(v1); y++ {
			img.SetRGBA(x, y, c.rgba())
			img.SetRGBA(x+1, y, c.rgba())
		}
	}
	// Diagonal-ish shoulder fold: vertical bands of subtle shading.
	shadeBand := func(u0, u1, v0, v1 float64, amount float64) {
		for y := px(v0); y <= px(v1); y++ {
			for x := px(u0); x <= px(u1); x++ {
				c := img.RGBAAt(x, y)
				img.SetRGBA(x, y, color.RGBA{
					R: uint8(math.Max(0, float64(c.R)-amount*float64(c.R))),
					G: uint8(math.Max(0, float64(c.G)-amount*float64(c.G))),
					B: uint8(math.Max(0, float64(c.B)-amount*float64(c.B))),
					A: 255,
				})
			}
		}
	}

	coat := hexRGB("#2b2f36")
	coatDark := hexRGB("#22262c")
	coatLight := hexRGB("#343941")
	collar := hexRGB("#1c2025")
	collarRim := hexRGB("#3a4048")
	undershirt := hexRGB("#4a4f56")
	undershirtDark := hexRGB("#3f444a")
	undershirtLight := hexRGB("#565c64")
	seam := hexRGB("#15181c")

	// 1. Full-bleed coat base (lapels + body + shoulders).
	fillRect(0.00, 1.00, 0.00, 1.00, coat)

	// 2. Unfolded stood-up collar strip (u 0.06..0.94, v 0..0.30).
	fillRect(0.06, 0.94, 0.00, 0.30, collar)
	fillRect(0.06, 0.94, 0.020, 0.022, collarRim) // top collar rim highlight
	hSeam(0.06, 0.94, 0.278, seam)                // collar-to-shoulder seam
	// Lapel notches and jaw collar wings.
	vSeam(0.080, 0.20, 0.30, seam)
	vSeam(0.920, 0.20, 0.30, seam)
	shadeBand(0.240, 0.280, 0.06, 0.26, 0.12)
	shadeBand(0.720, 0.760, 0.06, 0.26, 0.12)

	// 3. Front-center undershirt / turtleneck V-panel.
	fillRect(0.34, 0.66, 0.30, 0.78, undershirt)
	// Ribbed vertical texture.
	for x := px(0.34); x <= px(0.66); x++ {
		if (x/4)%2 == 0 {
			for y := px(0.30); y <= px(0.78); y++ {
				img.SetRGBA(x, y, undershirtDark.rgba())
			}
		}
	}
	// Throat collar ring (v 0.30..0.46) slightly darker with a subtle highlight.
	fillRect(0.34, 0.66, 0.30, 0.46, undershirtLight)
	for x := px(0.34); x <= px(0.66); x++ {
		if (x/4)%2 == 0 {
			for y := px(0.30); y <= px(0.46); y++ {
				img.SetRGBA(x, y, undershirtDark.rgba())
			}
		}
	}
	// V-opening edge lines (u 0.34..0.66 narrowing from v 0.46 to v 0.78).
	for i := 0; i <= 40; i++ {
		t := float64(i) / 40.0
		uLo := 0.34 + 0.10*t
		uHi := 0.66 - 0.10*t
		y := px(0.46 + (0.78-0.46)*t)
		img.SetRGBA(px(uLo), y, seam.rgba())
		img.SetRGBA(px(uHi), y, seam.rgba())
	}

	// 4. Coat lapels + shoulders shading (u < 0.34 and u > 0.66).
	vSeam(0.335, 0.30, 1.00, seam)
	vSeam(0.665, 0.30, 1.00, seam)
	// Shoulder seams / folds near the top of the lapels.
	shadeBand(0.00, 0.12, 0.30, 0.42, 0.14)
	shadeBand(0.88, 1.00, 0.30, 0.42, 0.14)
	shadeBand(0.16, 0.30, 0.30, 0.40, 0.08)
	shadeBand(0.70, 0.84, 0.30, 0.40, 0.08)
	// Subtle vertical fabric folds on the outer lapels/body.
	for _, u := range []float64{0.10, 0.20, 0.80, 0.90} {
		shadeBand(u-0.015, u+0.015, 0.46, 1.00, 0.07)
	}
	// Lapel edge highlights.
	for x := px(0.30); x <= px(0.34); x++ {
		for y := px(0.30); y <= px(1.00); y++ {
			img.SetRGBA(x, y, coatLight.rgba())
		}
	}
	for x := px(0.66); x <= px(0.70); x++ {
		for y := px(0.30); y <= px(1.00); y++ {
			img.SetRGBA(x, y, coatLight.rgba())
		}
	}

	// 5. Lower torso hem shading.
	shadeBand(0.00, 1.00, 0.90, 1.00, 0.05)
	_ = coatDark

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func drawCircle(cu, cv, r float64, c rgbf, img *image.RGBA, size int) {
	px := func(v float64) int {
		n := int(v * float64(size))
		if n < 0 {
			n = 0
		}
		if n >= size {
			n = size - 1
		}
		return n
	}
	for y := px(cv - r); y <= px(cv+r); y++ {
		v := float64(y) / float64(size-1)
		dy := v - cv
		for x := px(cu - r); x <= px(cu+r); x++ {
			u := float64(x) / float64(size-1)
			dx := u - cu
			if dx*dx+dy*dy <= r*r {
				img.SetRGBA(x, y, c.rgba())
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Vision ruler inspection PNG.
// ---------------------------------------------------------------------------

// visionPrompt asks a VLM for the [0..100] percentage landmark coordinates read
// directly off the cyan ruler grid overlaid on the inspection PNG.
const visionPrompt = `You are a precise face-pelt landmark annotator. This image is a flat 2D unfolded human head-skin UV texture (a "face pelt") with a cyan percentage ruler grid overlaid on top. The grid lines mark exact percentages: every thick cyan line is a multiple of 10 (10, 20, 30 ... 90), and thin lines mark 5% steps, with the numbers 10..90 printed along the top/bottom/left/right margins. u% increases left-to-right, v% increases top-to-bottom.

Return STRICT JSON ONLY (no markdown, no commentary) with EXACTLY these 29 keys. Every value is a number in the range 0..100 EXCEPT ears_present (boolean true/false). The <number>/<boolean> placeholders below are NOT example values: there are deliberately NO numeric examples, because any typical/default/canonical coordinate you might copy is wrong for this specific image. Read every value off the cyan ruler grid:
{
 "pelt_left_u": <number>, "pelt_right_u": <number>,
 "left_ear_u": <number>, "right_ear_u": <number>, "ears_present": <boolean>,
 "left_eye_outer_u": <number>, "left_eye_u": <number>, "left_eye_inner_u": <number>,
 "center_u": <number>, "right_eye_inner_u": <number>, "right_eye_u": <number>, "right_eye_outer_u": <number>,
 "mouth_left_u": <number>, "mouth_right_u": <number>,
 "hair_top_v": <number>, "hairline_v": <number>, "brow_v": <number>,
 "eye_top_v": <number>, "eye_v": <number>, "eye_bottom_v": <number>,
 "nose_tip_v": <number>, "upper_lip_top_v": <number>, "mouth_v": <number>, "lower_lip_bottom_v": <number>,
 "chin_v": <number>, "neck_skin_end_center_v": <number>, "ear_top_v": <number>, "ear_bottom_v": <number>,
 "neck_skin_end_side_v": <number>
}

MEASURE, NEVER GUESS: each number must be the percentage where that feature ACTUALLY sits against the thick cyan 10% lines and the thin 5% lines in THIS specific image, not a typical, default, or canonical coordinate. Trust the pixels you see, not any memorized face proportions.

IMPORTANT: "neck_skin_end_center_v" and "neck_skin_end_side_v" are the LOWEST v% (largest v value) of bare human neck/throat skin — strictly ABOVE any shirt, jacket, armor, collar, necklace, or dark border frame. If such clothing/border is present, report the skin edge just above it, NOT the bottom edge. If there is no clothing and skin reaches the bottom, report 100.`

// bitmap3x5 encodes digits 0-9 as 5 rows of 3 bits (bit 2 = leftmost column).
var bitmap3x5 = [10][5]byte{
	{0b111, 0b101, 0b101, 0b101, 0b111}, // 0
	{0b010, 0b110, 0b010, 0b010, 0b111}, // 1
	{0b111, 0b001, 0b111, 0b100, 0b111}, // 2
	{0b111, 0b001, 0b111, 0b001, 0b111}, // 3
	{0b101, 0b101, 0b111, 0b001, 0b001}, // 4
	{0b111, 0b100, 0b111, 0b001, 0b111}, // 5
	{0b111, 0b100, 0b111, 0b101, 0b111}, // 6
	{0b111, 0b001, 0b001, 0b010, 0b010}, // 7
	{0b111, 0b101, 0b111, 0b101, 0b111}, // 8
	{0b111, 0b101, 0b111, 0b001, 0b111}, // 9
}

// drawDigit draws a 3x5 bitmap digit at (x0,y0) with the given cell size.
func drawDigit(dst *image.RGBA, digit, x0, y0, cell int, c color.RGBA) {
	glyph := bitmap3x5[digit]
	for row := 0; row < 5; row++ {
		for col := 0; col < 3; col++ {
			if glyph[row]&(1<<(2-col)) != 0 {
				for dy := 0; dy < cell; dy++ {
					for dx := 0; dx < cell; dx++ {
						dst.SetRGBA(x0+col*cell+dx, y0+row*cell+dy, c)
					}
				}
			}
		}
	}
}

// drawNumber draws a 1-2 digit decimal number using the 3x5 font.
func drawNumber(dst *image.RGBA, n, x0, y0, cell int, c color.RGBA) int {
	digits := []int{}
	for v := n; v > 0; v /= 10 {
		digits = append([]int{v % 10}, digits...)
	}
	if len(digits) == 0 {
		digits = []int{0}
	}
	x := x0
	for _, d := range digits {
		drawDigit(dst, d, x, y0, cell, c)
		x += 3*cell + cell
	}
	return x
}

// renderInspectionPNG renders the source scaled to size with a cyan 10% ruler
// grid, a 5% sub-grid, and numbered margins so a VLM can read exact percentages.
func renderInspectionPNG(src image.Image, size int) []byte {
	if size <= 0 {
		size = 768
	}
	dst := scaleTo(src, size)

	cyan := color.RGBA{0x00, 0xd4, 0xff, 255}
	cyanDim := color.RGBA{0x00, 0x6a, 0x7f, 255}
	step := float64(size) / 10.0
	for i := 0; i <= 10; i++ {
		x := int(float64(i)*step + 0.5)
		if x >= size {
			x = size - 1
		}
		for y := 0; y < size; y++ {
			dst.SetRGBA(x, y, cyan)
		}
		for x2 := 0; x2 < size; x2++ {
			dst.SetRGBA(x2, x, cyan)
		}
		// 5% sub-grid (dim).
		if i < 10 {
			xh := int(float64(i)*step + step/2 + 0.5)
			if xh >= size {
				xh = size - 1
			}
			for y := 0; y < size; y++ {
				if y%2 == 0 {
					dst.SetRGBA(xh, y, cyanDim)
				}
			}
			for x2 := 0; x2 < size; x2++ {
				if x2%2 == 0 {
					dst.SetRGBA(x2, xh, cyanDim)
				}
			}
		}
	}
	// Numbered margins (10..90) along top/bottom/left/right.
	cell := 3
	for i := 1; i <= 9; i++ {
		n := i * 10
		x := int(float64(i)*step + 0.5)
		if x >= size {
			x = size - 1
		}
		// top margin
		xTop := x - 4*cell
		if xTop < 0 {
			xTop = 0
		}
		if xTop+7*cell < size {
			drawNumber(dst, n, xTop, 2, cell, cyan)
		}
		// bottom margin
		if xTop+7*cell < size && size-5*cell-2 >= 0 {
			drawNumber(dst, n, xTop, size-5*cell-2, cell, cyan)
		}
		// left margin
		if 2+7*cell < size {
			drawNumber(dst, n, 2, x-2*cell, cell, cyan)
		}
		// right margin
		if size-7*cell-2 >= 0 && x-2*cell >= 0 {
			drawNumber(dst, n, size-7*cell-2, x-2*cell, cell, cyan)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, dst)
	return buf.Bytes()
}

// ---------------------------------------------------------------------------
// Vision landmark parsing.
// ---------------------------------------------------------------------------

// visionLandmarksJSON is the strict JSON contract requested from the VLM.
type visionLandmarksJSON struct {
	PeltLeftU   float64 `json:"pelt_left_u"`
	PeltRightU  float64 `json:"pelt_right_u"`
	LeftEarU    float64 `json:"left_ear_u"`
	RightEarU   float64 `json:"right_ear_u"`
	EarsPresent bool    `json:"ears_present"`

	LeftEyeOuterU  float64 `json:"left_eye_outer_u"`
	LeftEyeU       float64 `json:"left_eye_u"`
	LeftEyeInnerU  float64 `json:"left_eye_inner_u"`
	CenterU        float64 `json:"center_u"`
	RightEyeInnerU float64 `json:"right_eye_inner_u"`
	RightEyeU      float64 `json:"right_eye_u"`
	RightEyeOuterU float64 `json:"right_eye_outer_u"`

	MouthLeftU  float64 `json:"mouth_left_u"`
	MouthRightU float64 `json:"mouth_right_u"`

	HairTopV        float64 `json:"hair_top_v"`
	HairlineV       float64 `json:"hairline_v"`
	BrowV           float64 `json:"brow_v"`
	EyeTopV         float64 `json:"eye_top_v"`
	EyeV            float64 `json:"eye_v"`
	EyeBottomV      float64 `json:"eye_bottom_v"`
	NoseTipV        float64 `json:"nose_tip_v"`
	UpperLipTopV    float64 `json:"upper_lip_top_v"`
	MouthV          float64 `json:"mouth_v"`
	LowerLipBottomV float64 `json:"lower_lip_bottom_v"`
	ChinV           float64 `json:"chin_v"`
	NeckSkinEndV    float64 `json:"neck_skin_end_center_v"`
	EarTopV         float64 `json:"ear_top_v"`
	EarBottomV      float64 `json:"ear_bottom_v"`
	SideNeckEndV    float64 `json:"neck_skin_end_side_v"`
}

func extractJSONObject(s string) string {
	s = strings.TrimSpace(s)
	// Strip markdown fences.
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return ""
	}
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

func parseVisionLandmarks(text string) (GoldeneyeDetectedLandmarks, bool) {
	obj := extractJSONObject(text)
	if obj == "" {
		return GoldeneyeDetectedLandmarks{}, false
	}
	var v visionLandmarksJSON
	if err := json.Unmarshal([]byte(obj), &v); err != nil {
		return GoldeneyeDetectedLandmarks{}, false
	}

	// The prompt asks for [0..100] percentages, but some VLMs answer in [0..1]
	// fractions. Detect the fraction form (all numeric values <= 1.05 with a
	// plausible eye_v) and divide by 1 instead of 100 so we never divide by 100
	// twice.
	div := 100.0
	allFractions := true
	vals := []float64{
		v.PeltLeftU, v.PeltRightU, v.LeftEarU, v.RightEarU,
		v.LeftEyeOuterU, v.LeftEyeU, v.LeftEyeInnerU, v.CenterU,
		v.RightEyeInnerU, v.RightEyeU, v.RightEyeOuterU,
		v.MouthLeftU, v.MouthRightU,
		v.HairTopV, v.HairlineV, v.BrowV, v.EyeTopV, v.EyeV, v.EyeBottomV,
		v.NoseTipV, v.UpperLipTopV, v.MouthV, v.LowerLipBottomV, v.ChinV,
		v.NeckSkinEndV, v.EarTopV, v.EarBottomV, v.SideNeckEndV,
	}
	for _, x := range vals {
		if x > 1.05 {
			allFractions = false
			break
		}
	}
	if allFractions && v.EyeV > 0.15 {
		div = 1.0
	}

	lm := GoldeneyeDetectedLandmarks{
		PeltLeftU:       v.PeltLeftU / div,
		PeltRightU:      v.PeltRightU / div,
		LeftEarU:        v.LeftEarU / div,
		RightEarU:       v.RightEarU / div,
		EarsPresent:     v.EarsPresent,
		LeftEyeOuterU:   v.LeftEyeOuterU / div,
		LeftEyeU:        v.LeftEyeU / div,
		LeftEyeInnerU:   v.LeftEyeInnerU / div,
		CenterU:         v.CenterU / div,
		RightEyeInnerU:  v.RightEyeInnerU / div,
		RightEyeU:       v.RightEyeU / div,
		RightEyeOuterU:  v.RightEyeOuterU / div,
		MouthLeftU:      v.MouthLeftU / div,
		MouthRightU:     v.MouthRightU / div,
		HairTopV:        v.HairTopV / div,
		HairlineV:       v.HairlineV / div,
		BrowV:           v.BrowV / div,
		EyeTopV:         v.EyeTopV / div,
		EyeV:            v.EyeV / div,
		EyeBottomV:      v.EyeBottomV / div,
		NoseTipV:        v.NoseTipV / div,
		UpperLipTopV:    v.UpperLipTopV / div,
		MouthV:          v.MouthV / div,
		LowerLipBottomV: v.LowerLipBottomV / div,
		ChinV:           v.ChinV / div,
		NeckSkinEndV:    v.NeckSkinEndV / div,
		EarTopV:         v.EarTopV / div,
		EarBottomV:      v.EarBottomV / div,
		SideNeckEndV:    v.SideNeckEndV / div,
	}
	return lm, true
}

// isPlausibleVisionLandmarks rejects anatomically impossible VLM readouts (e.g.
// nostrils reported as mouth_v, or [0..1] values not scaled) so a bad vision
// result falls back to the deterministic heuristic.
func isPlausibleVisionLandmarks(vlm GoldeneyeDetectedLandmarks) bool {
	if vlm.EyeV < 0.20 || vlm.EyeV > 0.56 {
		return false
	}
	eyeSpan := vlm.RightEyeU - vlm.LeftEyeU
	if eyeSpan < 0.10 || eyeSpan > 0.34 {
		return false
	}
	eyeToMouth := vlm.MouthV - vlm.EyeV
	if eyeToMouth < 0.12 || eyeToMouth > 0.33 {
		return false
	}
	if vlm.NoseTipV <= vlm.EyeV+0.04 || vlm.NoseTipV >= vlm.MouthV-0.03 {
		return false
	}
	if vlm.ChinV < vlm.MouthV+0.05 {
		return false
	}
	if vlm.NeckSkinEndV < vlm.ChinV+0.03 {
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// OpenAI vision pass (Tier 1A).
// ---------------------------------------------------------------------------

func openAIVision(ctx context.Context, opts GoldeneyeAlignOptions, rulerPNG []byte, prompt string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(opts.OpenAIBaseURL), "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	payload := map[string]any{
		"model":       "gpt-4o-mini",
		"temperature": 0,
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": prompt},
					map[string]any{"type": "image_url", "image_url": map[string]any{
						"url":    "data:image/png;base64," + base64.StdEncoding.EncodeToString(rulerPNG),
						"detail": "high",
					}},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(opts.OpenAIAPIKey))
	httpc := opts.HTTPClient
	if httpc == nil {
		httpc = &http.Client{Timeout: 25 * time.Second}
	}
	resp, err := origin.KeepSecrets(httpc).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("vision: upstream %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("vision: empty response")
	}
	return parsed.Choices[0].Message.Content, nil
}

// scaleTo nearest-neighbor scales src into a square size x size RGBA image.
func scaleTo(src image.Image, size int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	sb := src.Bounds()
	sw := float64(sb.Dx())
	sh := float64(sb.Dy())
	for y := 0; y < size; y++ {
		sy := sb.Min.Y + int((float64(y)+0.5)/float64(size)*sh)
		if sy >= sb.Max.Y {
			sy = sb.Max.Y - 1
		}
		for x := 0; x < size; x++ {
			sx := sb.Min.X + int((float64(x)+0.5)/float64(size)*sw)
			if sx >= sb.Max.X {
				sx = sb.Max.X - 1
			}
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

// ---------------------------------------------------------------------------
// Pure-Go deterministic face-pelt landmark detector (Tier 2).
// ---------------------------------------------------------------------------

// fgrid is a downsampled float RGB/luminance working grid.
type fgrid struct {
	w, h    int
	r, g, b []float32
	l       []float32
}

func (g *fgrid) idx(x, y int) int { return y*g.w + x }

func newFGrid(src image.Image, size int) *fgrid {
	if size <= 0 {
		size = 256
	}
	g := &fgrid{w: size, h: size}
	g.r = make([]float32, size*size)
	g.g = make([]float32, size*size)
	g.b = make([]float32, size*size)
	g.l = make([]float32, size*size)
	sb := src.Bounds()
	sw := float64(sb.Dx())
	sh := float64(sb.Dy())
	for y := 0; y < size; y++ {
		v := (float64(y) + 0.5) / float64(size)
		for x := 0; x < size; x++ {
			u := (float64(x) + 0.5) / float64(size)
			sx := sb.Min.X + int(u*sw)
			sy := sb.Min.Y + int(v*sh)
			if sx >= sb.Max.X {
				sx = sb.Max.X - 1
			}
			if sy >= sb.Max.Y {
				sy = sb.Max.Y - 1
			}
			r, gr, b, _ := src.At(sx, sy).RGBA()
			fr := float32(r>>8) / 255
			fg := float32(gr>>8) / 255
			fb := float32(b>>8) / 255
			i := g.idx(x, y)
			g.r[i], g.g[i], g.b[i] = fr, fg, fb
			g.l[i] = 0.299*fr + 0.587*fg + 0.114*fb
		}
	}
	return g
}

// windowLum returns the mean luminance in a normalized window centered at (u,v).
func windowLum(g *fgrid, u, v, radius float64) float64 {
	x0 := int((u - radius) * float64(g.w))
	x1 := int((u + radius) * float64(g.w))
	y0 := int((v - radius) * float64(g.h))
	y1 := int((v + radius) * float64(g.h))
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	if y1 >= g.h {
		y1 = g.h - 1
	}
	var sum float64
	var n int
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			sum += float64(g.l[g.idx(x, y)])
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// bandLum returns the mean luminance of a horizontal band at row v spanning
// u in [uLo, uHi] (used for local mouth/nose contrast rather than a wide 2D
// window that gets fooled by jaw stubble).
func bandLum(g *fgrid, v float64, uLo, uHi float64) float64 {
	y := int(v * float64(g.h))
	if y < 0 {
		y = 0
	}
	if y >= g.h {
		y = g.h - 1
	}
	x0 := int(uLo * float64(g.w))
	x1 := int(uHi * float64(g.w))
	if x0 < 0 {
		x0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	var sum float64
	var n int
	for x := x0; x <= x1; x++ {
		sum += float64(g.l[g.idx(x, y)])
		n++
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// vertEdge returns mean |dL/dy| in a small window around (u,v).
func vertEdge(g *fgrid, u, v, radius float64) float64 {
	x0 := int((u - radius) * float64(g.w))
	x1 := int((u + radius) * float64(g.w))
	y0 := int((v - radius) * float64(g.h))
	y1 := int((v + radius) * float64(g.h))
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	if y1 >= g.h {
		y1 = g.h - 1
	}
	var sum float64
	var n int
	for y := y0; y < y1; y++ {
		for x := x0; x <= x1; x++ {
			sum += math.Abs(float64(g.l[g.idx(x, y+1)] - g.l[g.idx(x, y)]))
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// skinStats captures the central facial skin color distribution.
type skinStats struct {
	r, g, b float64
	std     float64
	lum     float64
}

// DetectGoldeneyeLandmarksHeuristic runs the pure-Go deterministic detector.
func DetectGoldeneyeLandmarksHeuristic(src image.Image) GoldeneyeDetectedLandmarks {
	g := newFGrid(src, 512)
	skin := estimateSkin(g)
	return detectGoldeneyeLandmarksHeuristicGrid(g, skin)
}

// detectGoldeneyeLandmarksHeuristicGrid runs the deterministic detector against
// a pre-built fgrid and central-skin distribution. It is factored out so the
// vision-verification path can compute the heuristic landmarks exactly once and
// share them with AlignGoldeneyeUVTexture without duplicating work.
func detectGoldeneyeLandmarksHeuristicGrid(g *fgrid, skin skinStats) GoldeneyeDetectedLandmarks {
	lm := GoldeneyeDetectedLandmarks{}

	// 3. Outer dark/uniform border margins.
	lm.PeltLeftU = detectLeftBorder(g)
	lm.PeltRightU = detectRightBorder(g)
	lm.HairTopV = detectTopBorder(g)

	// 4. Hairline (center band).
	lm.HairlineV = detectHairline(g, skin)

	// 5. Eye pair (detected BEFORE the mouth and neck so the neck-end scan can
	// be clamped strictly below the chin; the old top-down neck scan ran before
	// EyeV/MouthV were known and mistook lips/beard for a collar on canonical
	// scale pelts).
	vLo := lm.HairlineV + 0.06
	vHi := lm.HairlineV + 0.36
	eyeV, du := detectEyes(g, skin, vLo, vHi)
	lm.EyeV = eyeV
	lm.LeftEyeU = 0.5 - du
	lm.RightEyeU = 0.5 + du
	lm.CenterU = 0.5

	// Eye corner offsets scale with the intercanthal width (du), matching human
	// anatomy where intercanthal width ≈ 1 eye width, instead of the fixed
	// ±0.051/±0.053 that stretches narrow eye-pairs into a 3× "Frankenstein" nose.
	innerOffset := clampVal(du*0.50, 0.025, 0.051)
	outerOffset := clampVal(du*0.56, 0.028, 0.055)
	lm.LeftEyeInnerU = lm.LeftEyeU + innerOffset
	lm.RightEyeInnerU = lm.RightEyeU - innerOffset
	lm.LeftEyeOuterU = lm.LeftEyeU - outerOffset
	lm.RightEyeOuterU = lm.RightEyeU + outerOffset

	// 6. Mouth parting seam, scale-aware so it can never latch onto the nostrils.
	// Estimate the eye-to-mouth distance from the interpupillary distance and the
	// forehead height, then search a window strictly below the nostrils.
	ipd := 2 * du
	foreheadH := clampVal(eyeV-lm.HairlineV, 0.10, 0.24)
	expectedETM := clampVal(0.60*ipd+0.52*foreheadH, 0.145, 0.260)
	mLo := eyeV + 0.74*expectedETM
	mHi := math.Min(0.92, eyeV+1.35*expectedETM)
	if mHi < mLo+0.05 {
		mHi = mLo + 0.08
	}
	lm.MouthV = detectMouth(g, skin, mLo, mHi, lm.CenterU, eyeV, expectedETM)
	lm.MouthLeftU, lm.MouthRightU = measureMouthExtent(g, lm.MouthV, lm.CenterU, du)
	eyeToMouth := lm.MouthV - eyeV
	if eyeToMouth < 0.08 {
		eyeToMouth = 0.16
	}
	lm.EyeTopV = eyeV - clampVal(0.088*eyeToMouth, 0.013, 0.025)
	lm.EyeBottomV = eyeV + clampVal(0.092*eyeToMouth, 0.014, 0.025)
	lm.UpperLipTopV = lm.MouthV - clampVal(0.10*eyeToMouth, 0.015, 0.034)
	lm.LowerLipBottomV = lm.MouthV + clampVal(0.11*eyeToMouth, 0.016, 0.035)

	// Brow band sampled over BOTH eyes (never the glabella at u=0.50).
	lm.BrowV = detectBrow(g, eyeV, eyeToMouth, lm.LeftEyeU, lm.RightEyeU)

	// 7. Nose tip / sub-nasal shadow, scaled by the measured eye-to-mouth distance.
	nLo := eyeV + 0.42*eyeToMouth
	nHi := eyeV + 0.66*eyeToMouth
	if nHi < nLo+0.03 {
		nHi = nLo + 0.04
	}
	lm.NoseTipV = detectNoseTip(g, nLo, nHi, eyeV+0.50*eyeToMouth)

	// 8. Neck skin end (BOTTOM-UP), now that EyeV & MouthV are known. The floor
	// keeps NeckSkinEndV strictly below the chin so it can never sit inside the
	// lips or philtrum even when the mouth estimate is noisy.
	neckFloor := lm.MouthV + 0.48*eyeToMouth
	lm.NeckSkinEndV = detectNeckEnd(g, skin, 0.40, 0.60, 0.015)
	if lm.NeckSkinEndV < neckFloor {
		lm.NeckSkinEndV = neckFloor
	}
	lm.SideNeckEndV = detectSideNeckEnd(g, skin)
	if lm.SideNeckEndV < neckFloor {
		lm.SideNeckEndV = neckFloor
	}

	// 9. Chin (needs the neck end for its upper clamp).
	cLo := lm.MouthV + 0.38*eyeToMouth
	cHi := math.Min(lm.NeckSkinEndV-0.02, lm.MouthV+0.68*eyeToMouth)
	if cHi < cLo+0.02 {
		cHi = cLo + 0.04
	}
	defChin := lm.MouthV + 0.51*eyeToMouth
	lm.ChinV = detectChin(g, cLo, cHi, defChin)

	// 9. Side pelt / ears, searched over [eyeV-0.02 .. MouthV] (NOT hardcoded
	// 0.40..0.55, which misses ears on upward-shifted textures).
	lm.EarsPresent = sideSkinCoverage(g, skin, eyeV, lm.MouthV) > 0.5
	if lm.EarsPresent {
		earVTop := eyeV - 0.02
		earVBot := lm.MouthV
		lm.LeftEarU = detectEarU(g, 0.16, 0.25, 0.205, earVTop, earVBot)
		lm.RightEarU = detectEarU(g, 0.75, 0.84, 0.795, earVTop, earVBot)
		lm.EarTopV = earVTop
		earDef := eyeV + 0.76*(lm.MouthV-eyeV)
		lm.EarBottomV = detectEarBottomV(g, lm.LeftEarU, lm.RightEarU, earVTop, earVBot, earDef)
		// Side neck skin ends before the ear-to-jaw taper reaches the jacket.
		earNeckEnd := lm.EarBottomV + 1.25*(lm.EarBottomV-lm.EarTopV)
		if lm.SideNeckEndV > earNeckEnd {
			lm.SideNeckEndV = earNeckEnd
		}
	}

	return lm
}

func estimateSkin(g *fgrid) skinStats {
	var rs, gs, bs []float64
	for y := int(0.22 * float64(g.h)); y < int(0.52*float64(g.h)); y++ {
		for x := int(0.38 * float64(g.w)); x < int(0.62*float64(g.w)); x++ {
			i := g.idx(x, y)
			rs = append(rs, float64(g.r[i]))
			gs = append(gs, float64(g.g[i]))
			bs = append(bs, float64(g.b[i]))
		}
	}
	// Sort by luminance to trim darkest 25% and brightest 5%.
	type px struct{ r, g, b, l float64 }
	arr := make([]px, len(rs))
	for i := range rs {
		arr[i] = px{rs[i], gs[i], bs[i], 0.299*rs[i] + 0.587*gs[i] + 0.114*bs[i]}
	}
	sort.Slice(arr, func(i, j int) bool { return arr[i].l < arr[j].l })
	n := len(arr)
	if n == 0 {
		return skinStats{r: 0.78, g: 0.60, b: 0.48, std: 0.25, lum: 0.62}
	}
	lo := n / 4
	hi := int(float64(n) * 0.95)
	if hi <= lo {
		hi = n
	}
	var sumR, sumG, sumB, sumL float64
	var cnt int
	for i := lo; i < hi; i++ {
		sumR += arr[i].r
		sumG += arr[i].g
		sumB += arr[i].b
		sumL += arr[i].l
		cnt++
	}
	if cnt == 0 {
		cnt = 1
	}
	mr := sumR / float64(cnt)
	mg := sumG / float64(cnt)
	mb := sumB / float64(cnt)
	ml := sumL / float64(cnt)
	var varSum float64
	for i := lo; i < hi; i++ {
		dr := arr[i].r - mr
		dg := arr[i].g - mg
		db := arr[i].b - mb
		varSum += dr*dr + dg*dg + db*db
	}
	std := math.Sqrt(varSum / float64(cnt))
	if std < 0.08 {
		std = 0.08
	}
	return skinStats{r: mr, g: mg, b: mb, std: std, lum: ml}
}

// isSkin reports whether an RGB pixel matches the estimated skin distribution.
func isSkin(s skinStats, r, g, b float64) bool {
	dr := r - s.r
	dg := g - s.g
	db := b - s.b
	dist := math.Sqrt(dr*dr + dg*dg + db*db)
	if dist <= s.std*3.2 {
		return true
	}
	lum := 0.299*r + 0.587*g + 0.114*b
	return lum >= s.lum*0.5 && lum <= s.lum*1.45 && dist <= s.std*4.0
}

// isNeckSkin is a more tolerant skin test for the lower neck/jaw bands used by
// bottom-up collar detection. It accepts shaded or stubbled neck skin that the
// forehead isSkin would reject, while still rejecting black/dark collars, bright
// low-saturation shirts, cold/colored clothing, and large hue/RGB deviations.
func isNeckSkin(s skinStats, r, g, b float64) bool {
	lum := 0.299*r + 0.587*g + 0.114*b
	if lum < 0.36*s.lum {
		return false // pitch-black / dark collar or border
	}
	if lum > 1.55*s.lum {
		// Bright white shirt: reject when the color is desaturated (a bright
		// warm skin highlight keeps high saturation).
		mx := math.Max(r, math.Max(g, b))
		mn := math.Min(r, math.Min(g, b))
		sat := 0.0
		if mx > 0 {
			sat = (mx - mn) / mx
		}
		if sat < 0.35 {
			return false
		}
	}
	if b > r || g > r+0.04 {
		return false // cold/colored clothing (warm skin has R >= G >= B)
	}
	dr := r - s.r
	dg := g - s.g
	db := b - s.b
	dist := math.Sqrt(dr*dr + dg*dg + db*db)
	maxDist := s.std * 4.2
	if maxDist < 0.24 {
		maxDist = 0.24
	}
	return dist <= maxDist
}

func rowSkinFraction(g *fgrid, s skinStats, y int, uLo, uHi float64) float64 {
	x0 := int(uLo * float64(g.w))
	x1 := int(uHi * float64(g.w))
	if x0 < 0 {
		x0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	var skin, total int
	for x := x0; x <= x1; x++ {
		i := g.idx(x, y)
		if isSkin(s, float64(g.r[i]), float64(g.g[i]), float64(g.b[i])) {
			skin++
		}
		total++
	}
	if total == 0 {
		return 0
	}
	return float64(skin) / float64(total)
}

// rowNeckSkinFraction is rowSkinFraction using the more tolerant isNeckSkin test,
// for bottom-up neck/collar detection.
func rowNeckSkinFraction(g *fgrid, s skinStats, y int, uLo, uHi float64) float64 {
	x0 := int(uLo * float64(g.w))
	x1 := int(uHi * float64(g.w))
	if x0 < 0 {
		x0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	var skin, total int
	for x := x0; x <= x1; x++ {
		i := g.idx(x, y)
		if isNeckSkin(s, float64(g.r[i]), float64(g.g[i]), float64(g.b[i])) {
			skin++
		}
		total++
	}
	if total == 0 {
		return 0
	}
	return float64(skin) / float64(total)
}

func detectLeftBorder(g *fgrid) float64 {
	// Near-uniform dark border at left edge columns.
	for x := 0; x < int(0.06*float64(g.w)); x++ {
		var mean, varSum float64
		var n int
		for y := 0; y < g.h; y++ {
			l := float64(g.l[g.idx(x, y)])
			mean += l
			n++
		}
		mean /= float64(n)
		for y := 0; y < g.h; y++ {
			l := float64(g.l[g.idx(x, y)])
			varSum += (l - mean) * (l - mean)
		}
		if math.Sqrt(varSum/float64(n)) > 0.04 {
			return float64(x) / float64(g.w)
		}
	}
	return 0
}

func detectRightBorder(g *fgrid) float64 {
	for x := g.w - 1; x >= int(0.94*float64(g.w)); x-- {
		var mean, varSum float64
		var n int
		for y := 0; y < g.h; y++ {
			l := float64(g.l[g.idx(x, y)])
			mean += l
			n++
		}
		mean /= float64(n)
		for y := 0; y < g.h; y++ {
			l := float64(g.l[g.idx(x, y)])
			varSum += (l - mean) * (l - mean)
		}
		if math.Sqrt(varSum/float64(n)) > 0.04 {
			// x is the first non-border column from the right; its right edge is
			// the pelt's right U coordinate (a margin width would fold the warp).
			return float64(x+1) / float64(g.w)
		}
	}
	return 1.0
}

func detectTopBorder(g *fgrid) float64 {
	for y := 0; y < int(0.06*float64(g.h)); y++ {
		var mean, varSum float64
		var n int
		for x := 0; x < g.w; x++ {
			l := float64(g.l[g.idx(x, y)])
			mean += l
			n++
		}
		mean /= float64(n)
		for x := 0; x < g.w; x++ {
			l := float64(g.l[g.idx(x, y)])
			varSum += (l - mean) * (l - mean)
		}
		if math.Sqrt(varSum/float64(n)) > 0.04 {
			return float64(y) / float64(g.h)
		}
	}
	return 0
}

func detectHairline(g *fgrid, s skinStats) float64 {
	y0 := int(0.06 * float64(g.h))
	y1 := int(0.34 * float64(g.h))
	streak := 0
	for y := y0; y <= y1; y++ {
		if rowSkinFraction(g, s, y, 0.40, 0.60) > 0.55 {
			streak++
		} else {
			streak = 0
		}
		if streak >= 3 {
			return float64(y-streak+1) / float64(g.h)
		}
	}
	return 0.25
}

// detectNeckEnd scans BOTTOM-UP from v ≈ 0.99 to find the lowest bare neck skin.
// It returns the v of the skin/collar boundary (minus backoff) when a collar is
// present, or ≈0.995 when neck skin reaches the very bottom (no collar). Scanning
// upward means it never walks through the mustache/lips/beard above the neck.
func detectNeckEnd(g *fgrid, s skinStats, uLo, uHi, backoff float64) float64 {
	yStart := int(0.99 * float64(g.h))
	streak := 0
	for y := yStart; y >= 0; y-- {
		if rowNeckSkinFraction(g, s, y, uLo, uHi) >= 0.45 {
			streak++
		} else {
			streak = 0
		}
		if streak >= 4 {
			bottom := y + streak - 1
			if bottom >= yStart-3 {
				// Neck skin extends to the bottom edge: no collar present.
				return 0.995
			}
			v := float64(bottom+1)/float64(g.h) - backoff
			if v < 0.42 {
				v = 0.42
			}
			return v
		}
	}
	return 0.995
}

// detectSideNeckEnd mirrors detectNeckEnd over the side neck bands (u 0.14..0.24
// and 0.76..0.86), also scanning bottom-up so it cannot stop at ear/jaw shading.
func detectSideNeckEnd(g *fgrid, s skinStats) float64 {
	yStart := int(0.99 * float64(g.h))
	streak := 0
	for y := yStart; y >= 0; y-- {
		f := 0.5 * (rowNeckSkinFraction(g, s, y, 0.14, 0.24) + rowNeckSkinFraction(g, s, y, 0.76, 0.86))
		if f >= 0.45 {
			streak++
		} else {
			streak = 0
		}
		if streak >= 4 {
			bottom := y + streak - 1
			if bottom >= yStart-3 {
				return 0.995
			}
			v := float64(bottom+1)/float64(g.h) - 0.020
			if v < 0.42 {
				v = 0.42
			}
			return v
		}
	}
	return 0.995
}

// eyePairScore scores a candidate symmetric eye pair at (v, du), distinguishing
// eyes from eyebrows cleanly: the iris is dark, the sclera/canthus on BOTH
// flanks of each iris is brighter, and clean cheek skin lies immediately below.
func eyePairScore(g *fgrid, s skinStats, v, du float64) float64 {
	lx, rx := 0.5-du, 0.5+du

	// Tight iris luminance so du latches onto the true pupil/iris centers.
	irisLum := 0.5 * (windowLum(g, lx, v, 0.009) + windowLum(g, rx, v, 0.009))

	// Require brighter sclera/canthus on BOTH flanks of each iris (min, not avg,
	// so a dark eyebrow tip on one side can't be masked by bright glabella skin).
	lMinFlank := math.Min(windowLum(g, lx-0.019, v, 0.007), windowLum(g, lx+0.019, v, 0.007))
	rMinFlank := math.Min(windowLum(g, rx-0.019, v, 0.007), windowLum(g, rx+0.019, v, 0.007))
	bothFlankContrast := 0.5*(lMinFlank+rMinFlank) - irisLum

	// Require clean cheek skin immediately below v (disqualifies eyebrows, which
	// have the dark eye below them, without penalizing a dark brow above).
	below1 := 0.5 * (windowLum(g, lx, v+0.024, 0.016) + windowLum(g, rx, v+0.024, 0.016))
	below2 := 0.5 * (windowLum(g, lx, v+0.036, 0.016) + windowLum(g, rx, v+0.036, 0.016))
	cheekBelow := math.Min(below1, below2)
	cheekContrast := cheekBelow - irisLum

	edge := 0.5 * (vertEdge(g, lx, v, 0.016) + vertEdge(g, rx, v, 0.016))
	// The nose bridge between the eyes is brighter than the irises.
	centerBridge := windowLum(g, 0.5, v, 0.018) - irisLum

	return 1.3*cheekContrast + 1.8*bothFlankContrast + 0.8*edge + 0.5*centerBridge
}

func detectEyes(g *fgrid, s skinStats, vLo, vHi float64) (float64, float64) {
	bestV, bestDU := vLo+(vHi-vLo)*0.5, 0.095
	best := math.Inf(-1)
	for v := vLo; v <= vHi; v += 0.004 {
		for du := 0.062; du <= 0.140; du += 0.003 {
			sc := eyePairScore(g, s, v, du)
			if sc > best {
				best = sc
				bestV = v
				bestDU = du
			}
		}
	}
	return refineEyeCenters(g, bestV, bestDU)
}

// refineEyeCenters refines a coarse symmetric eye-center estimate (eyeV, du) to
// sub-pixel accuracy by independently locating each eye's dark iris/pupil core
// and re-averaging. The refinement shift is sanity-clamped so it can never jump
// from a true pupil up to an eyebrow or lash line.
func refineEyeCenters(g *fgrid, eyeV, du float64) (float64, float64) {
	lx, rx := 0.5-du, 0.5+du
	lu, lv := refineEyeCenter(g, lx, eyeV)
	ru, rv := refineEyeCenter(g, rx, eyeV)
	refV := 0.5 * (lv + rv)
	refDU := 0.5 * ((0.5 - lu) + (ru - 0.5))

	dV := refV - eyeV
	if dV > 0.018 {
		refV = eyeV + 0.018
	} else if dV < -0.018 {
		refV = eyeV - 0.018
	}
	dDU := refDU - du
	if dDU > 0.016 {
		refDU = du + 0.016
	} else if dDU < -0.016 {
		refDU = du - 0.016
	}
	return refV, refDU
}

// refineEyeCenter locates the dark iris/pupil core around a coarse eye center
// (cu, cv): it finds the darkest 3x3 patch in a tight ±0.022 window, then takes
// the darkness-weighted centroid of pixels at or below the adaptive dark-core
// threshold, restricted to ±0.018 of that darkest patch so lashes/brows cannot
// pull the centroid off the pupil.
func refineEyeCenter(g *fgrid, cu, cv float64) (float64, float64) {
	x0 := int((cu - 0.022) * float64(g.w))
	x1 := int((cu + 0.022) * float64(g.w))
	y0 := int((cv - 0.022) * float64(g.h))
	y1 := int((cv + 0.022) * float64(g.h))
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 >= g.w {
		x1 = g.w - 1
	}
	if y1 >= g.h {
		y1 = g.h - 1
	}

	minL := math.Inf(1)
	var lums []float64
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			l := float64(g.l[g.idx(x, y)])
			lums = append(lums, l)
			if l < minL {
				minL = l
			}
		}
	}
	if len(lums) == 0 {
		return cu, cv
	}
	sort.Float64s(lums)
	hiL := lums[int(float64(len(lums))*0.75)]
	if hiL <= minL {
		hiL = minL + 0.05
	}
	thresh := minL + 0.25*(hiL-minL)

	// Darkest 3x3 patch center.
	bestPX, bestPY := -1, -1
	bestPLum := math.Inf(1)
	for y := y0; y+2 <= y1; y++ {
		for x := x0; x+2 <= x1; x++ {
			var s float64
			for dy := 0; dy < 3; dy++ {
				for dx := 0; dx < 3; dx++ {
					s += float64(g.l[g.idx(x+dx, y+dy)])
				}
			}
			s /= 9
			if s < bestPLum {
				bestPLum = s
				bestPX = x + 1
				bestPY = y + 1
			}
		}
	}
	if bestPX < 0 {
		return cu, cv
	}

	r := 0.018 * float64(g.w)
	var sumW, sumU, sumV float64
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			if math.Abs(float64(x-bestPX)) > r || math.Abs(float64(y-bestPY)) > r {
				continue
			}
			l := float64(g.l[g.idx(x, y)])
			if l <= thresh {
				w := (thresh - l) * (thresh - l)
				sumW += w
				sumU += w * float64(x)
				sumV += w * float64(y)
			}
		}
	}
	if sumW <= 0 {
		return cu, cv
	}
	return (sumU / sumW) / float64(g.w), (sumV / sumW) / float64(g.h)
}

func detectBrow(g *fgrid, eyeV, eyeToMouth, leftEyeU, rightEyeU float64) float64 {
	// Sample over the eyebrow arches (above each eye), never the bright glabella
	// skin at u=0.50 that lies between the brows and lets the detector latch onto
	// the upper eyelashes instead.
	y0 := int((eyeV - clampVal(0.32*eyeToMouth, 0.042, 0.088)) * float64(g.h))
	y1 := int((eyeV - clampVal(0.16*eyeToMouth, 0.024, 0.045)) * float64(g.h))
	if y0 < 0 {
		y0 = 0
	}
	best := y0
	bestLum := math.Inf(1)
	for y := y0; y <= y1; y++ {
		v := float64(y) / float64(g.h)
		l := 0.5 * (bandLum(g, v, leftEyeU-0.032, leftEyeU+0.032) + bandLum(g, v, rightEyeU-0.032, rightEyeU+0.032))
		if l < bestLum {
			bestLum = l
			best = y
		}
	}
	return float64(best) / float64(g.h)
}

// mouthEvidenceScore is the pixel-only evidence that a horizontal mouth parting
// seam sits at v (local vertical trough + vertical edge + lip redness excess -
// nostril columella penalty). It deliberately omits the anatomical prior so it
// can be used to verify/refine a VLM readout against actual image pixels.
func mouthEvidenceScore(g *fgrid, s skinStats, v, centerU float64) float64 {
	troughU0, troughU1 := centerU-0.065, centerU+0.065
	troughNarrow := 0.5*(bandLum(g, v-0.012, troughU0, troughU1)+bandLum(g, v+0.012, troughU0, troughU1)) -
		bandLum(g, v, troughU0, troughU1)
	troughWide := 0.5*(bandLum(g, v-0.032, troughU0, troughU1)+bandLum(g, v+0.032, troughU0, troughU1)) -
		bandLum(g, v, troughU0, troughU1)
	localTrough := math.Max(0, 0.55*troughNarrow+0.45*troughWide)

	// Horizontal lip seam has |dL/dy| >> |dL/dx|.
	vEdge := vertEdge(g, centerU, v, 0.045)

	lipU0, lipU1 := centerU-0.055, centerU+0.055
	baseRG := s.r - s.g
	lipRedExcess := math.Max(0, 0.5*(rowRGminusG(g, v-0.010, lipU0, lipU1)+rowRGminusG(g, v+0.010, lipU0, lipU1))-baseRG)

	// A mouth seam is dark right through centerU, whereas two nostrils have a
	// bright columella at centerU flanked by two black holes.
	centerColumella := windowLum(g, centerU, v, 0.010) -
		0.5*(windowLum(g, centerU-0.032, v, 0.010)+windowLum(g, centerU+0.032, v, 0.010))
	nostrilPenalty := math.Max(0, centerColumella)

	return 2.8*localTrough + 0.9*vEdge + 2.2*lipRedExcess - 2.0*nostrilPenalty
}

func mouthScore(g *fgrid, s skinStats, v, centerU, eyeV, expectedETM float64) float64 {
	// The parting seam is a narrow, very dark horizontal line with warm reddish
	// lips above/below. Score it with a multi-scale LOCAL vertical trough, a
	// horizontal-line vertical gradient (|dL/dy|, not |dL/dx| which is high on
	// two separate nostril holes), lip vermilion redness excess over baseline
	// skin redness, a center-continuity anti-nostril guard, and a gentle
	// anatomical prior around eyeV + expectedETM.
	priorPenalty := 12.0 * (v - (eyeV + expectedETM)) * (v - (eyeV + expectedETM))
	return mouthEvidenceScore(g, s, v, centerU) - priorPenalty
}

// rowRGminusG returns the mean (R - G) redness across a horizontal band, used
// as the lip-redness cue for the mouth parting line.
func rowRGminusG(g *fgrid, v float64, uLo, uHi float64) float64 {
	y := int(v * float64(g.h))
	if y < 0 {
		y = 0
	}
	if y >= g.h {
		y = g.h - 1
	}
	x0 := int(uLo * float64(g.w))
	x1 := int(uHi * float64(g.w))
	var sumR, sumG float64
	var n int
	for x := x0; x <= x1; x++ {
		i := g.idx(x, y)
		sumR += float64(g.r[i])
		sumG += float64(g.g[i])
		n++
	}
	if n == 0 {
		return 0
	}
	return (sumR - sumG) / float64(n)
}

func detectMouth(g *fgrid, s skinStats, vLo, vHi, centerU, eyeV, expectedETM float64) float64 {
	best := vLo + (vHi-vLo)*0.5
	bestSc := math.Inf(-1)
	for v := vLo; v <= vHi; v += 0.004 {
		sc := mouthScore(g, s, v, centerU, eyeV, expectedETM)
		if sc > bestSc {
			bestSc = sc
			best = v
		}
	}
	return best
}

func measureMouthExtent(g *fgrid, mouthV, centerU, du float64) (float64, float64) {
	// Minimum luminance in a thin vertical strip around the mouth row, averaged
	// over a tiny 3-pixel horizontal span to suppress noise while still finding
	// the thin tapered mouth corners.
	stripMin := func(u float64) float64 {
		y0 := int((mouthV - 0.006) * float64(g.h))
		y1 := int((mouthV + 0.006) * float64(g.h))
		if y0 < 0 {
			y0 = 0
		}
		if y1 >= g.h {
			y1 = g.h - 1
		}
		x0 := int((u - 0.003) * float64(g.w))
		x1 := int((u + 0.003) * float64(g.w))
		if x0 < 0 {
			x0 = 0
		}
		if x1 >= g.w {
			x1 = g.w - 1
		}
		mn := math.Inf(1)
		for y := y0; y <= y1; y++ {
			var s float64
			var n int
			for x := x0; x <= x1; x++ {
				s += float64(g.l[g.idx(x, y)])
				n++
			}
			if n == 0 {
				continue
			}
			if s/float64(n) < mn {
				mn = s / float64(n)
			}
		}
		return mn
	}

	// Local surround skin above and below the seam row.
	surround := func(u float64) float64 {
		return 0.5 * (bandLum(g, mouthV-0.028, u-0.006, u+0.006) + bandLum(g, mouthV+0.028, u-0.006, u+0.006))
	}

	centerDrop := surround(centerU) - stripMin(centerU)
	if centerDrop < 0.01 {
		centerDrop = 0.01
	}

	// Walk outward from the center until the dark parting seam terminates (a
	// small 1-step gap tolerance rides over tiny lip creases).
	measureHalf := func(dir float64) float64 {
		last := 0.0
		gaps := 0
		for d := 0.010; d <= 0.125; d += 0.002 {
			u := centerU + dir*d
			if surround(u)-stripMin(u) >= 0.28*centerDrop {
				last = d
				gaps = 0
			} else {
				gaps++
				if gaps > 1 {
					break
				}
			}
		}
		return last
	}
	leftHalf := measureHalf(-1)
	rightHalf := measureHalf(1)

	// Clamp to anatomically safe bounds relative to the eye half-span du so a
	// thin seam can never stretch the lips > 1.5x horizontally.
	lo := clampVal(du*0.74, 0.058, 0.090)
	hi := clampVal(du*1.32, 0.085, 0.125)
	defHalf := clampVal(du*0.92, lo, hi)
	if leftHalf <= 0 && rightHalf <= 0 {
		return centerU - defHalf, centerU + defHalf
	}
	if leftHalf <= 0 {
		leftHalf = rightHalf
	}
	if rightHalf <= 0 {
		rightHalf = leftHalf
	}
	half := clampVal(0.5*(leftHalf+rightHalf), lo, hi)
	return centerU - half, centerU + half
}

// bestLocalEyeScore searches a small window around (v, du) for the best local
// eye-pair peak, returning (bestV, bestDU, bestScore).
func bestLocalEyeScore(g *fgrid, s skinStats, v, du float64) (float64, float64, float64) {
	bestV, bestDU := v, du
	best := math.Inf(-1)
	for dv := -0.030; dv <= 0.030; dv += 0.002 {
		for ddu := -0.020; ddu <= 0.020; ddu += 0.002 {
			vv := v + dv
			d := du + ddu
			if vv < 0.04 || vv > 0.96 || d < 0.03 || d > 0.20 {
				continue
			}
			sc := eyePairScore(g, s, vv, d)
			if sc > best {
				best = sc
				bestV = vv
				bestDU = d
			}
		}
	}
	return bestV, bestDU, best
}

// bestLocalMouthScore searches a small vertical window around v for the best
// pixel-only mouth-seam evidence, returning (bestV, bestScore).
func bestLocalMouthScore(g *fgrid, s skinStats, v, centerU float64) (float64, float64) {
	bestV := v
	best := math.Inf(-1)
	for dv := -0.028; dv <= 0.028; dv += 0.002 {
		vv := v + dv
		if vv < 0.04 || vv > 0.96 {
			continue
		}
		sc := mouthEvidenceScore(g, s, vv, centerU)
		if sc > best {
			best = sc
			bestV = vv
		}
	}
	return bestV, best
}

// verifyAndRefineVisionLandmarks cross-checks a VLM readout against actual image
// pixels and, when accepted, refines its eye centers and mouth seam to local
// sub-pixel peaks. It returns false to reject a readout that parroted canonical
// coordinates or otherwise missed the real features, so the caller falls back
// to the deterministic heuristic.
func verifyAndRefineVisionLandmarks(g *fgrid, skin skinStats, vlm, hlm GoldeneyeDetectedLandmarks) (GoldeneyeDetectedLandmarks, bool) {
	vlmDU := 0.5 * (vlm.RightEyeU - vlm.LeftEyeU)
	bestEyeV, bestEyeDU, vlmEyeScore := bestLocalEyeScore(g, skin, vlm.EyeV, vlmDU)

	hlmDU := 0.5 * (hlm.RightEyeU - hlm.LeftEyeU)
	_, _, hlmEyeScore := bestLocalEyeScore(g, skin, hlm.EyeV, hlmDU)

	// If the heuristic found strong eyes but the VLM's best local eye peak is far
	// weaker, the VLM parroted canonical coords (landing on cheek skin) instead of
	// the real eyes.
	if hlmEyeScore > 0.18 && (vlmEyeScore < 0.50*hlmEyeScore || vlmEyeScore < 0.06) {
		return vlm, false
	}

	// Refine the accepted eye centers sub-pixel and shift the eye-opening and
	// eye-corner bounds consistently with the refined centers.
	eyeV, du := refineEyeCenters(g, bestEyeV, bestEyeDU)
	dEyeV := eyeV - vlm.EyeV
	dLeftU := (0.5 - du) - vlm.LeftEyeU
	dRightU := (0.5 + du) - vlm.RightEyeU
	vlm.EyeV = eyeV
	vlm.EyeTopV += dEyeV
	vlm.EyeBottomV += dEyeV
	vlm.LeftEyeU = 0.5 - du
	vlm.RightEyeU = 0.5 + du
	vlm.LeftEyeOuterU += dLeftU
	vlm.LeftEyeInnerU += dLeftU
	vlm.RightEyeInnerU += dRightU
	vlm.RightEyeOuterU += dRightU

	// Mouth verification: compare the VLM's best local seam evidence against the
	// heuristic's seam evidence at the heuristic's mouth row.
	bestMouthV, vlmMouthEv := bestLocalMouthScore(g, skin, vlm.MouthV, vlm.CenterU)
	hlmMouthEv := mouthEvidenceScore(g, skin, hlm.MouthV, hlm.CenterU)
	if hlmMouthEv > 0.12 && math.Abs(vlm.MouthV-hlm.MouthV) > 0.035 && vlmMouthEv < 0.45*hlmMouthEv {
		return vlm, false
	}

	// Snap the mouth seam to the refined local peak and shift the lip bounds by
	// the same small delta.
	dMouthV := bestMouthV - vlm.MouthV
	vlm.MouthV = bestMouthV
	vlm.UpperLipTopV += dMouthV
	vlm.LowerLipBottomV += dMouthV

	return vlm, true
}

func detectNoseTip(g *fgrid, vLo, vHi, def float64) float64 {
	// The nose tip is the sub-nasal shadow: a broad, slightly darkened band just
	// ABOVE the nostrils. Score a local vertical trough plus vertical edge detail,
	// with a quadratic preference toward the anatomical nose-tip default AND a
	// columella penalty, so the two pitch-black nostril holes (bright center
	// flanked by dark holes) can't hijack a raw minimum-luminance scan.
	best := def
	bestScore := math.Inf(-1)
	for v := vLo; v <= vHi; v += 0.004 {
		trough := 0.5*(bandLum(g, v-0.018, 0.44, 0.56)+bandLum(g, v+0.018, 0.44, 0.56)) -
			bandLum(g, v, 0.44, 0.56)
		e := vertEdge(g, 0.5, v, 0.03)
		centerColumella := windowLum(g, 0.5, v, 0.010) -
			0.5*(windowLum(g, 0.5-0.032, v, 0.010)+windowLum(g, 0.5+0.032, v, 0.010))
		nostrilPenalty := math.Max(0, centerColumella)
		d := v - def
		score := 2.0*math.Max(0, trough) + 0.6*e - 30.0*d*d - 2.0*nostrilPenalty
		if score > bestScore {
			bestScore = score
			best = v
		}
	}
	return best
}

func detectChin(g *fgrid, vLo, vHi, defChin float64) float64 {
	// The chin crease is a horizontal shadow band. Score it by local trough plus
	// vertical edge detail with a gentle quadratic preference toward the
	// anatomical chin default, NOT a raw minimum-luminance scan that drifts down
	// the neck's downward shading gradient to cHi.
	best := defChin
	bestScore := math.Inf(-1)
	for v := vLo; v <= vHi; v += 0.004 {
		trough := 0.5*(bandLum(g, v-0.020, 0.40, 0.60)+bandLum(g, v+0.020, 0.40, 0.60)) -
			bandLum(g, v, 0.40, 0.60)
		e := vertEdge(g, 0.5, v, 0.04)
		d := v - defChin
		score := 2.0*math.Max(0, trough) + 0.8*e - 18.0*d*d
		if score > bestScore {
			bestScore = score
			best = v
		}
	}
	return best
}

func sideSkinCoverage(g *fgrid, s skinStats, eyeV, mouthV float64) float64 {
	y0 := int((eyeV - 0.04) * float64(g.h))
	y1 := int((mouthV + 0.08) * float64(g.h))
	if y0 < 0 {
		y0 = 0
	}
	if y1 >= g.h {
		y1 = g.h - 1
	}
	var skin, total int
	for y := y0; y <= y1; y++ {
		for _, band := range [][2]float64{{0.10, 0.25}, {0.75, 0.90}} {
			x0 := int(band[0] * float64(g.w))
			x1 := int(band[1] * float64(g.w))
			for x := x0; x <= x1; x++ {
				i := g.idx(x, y)
				if isSkin(s, float64(g.r[i]), float64(g.g[i]), float64(g.b[i])) {
					skin++
				}
				total++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(skin) / float64(total)
}

func detectEarU(g *fgrid, uLo, uHi, def, vLo, vHi float64) float64 {
	// Find the column in the side band with max vertical-edge detail energy,
	// searching over the caller-supplied vertical range [vLo..vHi].
	best := def
	bestE := math.Inf(-1)
	for u := uLo; u <= uHi; u += 0.004 {
		e := 0.0
		for v := vLo; v <= vHi; v += 0.008 {
			e += vertEdge(g, u, v, 0.02)
		}
		if e > bestE {
			bestE = e
			best = u
		}
	}
	return best
}

// detectEarBottomV finds the earlobe in the LOWER half of the eye-to-mouth span
// (never the upper helix/hairline junction), with a slight quadratic preference
// toward the anatomical earlobe default `def`.
func detectEarBottomV(g *fgrid, leftU, rightU, vTop, vBottom, def float64) float64 {
	vLo := vTop + 0.58*(vBottom-vTop)
	vHi := vBottom + 0.02
	best := def
	bestScore := math.Inf(-1)
	for v := vLo; v <= vHi; v += 0.006 {
		e := vertEdge(g, leftU, v, 0.025) + vertEdge(g, rightU, v, 0.025)
		d := v - def
		score := e - 2.0*d*d
		if score > bestScore {
			bestScore = score
			best = v
		}
	}
	if best < vLo {
		best = vLo
	}
	if best > vHi {
		best = vHi
	}
	return best
}

// ---------------------------------------------------------------------------
// Landmark validation & sanitization.
// ---------------------------------------------------------------------------

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// clampVal clamps x into [a, b].
func clampVal(x, a, b float64) float64 {
	if x < a {
		return a
	}
	if x > b {
		return b
	}
	return x
}

// smoothstep is the standard Hermite smoothstep over [a, b].
func smoothstep(a, b, x float64) float64 {
	t := clampVal((x-a)/(b-a), 0, 1)
	return t * t * (3 - 2*t)
}

// enforceMonotonic clamps ys so they are strictly increasing with a small gap.
func enforceMonotonic(ys []float64, gap float64) {
	if len(ys) == 0 {
		return
	}
	ys[0] = clamp01(ys[0])
	for i := 1; i < len(ys); i++ {
		ys[i] = clamp01(ys[i])
		if ys[i] <= ys[i-1]+gap {
			ys[i] = ys[i-1] + gap
		}
		if ys[i] > 0.99 {
			ys[i] = 0.99
		}
	}
}

func sanitizeLandmarks(lm GoldeneyeDetectedLandmarks) GoldeneyeDetectedLandmarks {
	// Normalize pelt bounds: a right-edge detector that returned a margin width
	// (or an unset 0) would otherwise fold the horizontal warp backwards.
	if lm.PeltRightU <= 0.5 {
		lm.PeltRightU = 1.0 - clampVal(lm.PeltLeftU, 0.0, 0.08)
	}
	lm.PeltLeftU = clampVal(lm.PeltLeftU, 0.0, 0.08)
	lm.PeltRightU = clampVal(lm.PeltRightU, 0.92, 1.0)

	// Vertical ordering.
	v := []float64{lm.HairTopV, lm.HairlineV, lm.BrowV, lm.EyeTopV, lm.EyeV, lm.EyeBottomV,
		lm.NoseTipV, lm.UpperLipTopV, lm.MouthV, lm.LowerLipBottomV, lm.ChinV}
	enforceMonotonic(v, 0.010)
	lm.HairTopV, lm.HairlineV, lm.BrowV, lm.EyeTopV, lm.EyeV, lm.EyeBottomV,
		lm.NoseTipV, lm.UpperLipTopV, lm.MouthV, lm.LowerLipBottomV, lm.ChinV =
		v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8], v[9], v[10]

	// Neck skin ends strictly above any collar, clamped below chin.
	lm.NeckSkinEndV = clamp01(lm.NeckSkinEndV)
	if lm.NeckSkinEndV <= lm.ChinV+0.03 {
		lm.NeckSkinEndV = lm.ChinV + 0.03
	}
	lm.SideNeckEndV = clampVal(lm.SideNeckEndV, lm.ChinV+0.02, lm.NeckSkinEndV)

	// Horizontal ordering (left-to-right), with symmetry stabilization.
	h := []float64{lm.LeftEyeOuterU, lm.LeftEyeU, lm.LeftEyeInnerU, lm.CenterU,
		lm.RightEyeInnerU, lm.RightEyeU, lm.RightEyeOuterU}
	enforceMonotonic(h, 0.010)
	lm.LeftEyeOuterU, lm.LeftEyeU, lm.LeftEyeInnerU, lm.CenterU,
		lm.RightEyeInnerU, lm.RightEyeU, lm.RightEyeOuterU =
		h[0], h[1], h[2], h[3], h[4], h[5], h[6]

	// Symmetry stabilization: average near-symmetric eye positions around 0.5.
	center := lm.CenterU
	if center < 0.01 || center > 0.99 {
		center = 0.5
	}
	lm.LeftEyeU = 0.5 * (lm.LeftEyeU + (center - (lm.RightEyeU - center)))
	lm.RightEyeU = 0.5 * (lm.RightEyeU + (center + (center - lm.LeftEyeU)))
	lm.LeftEyeInnerU = 0.5 * (lm.LeftEyeInnerU + (center - (lm.RightEyeInnerU - center)))
	lm.RightEyeInnerU = 0.5 * (lm.RightEyeInnerU + (center + (center - lm.LeftEyeInnerU)))
	lm.LeftEyeOuterU = 0.5 * (lm.LeftEyeOuterU + (center - (lm.RightEyeOuterU - center)))
	lm.RightEyeOuterU = 0.5 * (lm.RightEyeOuterU + (center + (center - lm.LeftEyeOuterU)))
	lm.MouthLeftU = 0.5 * (lm.MouthLeftU + (center - (lm.MouthRightU - center)))
	lm.MouthRightU = 0.5 * (lm.MouthRightU + (center + (center - lm.MouthLeftU)))

	// Soft safety floor: the mouth half-width must stay >= 0.68 * eye half-span
	// so neither Vision nor the heuristic can ever produce a frog-stretched
	// (>1.5x) mouth from a narrow mouth estimate.
	du := 0.5 * (lm.RightEyeU - lm.LeftEyeU)
	mouthHalf := 0.5 * (lm.MouthRightU - lm.MouthLeftU)
	if mouthHalf < 0.68*du {
		mouthHalf = 0.68 * du
		lm.MouthLeftU = center - mouthHalf
		lm.MouthRightU = center + mouthHalf
	}

	// Hard guard against a noisy VLM inner-canthus readout ever pinching the nose
	// bridge: the inner canthi must stay at least 0.42*du away from the face
	// center, so the nose bridge can never be stretched 3× horizontally.
	maxInner := center - 0.42*(center-lm.LeftEyeU)
	if lm.LeftEyeInnerU > maxInner {
		lm.LeftEyeInnerU = maxInner
	}
	minInner := center + 0.42*(lm.RightEyeU-center)
	if lm.RightEyeInnerU < minInner {
		lm.RightEyeInnerU = minInner
	}

	if lm.EarsPresent {
		lm.LeftEarU = clamp01(lm.LeftEarU)
		lm.RightEarU = clamp01(lm.RightEarU)
		if lm.LeftEarU >= lm.LeftEyeOuterU-0.04 {
			lm.LeftEarU = lm.LeftEyeOuterU - 0.05
		}
		if lm.RightEarU <= lm.RightEyeOuterU+0.04 {
			lm.RightEarU = lm.RightEyeOuterU + 0.05
		}
		lm.EarTopV = clamp01(lm.EarTopV)
		lm.EarBottomV = clamp01(lm.EarBottomV)
		// The earlobe sits in the lower half of the eye-to-mouth span; never let
		// EarBottomV collapse onto EarTopV.
		minEarBot := lm.EyeV + 0.50*(lm.MouthV-lm.EyeV)
		if lm.EarBottomV < minEarBot {
			lm.EarBottomV = minEarBot
		}
		if lm.EarTopV >= lm.EarBottomV {
			lm.EarTopV = lm.EarBottomV - 0.05
		}
	}
	return lm
}

// ---------------------------------------------------------------------------
// Iris color sampling.
// ---------------------------------------------------------------------------

func detectEyeColor(src image.Image, lm GoldeneyeDetectedLandmarks) string {
	sb := src.Bounds()
	sw := float64(sb.Dx())
	sh := float64(sb.Dy())
	type acc struct{ r, g, b, n float64 }
	var left, right acc
	sample := func(cu, cv float64, a *acc) {
		// Annulus radius 0.005..0.013 around the iris center.
		for angle := 0; angle < 360; angle += 6 {
			rad := float64(angle) * math.Pi / 180
			for rr := 0.005; rr <= 0.013; rr += 0.004 {
				u := cu + rr*math.Cos(rad)
				v := cv + rr*math.Sin(rad)
				x := sb.Min.X + int(u*sw)
				y := sb.Min.Y + int(v*sh)
				if x < sb.Min.X || x >= sb.Max.X || y < sb.Min.Y || y >= sb.Max.Y {
					continue
				}
				r, g, b, _ := src.At(x, y).RGBA()
				fr := float64(r >> 8)
				fg := float64(g >> 8)
				fb := float64(b >> 8)
				lum := 0.299*fr + 0.587*fg + 0.114*fb
				if lum < 24 || lum > 215 {
					continue // skip pupil/catchlight
				}
				a.r += fr
				a.g += fg
				a.b += fb
				a.n++
			}
		}
	}
	sample(lm.LeftEyeU, lm.EyeV, &left)
	sample(lm.RightEyeU, lm.EyeV, &right)
	total := left
	total.r += right.r
	total.g += right.g
	total.b += right.b
	total.n += right.n
	if total.n < 6 {
		return ""
	}
	r := uint8(total.r/total.n + 0.5)
	g := uint8(total.g/total.n + 0.5)
	b := uint8(total.b/total.n + 0.5)
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

// ---------------------------------------------------------------------------
// PCHIP (Fritsch–Carlson monotone cubic Hermite) 2D UV warp.
// ---------------------------------------------------------------------------

type pchip struct {
	xs, ys, ms []float64
	n          int
}

func newPCHIP(xs, ys []float64) *pchip {
	n := len(xs)
	if n == 1 {
		return &pchip{xs: xs, ys: ys, ms: []float64{0}, n: 1}
	}
	h := make([]float64, n-1)
	d := make([]float64, n-1)
	for i := 0; i < n-1; i++ {
		h[i] = xs[i+1] - xs[i]
		if h[i] <= 0 {
			h[i] = 1e-6
		}
		d[i] = (ys[i+1] - ys[i]) / h[i]
	}
	m := make([]float64, n)
	for i := 1; i < n-1; i++ {
		if d[i-1]*d[i] <= 0 {
			m[i] = 0
		} else {
			w1 := 2*h[i] + h[i-1]
			w2 := h[i] + 2*h[i-1]
			m[i] = (w1 + w2) / (w1/d[i-1] + w2/d[i])
		}
	}
	m[0] = d[0]
	m[n-1] = d[n-2]
	return &pchip{xs: xs, ys: ys, ms: m, n: n}
}

func (p *pchip) eval(x float64) float64 {
	if p.n == 1 {
		return p.ys[0]
	}
	if x <= p.xs[0] {
		return p.ys[0]
	}
	if x >= p.xs[p.n-1] {
		return p.ys[p.n-1]
	}
	i := sort.SearchFloat64s(p.xs, x)
	if i > 0 {
		i--
	}
	if i >= p.n-1 {
		i = p.n - 2
	}
	h := p.xs[i+1] - p.xs[i]
	t := (x - p.xs[i]) / h
	t2 := t * t
	t3 := t2 * t
	h00 := 2*t3 - 3*t2 + 1
	h10 := t3 - 2*t2 + t
	h01 := -2*t3 + 3*t2
	h11 := t3 - t2
	return h00*p.ys[i] + h10*h*p.ms[i] + h01*p.ys[i+1] + h11*h*p.ms[i+1]
}

func sampleBilinear(src image.Image, u, v float64) rgbf {
	sb := src.Bounds()
	sw := float64(sb.Dx())
	sh := float64(sb.Dy())
	fx := u*sw - 0.5
	fy := v*sh - 0.5
	x0 := int(math.Floor(fx))
	y0 := int(math.Floor(fy))
	tx := fx - float64(x0)
	ty := fy - float64(y0)
	at := func(x, y int) rgbf {
		if x < sb.Min.X {
			x = sb.Min.X
		}
		if y < sb.Min.Y {
			y = sb.Min.Y
		}
		if x >= sb.Max.X {
			x = sb.Max.X - 1
		}
		if y >= sb.Max.Y {
			y = sb.Max.Y - 1
		}
		r, g, b, _ := src.At(x, y).RGBA()
		return rgbf{float64(r>>8) / 255, float64(g>>8) / 255, float64(b>>8) / 255}
	}
	c00 := at(x0, y0)
	c10 := at(x0+1, y0)
	c01 := at(x0, y0+1)
	c11 := at(x0+1, y0+1)
	top := lerpRGB(c00, c10, tx)
	bot := lerpRGB(c01, c11, tx)
	return lerpRGB(top, bot, ty)
}

// warpGoldeneye applies the proven 2D blended Fritsch-Carlson PCHIP warp
// (mirroring scratch/test_warp.go): three horizontal bands (scalp, eye, mouth)
// blended by destination v, and two vertical profiles (front face vs ear/side)
// blended by destination |u-0.5|. This replaces the old 1D u/v maps that applied
// the eye horizontal curve uniformly at every v and stretched the nose bridge.
func warpGoldeneye(src image.Image, lm GoldeneyeDetectedLandmarks, outSize int) *image.RGBA {
	if outSize <= 0 {
		outSize = 1024
	}

	// Eye-band horizontal mapping: u_dst -> u_src.
	uEyeDst := []float64{0.000, gUVLeftEarU, gUVLeftEyeOuterU, gUVLeftEyeU, gUVLeftEyeInnerU,
		gUVCenterU, gUVRightEyeInnerU, gUVRightEyeU, gUVRightEyeOuterU, gUVRightEarU, 1.000}
	uEyeSrc := []float64{
		lm.PeltLeftU, lm.LeftEarU,
		lm.LeftEyeOuterU, lm.LeftEyeU, lm.LeftEyeInnerU,
		lm.CenterU,
		lm.RightEyeInnerU, lm.RightEyeU, lm.RightEyeOuterU,
		lm.RightEarU, lm.PeltRightU,
	}
	mUEye := newPCHIP(uEyeDst, uEyeSrc)

	// Mouth-band horizontal mapping: u_dst -> u_src.
	uMouthDst := []float64{0.000, gUVLeftEarU, gUVMouthLeftU, gUVCenterU, gUVMouthRightU, gUVRightEarU, 1.000}
	uMouthSrc := []float64{
		lm.PeltLeftU, lm.LeftEarU,
		lm.MouthLeftU, lm.CenterU, lm.MouthRightU,
		lm.RightEarU, lm.PeltRightU,
	}
	mUMouth := newPCHIP(uMouthDst, uMouthSrc)

	// Crown/scalp horizontal mapping (nearly linear between pelt edges so hair
	// doesn't pinch).
	uScalpDst := []float64{0.000, gUVCenterU, 1.000}
	uScalpSrc := []float64{lm.PeltLeftU, lm.CenterU, lm.PeltRightU}
	mUScalp := newPCHIP(uScalpDst, uScalpSrc)

	// Front-face vertical mapping: v_dst -> v_src.
	// The brow destination is adaptive: cap the vertical stretch between BrowV
	// and EyeTopV at 1.45 so naturally low-set brows (small EyeTopV - BrowV)
	// are not smeared 2.5x thick into the upper eyelids. High brows still map to
	// gUVBrow; low brows move down toward gUVEyeTop-0.026 (still above the
	// 0.408 upper-eyelid sampling band and never above gUVBrow).
	srcGap := lm.EyeTopV - lm.BrowV
	browDst := clampVal(gUVEyeTop-srcGap*1.45, gUVBrow, gUVEyeTop-0.026)

	vFrontDst := []float64{0.000, 0.110, gUVHairline, browDst, gUVEyeTop, gUVEye, gUVEyeBottom,
		0.572, gUVUpperLipTop, gUVMouth, gUVLowerLipBottom, gUVChin, 0.920, 1.000}
	hairMidV := lm.HairTopV + 0.38*(lm.HairlineV-lm.HairTopV)
	neckMidV := lm.ChinV + 0.68*(lm.NeckSkinEndV-lm.ChinV)
	vFrontSrc := []float64{
		lm.HairTopV, hairMidV, lm.HairlineV, lm.BrowV,
		lm.EyeTopV, lm.EyeV, lm.EyeBottomV,
		lm.NoseTipV,
		lm.UpperLipTopV, lm.MouthV, lm.LowerLipBottomV,
		lm.ChinV, neckMidV, lm.NeckSkinEndV,
	}
	mVFront := newPCHIP(vFrontDst, vFrontSrc)

	// Ear/profile vertical mapping: v_dst -> v_src.
	earMidV := 0.5 * (lm.EarTopV + lm.EarBottomV)
	sideUpperV := lm.HairTopV + 0.55*(lm.EarTopV-lm.HairTopV)
	sideJawV := lm.EarBottomV + 0.52*(lm.SideNeckEndV-lm.EarBottomV)
	vSideDst := []float64{0.000, 0.220, 0.388, 0.485, 0.575, 0.760, 1.000}
	vSideSrc := []float64{
		lm.HairTopV, sideUpperV, lm.EarTopV, earMidV, lm.EarBottomV, sideJawV, lm.SideNeckEndV,
	}
	mVSide := newPCHIP(vSideDst, vSideSrc)

	out := image.NewRGBA(image.Rect(0, 0, outSize, outSize))
	for y := 0; y < outSize; y++ {
		vd := (float64(y) + 0.5) / float64(outSize)
		wMouth := smoothstep(0.50, 0.64, vd)
		wScalp := 1.0 - smoothstep(0.14, 0.30, vd)
		vf := mVFront.eval(vd)
		vs := mVSide.eval(vd)

		for x := 0; x < outSize; x++ {
			ud := (float64(x) + 0.5) / float64(outSize)
			ue := mUEye.eval(ud)
			um := mUMouth.eval(ud)
			usFace := ue*(1-wMouth) + um*wMouth
			usScalp := mUScalp.eval(ud)
			us := usFace*(1-wScalp) + usScalp*wScalp

			sideW := smoothstep(0.17, 0.27, math.Abs(ud-0.5))
			vSrc := vf*(1-sideW) + vs*sideW

			c := sampleBilinear(src, us, vSrc)
			out.SetRGBA(x, y, c.rgba())
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Post-warp sanitizer passes.
// ---------------------------------------------------------------------------

func postWarpSanitize(img *image.RGBA, lm GoldeneyeDetectedLandmarks) *image.RGBA {
	s := img.Bounds().Dx()
	// The collar eliminator is only meaningful when a collar was actually
	// detected (neck skin ends well above the bottom edge). On a collar-free
	// full-bleed pelt (bare neck to v=1.0) it must be skipped, otherwise a dark
	// beard/jaw adjacent to the neck is mistaken for a collar and mirror-tiled
	// down over the clean neck skin.
	if lm.NeckSkinEndV < 0.95 {
		neckSkinEliminator(img, s)
	}
	topCornerCleanup(img, s)
	rearSeamSymmetricBlend(img, s)
	return img
}

// neckSkinEliminator removes per-column non-skin collar pixels from v >= 0.81.
// Warm human skin naturally has R >= G >= B and HSV saturation up to 0.68, so it
// must NEVER be treated as collar by a raw saturation threshold. Collar
// replacement triggers only after 3 consecutive genuinely non-skin rows and
// mirror-tiles a clean skin band with a triangle wave (so it never repeats one
// pixel into 1D vertical "barcode" stripes).
func neckSkinEliminator(img *image.RGBA, s int) {
	// Global clean neck/jaw skin reference (median over upper-neck bands).
	type px struct{ r, g, b, l float64 }
	var samples []px
	collect := func(uLo, uHi, vLo, vHi float64) {
		for y := int(vLo * float64(s)); y < int(vHi*float64(s)); y++ {
			for x := int(uLo * float64(s)); x < int(uHi*float64(s)); x++ {
				c := img.RGBAAt(x, y)
				samples = append(samples, px{
					r: float64(c.R), g: float64(c.G), b: float64(c.B),
					l: 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B),
				})
			}
		}
	}
	collect(0.18, 0.38, 0.71, 0.79)
	collect(0.62, 0.82, 0.71, 0.79)
	collect(0.42, 0.58, 0.80, 0.84)
	if len(samples) == 0 {
		return
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].l < samples[j].l })
	global := samples[len(samples)/2]
	if global.l <= 0 {
		return
	}

	yStart := int(0.81 * float64(s))
	refBandLo := int(0.77 * float64(s))
	refBandHi := int(0.83 * float64(s))

	for x := 0; x < s; x++ {
		// Per-column clean upper-neck reference from [0.77s..0.83s]; fall back to
		// the global median when that band itself is dark.
		var sr, sg, sb, sl, sn float64
		for y := refBandLo; y < refBandHi; y++ {
			c := img.RGBAAt(x, y)
			sr += float64(c.R)
			sg += float64(c.G)
			sb += float64(c.B)
			sl += 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
			sn++
		}
		refR, refG, refB, refLum := global.r, global.g, global.b, global.l
		if sn > 0 {
			meanLum := sl / sn
			if meanLum >= 0.5*global.l {
				refR, refG, refB, refLum = sr/sn, sg/sn, sb/sn, meanLum
			}
		}

		// Trigger collar replacement at y0 only after 3 consecutive non-skin rows.
		streak := 0
		y0 := -1
		for y := yStart; y < s; y++ {
			c := img.RGBAAt(x, y)
			lum := 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
			dr := float64(c.R) - refR
			dg := float64(c.G) - refG
			db := float64(c.B) - refB
			dist := math.Sqrt(dr*dr + dg*dg + db*db)
			// A warm, dark pixel is facial stubble/beard on the chin/jaw, NOT a
			// collar; collars are very dark neutrals (black), cold (B > R), or
			// bright saturated colors (gold/colored clothing).
			warm := float64(c.R) >= float64(c.G) && float64(c.G) >= float64(c.B)
			nonSkin := lum < 0.42*refLum || float64(c.B) > float64(c.R)+14
			if !nonSkin && dist > 75 && !(warm && lum < 0.55*refLum) {
				nonSkin = true
			}
			if nonSkin {
				streak++
				if streak >= 3 {
					y0 = y - 2
					break
				}
				// Bottom-edge polish: a dark collar speck in the last 3 rows
				// cannot accumulate streak >= 3 before y == s, so scrub it
				// immediately.
				if y >= s-3 && lum < 0.42*refLum {
					y0 = y - streak
					break
				}
			} else {
				streak = 0
			}
		}
		if y0 < 0 {
			continue
		}

		// Mirror-tile the clean 20px band [max(0,y0-24) .. max(0,y0-4)] below y0
		// with a triangle wave (no seam), a 3-column horizontal average, and a
		// gentle 0.99 -> 0.93 vertical shading.
		bandEnd := y0 - 4
		if bandEnd < 0 {
			bandEnd = 0
		}
		bandStart := y0 - 24
		if bandStart < 0 {
			bandStart = 0
		}
		n := bandEnd - bandStart
		if n <= 0 {
			n = 1
		}
		period := 2 * n

		srcAt := func(srcY int) [3]float64 {
			var r, g, b, nn float64
			for xx := x - 1; xx <= x+1; xx++ {
				if xx < 0 || xx >= s {
					continue
				}
				cc := img.RGBAAt(xx, srcY)
				r += float64(cc.R)
				g += float64(cc.G)
				b += float64(cc.B)
				nn++
			}
			if nn == 0 {
				nn = 1
			}
			return [3]float64{r / nn, g / nn, b / nn}
		}

		for y := y0; y < s; y++ {
			k := y - y0
			m := k % period
			if m >= n {
				m = period - 1 - m
			}
			srcY := bandEnd - m
			if srcY < 0 {
				srcY = 0
			}
			base := srcAt(srcY)
			prog := 0.0
			if s-1-y0 > 0 {
				prog = float64(y-y0) / float64(s-1-y0)
			}
			shade := lerp(0.99, 0.93, prog)
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(clampByte(base[0] * shade)),
				G: uint8(clampByte(base[1] * shade)),
				B: uint8(clampByte(base[2] * shade)),
				A: 255,
			})
		}
	}
}

func clampByte(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

// topCornerCleanup removes dark rounded-frame corner remnants in v < 0.12. It
// only touches a pixel that is near-pure-black AND whose 3x3 neighborhood has
// near-zero color range (a flat black border, not textured hair), and it
// mirror-copies from the nearest clean hair column instead of repeating one
// constant pixel horizontally.
func topCornerCleanup(img *image.RGBA, s int) {
	cleanLeft := int(0.10 * float64(s))
	cleanRight := s - 1 - int(0.10*float64(s))
	for y := 0; y < int(0.12*float64(s)); y++ {
		for x := 0; x < int(0.08*float64(s)); x++ {
			if !isFlatBlackCorner(img, x, y, s) {
				continue
			}
			srcX := 2*cleanLeft - x
			if srcX >= s {
				srcX = s - 1
			}
			img.SetRGBA(x, y, img.RGBAAt(srcX, y))
		}
		for x := s - int(0.08*float64(s)); x < s; x++ {
			if !isFlatBlackCorner(img, x, y, s) {
				continue
			}
			srcX := 2*cleanRight - x
			if srcX < 0 {
				srcX = 0
			}
			img.SetRGBA(x, y, img.RGBAAt(srcX, y))
		}
	}
}

// isFlatBlackCorner reports whether (x,y) is a near-pure-black pixel whose 3x3
// neighborhood is also near-zero color range — i.e. a flat uniform black border
// frame corner, not dark textured hair (which has strand-level variation).
func isFlatBlackCorner(img *image.RGBA, x, y, s int) bool {
	c := img.RGBAAt(x, y)
	if c.R > 8 || c.G > 8 || c.B > 8 {
		return false
	}
	minR, maxR := c.R, c.R
	minG, maxG := c.G, c.G
	minB, maxB := c.B, c.B
	for dy := -1; dy <= 1; dy++ {
		for dx := -1; dx <= 1; dx++ {
			xx, yy := x+dx, y+dy
			if xx < 0 || yy < 0 || xx >= s || yy >= s {
				continue
			}
			p := img.RGBAAt(xx, yy)
			if p.R < minR {
				minR = p.R
			}
			if p.R > maxR {
				maxR = p.R
			}
			if p.G < minG {
				minG = p.G
			}
			if p.G > maxG {
				maxG = p.G
			}
			if p.B < minB {
				minB = p.B
			}
			if p.B > maxB {
				maxB = p.B
			}
		}
	}
	return (maxR-minR)+(maxG-minG)+(maxB-minB) <= 6
}

// rearSeamSymmetricBlend makes out(u,v) identical to out(1-u,v) for u <= 0.090
// and blends a taper band out to u = 0.115, guaranteeing a seamless rear wrap.
func rearSeamSymmetricBlend(img *image.RGBA, s int) {
	uFull := func(x int) float64 { return float64(x) / float64(s-1) }
	for y := 0; y < s; y++ {
		for x := 0; x < s; x++ {
			u := uFull(x)
			if u > 0.115 && u < 0.885 {
				continue
			}
			mx := s - 1 - x
			c := img.RGBAAt(x, y)
			m := img.RGBAAt(mx, y)
			var w float64
			switch {
			case u <= 0.090:
				w = 0.5
			case u <= 0.115:
				w = 0.5 * (0.115 - u) / 0.025
			case u >= 0.910:
				w = 0.5
			default: // u >= 0.885 && u < 0.910
				w = 0.5 * (u - 0.885) / 0.025
			}
			blend := color.RGBA{
				R: uint8(float64(c.R)*(1-w) + float64(m.R)*w),
				G: uint8(float64(c.G)*(1-w) + float64(m.G)*w),
				B: uint8(float64(c.B)*(1-w) + float64(m.B)*w),
				A: 255,
			}
			img.SetRGBA(x, y, blend)
			img.SetRGBA(mx, y, blend)
		}
	}
}

// ---------------------------------------------------------------------------
// AlignGoldeneyeUVTexture.
// ---------------------------------------------------------------------------

// AlignGoldeneyeUVTexture decodes a PNG/JPEG face pelt, detects facial
// landmarks (vision ruler first, pure-Go heuristic fallback), and warps it onto
// the canonical GOLDENEYE_UV_V1 1024x1024 atlas with collar/border sanitizers
// and a seamless rear wrap seam.
func AlignGoldeneyeUVTexture(ctx context.Context, rawImage []byte, opts GoldeneyeAlignOptions) (GoldeneyeAlignResult, error) {
	src, _, err := image.Decode(bytes.NewReader(rawImage))
	if err != nil {
		return GoldeneyeAlignResult{}, fmt.Errorf("align goldeneye UV: unsupported or corrupt image (expected PNG or JPEG): %w", err)
	}

	rulerPNG := renderInspectionPNG(src, 768)

	// Deterministic pixel landmarks are always computed (once), both to seed the
	// Tier 2 fallback and to cross-check the vision readout against real pixels.
	g := newFGrid(src, 512)
	skin := estimateSkin(g)
	hlm := detectGoldeneyeLandmarksHeuristicGrid(g, skin)

	var lm GoldeneyeDetectedLandmarks
	method := "heuristic"
	detected := false

	// Tier 1A: OpenAI gpt-4o-mini vision ruler.
	useOpenAI := strings.TrimSpace(opts.OpenAIAPIKey) != "" &&
		(strings.TrimSpace(opts.OpenAIBaseURL) == "" || strings.Contains(strings.ToLower(opts.OpenAIBaseURL), "api.openai.com"))
	if useOpenAI {
		subCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		text, verr := openAIVision(subCtx, opts, rulerPNG, visionPrompt)
		cancel()
		if verr == nil {
			if vlm, ok := parseVisionLandmarks(text); ok && isPlausibleVisionLandmarks(vlm) {
				if refined, ok := verifyAndRefineVisionLandmarks(g, skin, vlm, hlm); ok {
					lm = refined
					method = "vision"
					detected = true
				}
			}
		}
	}

	// Tier 1B: FallbackVision.
	if !detected && opts.FallbackVision != nil {
		subCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		text, verr := opts.FallbackVision(subCtx, rulerPNG, visionPrompt)
		cancel()
		if verr == nil {
			if vlm, ok := parseVisionLandmarks(text); ok && isPlausibleVisionLandmarks(vlm) {
				if refined, ok := verifyAndRefineVisionLandmarks(g, skin, vlm, hlm); ok {
					lm = refined
					method = "vision"
					detected = true
				}
			}
		}
	}

	// Tier 2: pure-Go heuristic (already computed above, zero network).
	if !detected {
		lm = hlm
		method = "heuristic"
	}

	lm = sanitizeLandmarks(lm)
	eyeColor := detectEyeColor(src, lm)

	out := warpGoldeneye(src, lm, opts.OutSize)
	out = postWarpSanitize(out, lm)

	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return GoldeneyeAlignResult{}, err
	}
	return GoldeneyeAlignResult{
		PNG:              buf.Bytes(),
		DetectedEyeColor: eyeColor,
		Method:           method,
		Landmarks:        lm,
	}, nil
}

// ensure jpeg is referenced (decode support via image.Decode registration).
var _ = jpeg.DefaultQuality
