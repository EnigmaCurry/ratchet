package actor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

var (
	hexColorRe         = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	svgScriptRe        = regexp.MustCompile(`(?i)<\s*script`)
	svgForeignObjectRe = regexp.MustCompile(`(?i)<\s*foreignobject`)
	svgJavascriptRe    = regexp.MustCompile(`(?i)javascript:`)
	svgEventAttrRe     = regexp.MustCompile(`(?i)\bon[a-z]+\s*=`)
	svgGeometryRe      = regexp.MustCompile(`(?i)<\s*(path|polygon|polyline|circle|ellipse|rect|line)\b`)
	svgRootRe          = regexp.MustCompile(`(?i)<\s*svg\b`)
)

// goldeneyePresets and goldeneyeShapes enumerate the Goldeneye base character
// presets and 3D skull morph shapes exposed by configure_avatar.
var (
	goldeneyePresets      = []string{"agent", "veteran", "scientist", "operative", "diplomat", "template"}
	goldeneyeShapes       = []string{"square", "oval", "long", "round"}
	goldeneyeTorsoPresets = []string{"auto", "denton", "agent", "veteran", "scientist", "elder"}
	goldeneyeTorsoStyles  = []string{"auto", "trenchcoat", "suit", "armor", "coat"}
)

// shaderReportWait is how long configure_avatar waits, after a bot sets its
// own shader, for a browser to say whether it compiles and runs. The bot gets
// the compile error in the same tool result when somebody is watching.
var shaderReportWait = 8 * time.Second

// toolConfigureAvatar inspects (action="get") or updates (action="update") this
// bot's own shader avatar head and avatar_config JSON.
func (e *Engine) toolConfigureAvatar(tc *toolCtx, args map[string]any) (string, error) {
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	if action == "" {
		action = "update"
	}
	if action != "get" && action != "update" {
		return "", fmt.Errorf("action must be 'get' or 'update'")
	}

	// A task inherits its avatar live from the parent and can inspect (get) but
	// never mutate it; mutation would both fail EditBot and leak the synthetic
	// "<parent>--t<N>" slug into asset paths.
	if tc.bot.IsTask() {
		if action == "get" {
			return avatarSummary(e.effectiveBot(tc.ctx, tc.bot), e.deps.Cfg.AvatarShaders)
		}
		return "", fmt.Errorf("tasks inherit their avatar from the parent bot; configure the parent bot's avatar instead")
	}

	fresh, err := e.deps.Store.GetBot(tc.ctx, tc.bot.ID)
	if err != nil {
		return "", err
	}

	if action == "get" {
		return avatarSummary(fresh, e.deps.Cfg.AvatarShaders)
	}

	cfgMap := map[string]any{}
	if strings.TrimSpace(fresh.AvatarConfig) != "" {
		if err := json.Unmarshal([]byte(fresh.AvatarConfig), &cfgMap); err != nil {
			return "", fmt.Errorf("existing avatar_config is not valid JSON: %w", err)
		}
	}

	avatarHeadArg := strings.ToLower(strings.TrimSpace(strArg(args, "avatar_head")))
	explicitHead := avatarHeadArg != ""
	if explicitHead {
		switch avatarHeadArg {
		case model.AvatarHeadRatchet, model.AvatarHeadGoldeneye, model.AvatarHeadCyber, model.AvatarHeadPaddle, model.AvatarHeadOscilloscope, model.AvatarHeadCRT, model.AvatarHeadEcho, model.AvatarHeadNixie, model.AvatarHeadTrace, model.AvatarHeadAxiom, model.AvatarHeadCrease, model.AvatarHeadShader:
			fresh.AvatarHead = avatarHeadArg
		default:
			return "", fmt.Errorf("avatar_head must be 'ratchet', 'goldeneye', 'cyber', 'paddle', 'oscilloscope', 'crt', 'echo', 'nixie', 'trace', 'axiom', 'crease', or 'shader'")
		}
	}

	// shader_source / shader_path: the bot's own fragment shader for the
	// "shader" head. It is only stored here; each viewer's browser compiles
	// it, times it and switches it off if it is too slow.
	shaderSet := ""
	shaderSrc := strArg(args, "shader_source")
	shaderPath := strings.TrimSpace(strArg(args, "shader_path"))
	if strings.TrimSpace(shaderSrc) != "" || shaderPath != "" || avatarHeadArg == model.AvatarHeadShader {
		if !e.deps.Cfg.AvatarShaders {
			return "", fmt.Errorf("custom avatar shaders are turned off on this server (the operator can allow them with RATCHET_AVATAR_SHADERS=true)")
		}
	}
	if word := strings.ToLower(strings.TrimSpace(shaderSrc)); shaderPath == "" && (word == "clear" || word == "reset") {
		delete(cfgMap, model.AvatarShaderKey)
		delete(cfgMap, model.AvatarShaderIDKey)
		delete(cfgMap, model.AvatarShaderStatusKey)
		if !explicitHead && fresh.AvatarHead == model.AvatarHeadShader {
			fresh.AvatarHead = model.AvatarHeadRatchet
		}
	} else if strings.TrimSpace(shaderSrc) != "" || shaderPath != "" {
		if shaderPath != "" {
			cleanPath, err := resolveSecretPath(fresh, shaderPath)
			if err != nil {
				return "", err
			}
			raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanPath, model.AvatarShaderMaxBytes+1)
			if err != nil {
				return "", err
			}
			shaderSrc = string(raw)
		}
		shaderSrc = strings.TrimSpace(strings.TrimPrefix(shaderSrc, "\ufeff")) + "\n"
		if err := model.ValidateAvatarShader(shaderSrc); err != nil {
			return "", fmt.Errorf("shader: %w", err)
		}
		shaderSet = model.AvatarShaderID(shaderSrc)
		cfgMap[model.AvatarShaderKey] = shaderSrc
		cfgMap[model.AvatarShaderIDKey] = shaderSet
		// A report of this very source is still good; one of another is not.
		if old, _ := cfgMap[model.AvatarShaderStatusKey].(map[string]any); old == nil || old["id"] != shaderSet {
			delete(cfgMap, model.AvatarShaderStatusKey)
		}
		if !explicitHead {
			fresh.AvatarHead = model.AvatarHeadShader
		}
	}
	if fresh.AvatarHead == model.AvatarHeadShader && explicitHead {
		if src, _ := cfgMap[model.AvatarShaderKey].(string); strings.TrimSpace(src) == "" {
			return "", fmt.Errorf("avatar_head='shader' needs a shader: pass shader_source or shader_path")
		}
	}

	hasRatchetFields := false
	hasGoldeneyeFields := false

	// ratchet_theme (defaults the "ratchet" key to avoid clashing with a
	// user-supplied legacy "theme" key).
	if v := strings.TrimSpace(strArg(args, "ratchet_theme")); v != "" {
		hasRatchetFields = true
		if v == "random" {
			cfgMap["ratchetTheme"] = model.RandomRatchetTheme()
		} else if containsString(model.RatchetColorThemes, v) {
			cfgMap["ratchetTheme"] = v
		} else {
			return "", fmt.Errorf("ratchet_theme must be one of %v or 'random'", model.RatchetColorThemes)
		}
	}

	// crt_theme: the phosphor color theme of the "crt" head.
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "crt_theme"))); v != "" {
		if !containsString(model.PhosphorThemes, v) {
			return "", fmt.Errorf("crt_theme must be one of %v", model.PhosphorThemes)
		}
		cfgMap["crtTheme"] = v
	}

	// echo_theme: the color theme of the "echo" head.
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "echo_theme"))); v != "" {
		if !containsString(model.EchoThemes, v) {
			return "", fmt.Errorf("echo_theme must be one of %v", model.EchoThemes)
		}
		cfgMap["echoTheme"] = v
	}

	// nixie_theme: the glow color theme of the "nixie" head.
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "nixie_theme"))); v != "" {
		if !containsString(model.NixieThemes, v) {
			return "", fmt.Errorf("nixie_theme must be one of %v", model.NixieThemes)
		}
		cfgMap["nixieTheme"] = v
	}

	// axiom_theme and axiom_projection: the colors of the "axiom" head, and
	// whether it is drawn flat or with depth.
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "axiom_theme"))); v != "" {
		if !containsString(model.AxiomThemes, v) {
			return "", fmt.Errorf("axiom_theme must be one of %v", model.AxiomThemes)
		}
		cfgMap["axiomTheme"] = v
	}
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "axiom_projection"))); v != "" {
		if !containsString(model.AxiomProjections, v) {
			return "", fmt.Errorf("axiom_projection must be one of %v", model.AxiomProjections)
		}
		cfgMap["axiomProjection"] = v
	}

	// oscilloscope_theme: the phosphor color theme of the "oscilloscope" head.
	if v := strings.ToLower(strings.TrimSpace(strArg(args, "oscilloscope_theme"))); v != "" {
		if !containsString(model.PhosphorThemes, v) {
			return "", fmt.Errorf("oscilloscope_theme must be one of %v", model.PhosphorThemes)
		}
		cfgMap["scopeTheme"] = v
	}

	// Ratchet custom hex beam colors.
	if ok, err := applyHexColorArg(args, cfgMap, "primary_color", "primary"); err != nil {
		return "", err
	} else if ok {
		hasRatchetFields = true
	}
	if ok, err := applyHexColorArg(args, cfgMap, "secondary_color", "secondary"); err != nil {
		return "", err
	} else if ok {
		hasRatchetFields = true
	}
	if ok, err := applyHexColorArg(args, cfgMap, "accent_color", "accent"); err != nil {
		return "", err
	} else if ok {
		hasRatchetFields = true
	}
	if ok, err := applyHexColorArg(args, cfgMap, "highlight_color", "highlight"); err != nil {
		return "", err
	} else if ok {
		hasRatchetFields = true
	}

	// Ratchet head / torso morph presets.
	if v := strings.TrimSpace(strArg(args, "head_shape")); v != "" {
		hasRatchetFields = true
		if !containsString(model.RatchetHeadShapes, v) {
			return "", fmt.Errorf("head_shape must be one of %v", model.RatchetHeadShapes)
		}
		cfgMap["headShape"] = v
	}
	if v := strings.TrimSpace(strArg(args, "torso_shape")); v != "" {
		hasRatchetFields = true
		if !containsString(model.RatchetTorsoShapes, v) {
			return "", fmt.Errorf("torso_shape must be one of %v", model.RatchetTorsoShapes)
		}
		cfgMap["torsoShape"] = v
	}

	// Ratchet fine morph multipliers (clamped to [0.65, 1.45]).
	morphPairs := []struct{ argKey, cfgKey string }{
		{"head_width", "headWidth"},
		{"head_height", "headHeight"},
		{"jaw_width", "jawWidth"},
		{"eye_scale", "eyeScale"},
		{"crown_scale", "crownScale"},
		{"shoulder_width", "shoulderWidth"},
	}
	for _, mp := range morphPairs {
		if !argPresent(args, mp.argKey) {
			continue
		}
		hasRatchetFields = true
		f := floatArg(args, mp.argKey, 0)
		if f > 0 {
			if f < 0.65 {
				f = 0.65
			}
			if f > 1.45 {
				f = 1.45
			}
			setMorph(cfgMap, mp.cfgKey, f)
		}
	}

	// Ratchet chest icon (built-in Simple-Icons / tech emblem slug).
	if v := strings.TrimSpace(strArg(args, "chest_icon")); v != "" {
		hasRatchetFields = true
		if !containsString(model.RatchetChestIcons, v) {
			return "", fmt.Errorf("chest_icon must be one of %v", model.RatchetChestIcons)
		}
		cfgMap["chestIcon"] = v
		if strings.TrimSpace(strArg(args, "chest_style")) == "" {
			cfgMap["chestStyle"] = "icon"
		}
	}

	// Ratchet custom SVG chest emblem (inline or loaded from /workspace).
	chestSVG := strings.TrimSpace(strArg(args, "chest_svg"))
	chestSVGPath := strings.TrimSpace(strArg(args, "chest_svg_path"))
	if chestSVGPath != "" || chestSVG != "" {
		hasRatchetFields = true
		rawSVG := chestSVG
		if chestSVGPath != "" {
			cleanPath, err := resolveSecretPath(fresh, chestSVGPath)
			if err != nil {
				return "", err
			}
			raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanPath, 24576+1)
			if err != nil {
				return "", err
			}
			if len(raw) > 24576 {
				return "", fmt.Errorf("chest SVG file exceeds 24 KiB limit")
			}
			rawSVG = string(raw)
		}
		cleanSVG, err := sanitizeChestSVG(rawSVG)
		if err != nil {
			return "", err
		}
		cfgMap["chestSvg"] = cleanSVG
		cfgMap["chestStyle"] = "svg"
	}

	// Ratchet chest plate style.
	if v := strings.TrimSpace(strArg(args, "chest_style")); v != "" {
		hasRatchetFields = true
		if !containsString(model.RatchetChestStyles, v) {
			return "", fmt.Errorf("chest_style must be one of %v", model.RatchetChestStyles)
		}
		if v == "svg" {
			if svg, _ := cfgMap["chestSvg"].(string); strings.TrimSpace(svg) == "" {
				return "", fmt.Errorf("chest_style='svg' requires a non-empty chestSvg (pass chest_svg or chest_svg_path)")
			}
		}
		cfgMap["chestStyle"] = v
	}

	// Ratchet bottom nameplate title.
	if argPresent(args, "title") {
		hasRatchetFields = true
		t := strings.TrimSpace(strArg(args, "title"))
		switch t {
		case "reset", "clear":
			delete(cfgMap, "title")
		case "":
			// leave unchanged
		default:
			cfgMap["title"] = t
		}
	}

	// Goldeneye base character preset / skull shape / iris color.
	if v := strings.TrimSpace(strArg(args, "goldeneye_preset")); v != "" {
		hasGoldeneyeFields = true
		if !containsString(goldeneyePresets, v) {
			return "", fmt.Errorf("goldeneye_preset must be one of %v", goldeneyePresets)
		}
		cfgMap["preset"] = v
	}
	if v := strings.TrimSpace(strArg(args, "goldeneye_shape")); v != "" {
		hasGoldeneyeFields = true
		if !containsString(goldeneyeShapes, v) {
			return "", fmt.Errorf("goldeneye_shape must be one of %v", goldeneyeShapes)
		}
		cfgMap["shape"] = v
	}
	if v := strings.TrimSpace(strArg(args, "eye_color")); v != "" {
		hasGoldeneyeFields = true
		if !hexColorRe.MatchString(v) {
			return "", fmt.Errorf("eye_color must be a #RRGGBB hex color")
		}
		cfgMap["eyeColor"] = v
	}
	if argPresent(args, "texture_path") {
		tp := strings.TrimSpace(strArg(args, "texture_path"))
		if tp == "clear" || tp == "reset" {
			hasGoldeneyeFields = true
			delete(cfgMap, "texture")
		} else if tp != "" {
			hasGoldeneyeFields = true
			cleanTex, err := resolveSecretPath(fresh, tp)
			if err != nil {
				return "", err
			}
			raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanTex, 64)
			if err != nil {
				return "", err
			}
			if len(raw) == 0 {
				return "", fmt.Errorf("texture file is empty or missing")
			}
			cfgMap["texture"] = fmt.Sprintf("/api/pods/%s/files?path=%s&raw=1&v=%d",
				url.PathEscape(tc.pod.ID), url.QueryEscape(cleanTex), time.Now().Unix())
		}
	}

	// Goldeneye upper-torso cloth preset / style / custom torso texture.
	if v := strings.TrimSpace(strArg(args, "torso_preset")); v != "" {
		hasGoldeneyeFields = true
		if !containsString(goldeneyeTorsoPresets, v) {
			return "", fmt.Errorf("torso_preset must be one of %v", goldeneyeTorsoPresets)
		}
		if v == "auto" {
			delete(cfgMap, "torsoPreset")
		} else {
			cfgMap["torsoPreset"] = v
		}
	}
	if v := strings.TrimSpace(strArg(args, "torso_style")); v != "" {
		hasGoldeneyeFields = true
		if !containsString(goldeneyeTorsoStyles, v) {
			return "", fmt.Errorf("torso_style must be one of %v", goldeneyeTorsoStyles)
		}
		if v == "auto" {
			delete(cfgMap, "torsoStyle")
		} else {
			cfgMap["torsoStyle"] = v
		}
	}
	if argPresent(args, "torso_texture_path") {
		tp := strings.TrimSpace(strArg(args, "torso_texture_path"))
		if tp == "" || tp == "clear" || tp == "reset" {
			hasGoldeneyeFields = true
			delete(cfgMap, "torsoTexture")
		} else {
			hasGoldeneyeFields = true
			cleanTex, err := resolveSecretPath(fresh, tp)
			if err != nil {
				return "", err
			}
			raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanTex, 64)
			if err != nil {
				return "", err
			}
			if len(raw) == 0 {
				return "", fmt.Errorf("torso texture file is empty or missing")
			}
			cfgMap["torsoTexture"] = fmt.Sprintf("/api/pods/%s/files?path=%s&raw=1&v=%d",
				url.PathEscape(tc.pod.ID), url.QueryEscape(cleanTex), time.Now().Unix())
		}
	}

	// auto_align_texture: detect facial landmarks, strip any clothing/collar,
	// and warp the target texture onto GOLDENEYE_UV_V1, then apply it.
	if boolArg(args, "auto_align_texture", false) {
		hasGoldeneyeFields = true
		srcTex := ""
		if tp := strings.TrimSpace(strArg(args, "texture_path")); tp != "" && tp != "clear" && tp != "reset" {
			cleanTex, err := resolveSecretPath(fresh, tp)
			if err != nil {
				return "", err
			}
			srcTex = cleanTex
		} else if tex, _ := cfgMap["texture"].(string); strings.TrimSpace(tex) != "" {
			srcTex = tex
			if i := strings.Index(srcTex, "?"); i >= 0 {
				if q, err := url.ParseQuery(srcTex[i+1:]); err == nil {
					if qp := q.Get("path"); qp != "" {
						srcTex = qp
					}
				}
			}
			if !strings.HasPrefix(srcTex, "/") {
				srcTex = "/workspace/" + srcTex
			}
			srcTex = filepath.Clean(srcTex)
		}
		if srcTex == "" {
			return "", fmt.Errorf("auto_align_texture requires a texture_path or an existing Goldeneye custom texture")
		}
		raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, srcTex, 16<<20)
		if err != nil {
			return "", err
		}
		baseURL, apiKey, _, _ := e.resolveAccountImageGen(tc.ctx, tc.pod)
		aligned, err := imagegen.AlignGoldeneyeUVTexture(tc.ctx, raw, e.goldeneyeAlignOptions(tc.ctx, tc.pod, tc.bot, baseURL, apiKey))
		if err != nil {
			return "", fmt.Errorf("auto-align texture: %w", err)
		}
		destPath := "/workspace/bots/" + fresh.Name + "/goldeneye-texture.png"
		if _, err := e.deps.Sandbox.WriteWorkspaceFile(tc.ctx, tc.pod, destPath, bytes.NewReader(aligned.PNG)); err != nil {
			return "", err
		}
		e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{destPath}, "configure_avatar")
		cfgMap["texture"] = fmt.Sprintf("/api/pods/%s/files?path=%s&t=%d",
			url.PathEscape(tc.pod.ID), url.QueryEscape(destPath), time.Now().UnixMilli())
	}

	// Ratchet fields on a default (unset) head imply the ratchet shader; the
	// goldeneye shader is never auto-selected without an explicit avatar_head.
	goldeneyeNote := ""
	if !explicitHead && hasRatchetFields && fresh.AvatarHead == "" {
		fresh.AvatarHead = model.AvatarHeadRatchet
	}
	if !explicitHead && hasGoldeneyeFields && fresh.AvatarHead != model.AvatarHeadGoldeneye {
		goldeneyeNote = "Goldeneye config updated; pass avatar_head='goldeneye' to switch heads."
	}

	cfgBytes, err := json.Marshal(cfgMap)
	if err != nil {
		return "", err
	}
	if len(cfgBytes) > 32768 {
		return "", fmt.Errorf("avatar_config exceeds 32 KiB limit (%d bytes)", len(cfgBytes))
	}
	fresh.AvatarConfig = string(cfgBytes)

	_, saved, err := e.deps.Store.EditBot(tc.ctx, fresh.ID, func(model.Bot) (model.BotChange, error) {
		return model.BotChange{AvatarHead: &fresh.AvatarHead, AvatarConfig: &fresh.AvatarConfig}, nil
	})
	if err != nil {
		return "", err
	}
	tc.bot = saved
	if e.deps.Hub != nil {
		e.deps.Hub.Publish(model.SSEEvent{Type: "bot_updated", PodID: tc.pod.ID, BotID: saved.ID, Payload: saved})
	}

	resp := map[string]any{
		"ok":            true,
		"avatar_head":   saved.AvatarHead,
		"avatar_config": json.RawMessage(saved.AvatarConfig),
	}
	if goldeneyeNote != "" {
		resp["note"] = goldeneyeNote
	}
	if shaderSet != "" {
		if status := e.awaitShaderReport(tc, saved.ID, shaderSet); status != nil {
			resp["shader_status"] = status
			if ok, _ := status["ok"].(bool); !ok {
				resp["shader_note"] = "The shader was switched off in the browser and the default head is showing. Fix it and send shader_source again."
			}
		} else {
			resp["shader_note"] = "Saved. No browser has reported on it yet: it is compiled and timed when someone views you. Call configure_avatar with action='get' later and read avatar_config.shaderStatus."
		}
		// The source is long and the caller has just sent it.
		delete(cfgMap, model.AvatarShaderKey)
		if trimmed, err := json.Marshal(cfgMap); err == nil {
			resp["avatar_config"] = json.RawMessage(trimmed)
		}
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// awaitShaderReport waits up to shaderReportWait for a browser to report how
// the shader named id fared, and returns that report, or nil if none came.
func (e *Engine) awaitShaderReport(tc *toolCtx, botID, id string) map[string]any {
	deadline := time.Now().Add(shaderReportWait)
	for {
		if bot, err := e.deps.Store.GetBot(tc.ctx, botID); err == nil && strings.TrimSpace(bot.AvatarConfig) != "" {
			cfg := map[string]any{}
			if json.Unmarshal([]byte(bot.AvatarConfig), &cfg) == nil {
				if status, _ := cfg[model.AvatarShaderStatusKey].(map[string]any); status != nil && status["id"] == id {
					return status
				}
			}
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-tc.ctx.Done():
			return nil
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// avatarSummary renders a clean JSON summary of the bot's current avatar head,
// parsed avatar_config, and the available ratchet/goldeneye catalogs.
func avatarSummary(bot model.Bot, shadersAllowed bool) (string, error) {
	cfg := map[string]any{}
	if strings.TrimSpace(bot.AvatarConfig) != "" {
		_ = json.Unmarshal([]byte(bot.AvatarConfig), &cfg)
	}
	b, err := json.Marshal(map[string]any{
		"avatar_head":       bot.AvatarHead,
		"avatar_config":     cfg,
		"ratchet_themes":    model.RatchetColorThemes,
		"phosphor_themes":   model.PhosphorThemes,
		"echo_themes":       model.EchoThemes,
		"nixie_themes":      model.NixieThemes,
		"axiom_themes":      model.AxiomThemes,
		"axiom_projections": model.AxiomProjections,
		"head_shapes":       model.RatchetHeadShapes,
		"torso_shapes":      model.RatchetTorsoShapes,
		"chest_styles":      model.RatchetChestStyles,
		"chest_icons":       model.RatchetChestIcons,
		"goldeneye_presets": goldeneyePresets,
		"goldeneye_shapes":  goldeneyeShapes,
		// Whether this server lets you write your own shader head (shader_source).
		"avatar_shaders_enabled": shadersAllowed,
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// applyHexColorArg applies a single ratchet beam hex color argument onto
// cfgMap["ratchetColors"]. It returns ok=true when the argument was present
// (even if it was a no-op "clear"). "clear"/"reset" delete the key.
func applyHexColorArg(args map[string]any, cfgMap map[string]any, argKey, cfgKey string) (bool, error) {
	if !argPresent(args, argKey) {
		return false, nil
	}
	s := strings.TrimSpace(strArg(args, argKey))
	colors, _ := cfgMap["ratchetColors"].(map[string]any)
	if s == "clear" || s == "reset" {
		if colors != nil {
			delete(colors, cfgKey)
			if len(colors) == 0 {
				delete(cfgMap, "ratchetColors")
			} else {
				cfgMap["ratchetColors"] = colors
			}
		}
		return true, nil
	}
	if s == "" {
		return true, nil
	}
	if !hexColorRe.MatchString(s) {
		return true, fmt.Errorf("%s must be a #RRGGBB hex color or 'clear'", argKey)
	}
	if colors == nil {
		colors = map[string]any{}
	}
	colors[cfgKey] = s
	cfgMap["ratchetColors"] = colors
	return true, nil
}

// setMorph stores a clamped Ratchet morph multiplier in cfgMap["ratchetMorph"].
func setMorph(cfgMap map[string]any, cfgKey string, f float64) {
	morph, _ := cfgMap["ratchetMorph"].(map[string]any)
	if morph == nil {
		morph = map[string]any{}
	}
	morph[cfgKey] = f
	cfgMap["ratchetMorph"] = morph
}

// argPresent reports whether a tool-call argument key was supplied.
func argPresent(args map[string]any, key string) bool {
	_, ok := args[key]
	return ok
}

// sanitizeChestSVG validates and lightly sanitizes a custom chest-plate SVG:
// it trims a UTF-8 BOM and whitespace, enforces the 24 KiB ceiling, rejects
// scripts/foreignObject/javascript: URLs/event attributes, requires at least
// one vector geometry element, and wraps bare inner elements in an outer <svg>.
func sanitizeChestSVG(raw string) (string, error) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	raw = strings.TrimSpace(raw)
	if len(raw) > 24576 {
		return "", fmt.Errorf("chest SVG must be at most 24576 bytes")
	}
	if svgScriptRe.MatchString(raw) {
		return "", fmt.Errorf("chest SVG must not contain <script")
	}
	if svgForeignObjectRe.MatchString(raw) {
		return "", fmt.Errorf("chest SVG must not contain <foreignObject")
	}
	if svgJavascriptRe.MatchString(raw) {
		return "", fmt.Errorf("chest SVG must not contain javascript: URLs")
	}
	if svgEventAttrRe.MatchString(raw) {
		return "", fmt.Errorf("chest SVG must not contain event handler attributes")
	}
	if !svgGeometryRe.MatchString(raw) {
		return "", fmt.Errorf("chest SVG must contain at least one vector geometry element (path, polygon, polyline, circle, ellipse, rect, or line)")
	}
	if !svgRootRe.MatchString(raw) {
		raw = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">` + raw + `</svg>`
	}
	return raw, nil
}
