package actor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/skills"
	"github.com/EnigmaCurry/ratchet/internal/sshconn"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// ---- GBNF-safe tool schemas -------------------------------------------------
//
// Every tool uses a flat JSON object with primitive types (string, integer,
// boolean) and non-empty static enum arrays, compatible with llama.cpp's
// constrained grammar compiler.

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func strEnumProp(desc string, enum []string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": enum}
}
func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func numProp(desc string) map[string]any {
	return map[string]any{"type": "number", "description": desc}
}
func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func toolDef(name, description string, params map[string]any) model.ToolDefinition {
	return model.ToolDefinition{
		Type: "function",
		Function: model.ToolFunctionSchema{
			Name:        name,
			Description: description,
			Parameters:  params,
		},
	}
}

// toolDefinitions returns the GBNF-safe tool list for a bot, omitting
// web_search when SearXNG is unconfigured or disabled.
func (e *Engine) toolDefinitions(pod model.Pod, bot model.Bot) []model.ToolDefinition {
	defs := []model.ToolDefinition{
		toolDef("bash", "Execute a shell command in this Pod's sandbox container.", objSchema(map[string]any{
			"command":        strProp("The shell command to run."),
			"cwd":            strProp("Working directory inside the sandbox (defaults to the bot's default_cwd)."),
			"wait_seconds":   intProp("Seconds to wait for foreground completion (default 30). Longer runs are backgrounded."),
			"background":     boolProp("Run in the background, returning a process id immediately."),
			"notify_on_exit": boolProp("Wake this bot when the background process exits."),
		}, "command")),
		toolDef("read_file", "Read a line-numbered text file from this Pod's /workspace or a spilled blob.", objSchema(map[string]any{
			"path":       strProp("Absolute path (e.g. /workspace/... or /data/blobs/<pod_id>/<blob_id>)."),
			"start_line": intProp("First line to read (1-based)."),
			"end_line":   intProp("Last line to read (inclusive; 0 = end of file)."),
		}, "path")),
		toolDef("write_file", "Create, overwrite, or append to a file in this Pod's /workspace. For large files (>150 lines), write the first chunk with append=false, then append remaining chunks with append=true.", objSchema(map[string]any{
			"path":    strProp("Absolute path to write."),
			"content": strProp("UTF-8 content to write or append."),
			"append":  boolProp("Append content to the end of the file instead of overwriting (default false; creates the file if it does not exist)."),
		}, "path", "content")),
		toolDef("edit_file", "Replace an exact string in a file in this Pod's /workspace.", objSchema(map[string]any{
			"path":        strProp("Absolute path to edit."),
			"target":      strProp("Exact text to find and replace."),
			"replacement": strProp("Replacement text."),
		}, "path", "target", "replacement")),
		toolDef("show_file", "Show a /workspace file (or directory) directly to the user in the UI File Viewer, optionally scrolled to and highlighting a Markdown section heading or a line / line range.", objSchema(map[string]any{
			"path":       strProp("Path inside /workspace (e.g. /workspace/docs/report.md or /workspace/src/main.go)."),
			"anchor":     strProp("Markdown heading slug or heading text to scroll to (optional; leading '#' is stripped)."),
			"line":       intProp("1-based line number to scroll to and highlight for code/text files (optional)."),
			"start_line": intProp("1-based first line to highlight (optional; overrides line)."),
			"end_line":   intProp("1-based last line to highlight, inclusive (optional; defaults to start_line)."),
		}, "path")),
		toolDef("show_preview", "Open, navigate, resize, bookmark, or capture an exact-state PNG screenshot of a web server listening on a loopback port inside this Pod. Shares the Pod's live headless Chromium CDP session with the user's Preview pane; in live Chrome mode, automatically returns any JS console_errors and supports wait_ms and eval_js for verifying WebGL/SPA state.", objSchema(map[string]any{
			"port":          intProp("Loopback port inside this Pod (1..65535). Required unless reusing the active live CDP preview session."),
			"path":          strProp("Absolute URL path on the previewed loopback server (optional; defaults to '/')."),
			"mode":          strEnumProp("Preview mode ('cdp' shares live headless Chrome state with the user; 'iframe' uses native iframe preview when configured; default 'cdp').", []string{"cdp", "iframe"}),
			"viewport":      strEnumProp("Viewport preset: 'responsive' (fills tile), 'mobile' (390x844), 'tablet' (768x1024), 'laptop' (1280x800), or 'desktop' (1440x900).", []string{"responsive", "mobile", "tablet", "laptop", "desktop"}),
			"width":         intProp("Custom fixed viewport width in CSS pixels (200..3840). Sets fixed viewport mode with default zoom 'fit'."),
			"height":        intProp("Custom fixed viewport height in CSS pixels (200..3840). Sets fixed viewport mode with default zoom 'fit'."),
			"zoom":          strProp("UI display zoom ('fit' or a percentage like '100' or '75%'; defaults to 'fit' when fixed size, never alters screenshot dimensions)."),
			"bookmark_name": strProp("Optional bookmark name to create or update for (port, path) in this Pod's preview bookmarks."),
			"screenshot":    strProp("Pass 'true' to save a zoom-independent PNG screenshot to /workspace/screenshots/<port>-<WxH>-<timestamp>.png, or pass a custom '/workspace/...png' output path."),
			"full_page":     boolProp("Capture the full scrollable page height when taking a screenshot (default false)."),
			"eval_js":       strProp("Optional JavaScript expression to evaluate in the live Chrome preview page context (awaits Promises; returns JSON/string result). Forces live Chrome mode."),
			"wait_ms":       intProp("Optional milliseconds (0–5000) to wait after navigation before running eval_js or taking a screenshot."),
			"open":          boolProp("Emit show_preview SSE so the user's Preview pane opens and tracks this live session (default true)."),
		})),
		toolDef("view_image", "Load an image file (PNG, JPEG, GIF, or WebP) from this Pod's /workspace into your multimodal vision input so you can visually inspect its contents.", objSchema(map[string]any{
			"path": strProp("Path to the image inside /workspace (e.g. /workspace/uploads/diagram.png or relative to default_cwd)."),
		}, "path")),
		toolDef("generate_image", "Generate or edit an image (or a 1024x1024 Goldeneye 3D character UV head or upper-torso texture) using the account's OpenAI-compatible image pipeline and save it into /workspace.", objSchema(map[string]any{
			"prompt":                     strProp("Detailed visual description of the image (or character appearance when goldeneye_uv_texture=true; character torso/clothing appearance when goldeneye_torso_uv_texture=true)."),
			"output_path":                strProp("Destination path in /workspace (optional; defaults to /workspace/images/generated-<timestamp>.png)."),
			"reference_image_path":       strProp("Optional /workspace/... PNG/JPEG/WebP reference image for image-to-image editing or UV template repainting (uses /images/edits)."),
			"size":                       strEnumProp("Output dimensions.", []string{"1024x1024", "1536x1024", "1024x1536"}),
			"goldeneye_uv_texture":       boolProp("When true, wraps prompt with the canonical GOLDENEYE_UV_V1 unfolded face-pelt UV-atlas specification (1024x1024 neutral diffuse albedo, closed neutral mouth, exact SCALP/FRONT/LEFT_PROFILE/RIGHT_PROFILE/NECK alignment) to produce a 3D character skin texture."),
			"goldeneye_torso_uv_texture": boolProp("When true, wraps prompt with the canonical GOLDENEYE_TORSO_UV_V1 unfolded upper-torso cloth/armor UV-atlas specification (1024x1024 neutral diffuse albedo, stood-up coat collar, lapels, undershirt V-chest, shoulders) to produce a 3D character torso texture."),
			"apply_to_my_avatar":         boolProp("When true (with goldeneye_uv_texture=true or goldeneye_torso_uv_texture=true), automatically switches this bot's avatar_head to 'goldeneye' and sets its face or torso texture to the generated /workspace image!"),
		}, "prompt")),
		toolDef("configure_avatar", "Inspect or customize your own visual shader avatar on the user's TV display and sidebar badge. Supports switching between 'ratchet' (vector-CRT robot with selectable color themes, custom hex colors, head/torso morph shapes, built-in tech chest icons, or a custom SVG chest emblem you design), 'goldeneye' (3D low-poly character head with presets, face shapes, eye colors, AI-painted GOLDENEYE_UV_V1 face and GOLDENEYE_TORSO_UV_V1 upper-torso textures), and 'cyber' (pixel wireframe head).", objSchema(map[string]any{
			"action":             strEnumProp("Get current avatar settings & catalog, or update your avatar (default update).", []string{"get", "update"}),
			"avatar_head":        strEnumProp("Active avatar shader head ('paddle' is a vector Morse iambic paddle, 'oscilloscope' a vector X-Y scope that draws your voice as a Lissajous trace, 'crt' a low-poly robot with a CRT monitor head that shows a pixel face, 'echo' a holographic head rebuilt from stacked scan slices, and 'nixie' a hanging electromechanical head with vacuum-tube eyes, servo eyelids, a segmented display mouth and expressive ear modules, and 'trace' a transparent head whose circuit boards show signals travelling as it listens, thinks and speaks, with gimballed eyes, mechanical eyebrows, a jointed jaw and circuit-board ears, and 'axiom' a faceless intelligence of four nested wireframe Platonic solids that turn, breathe, ripple with your voice and change into their dual solids as you think, and 'crease' a faceless origami sculpture of ivory and copper whose four pleated wings fold and unfold round a lit aperture to speak and show feeling; 'oscilloscope', 'crt', 'echo', 'nixie' and 'axiom' each take their own *_theme, and 'paddle', 'trace' and 'crease' have no further options; 'shader' is an avatar you draw yourself with a fragment shader, see shader_source, and only where the server allows it).", []string{"ratchet", "goldeneye", "cyber", "paddle", "oscilloscope", "crt", "echo", "nixie", "trace", "axiom", "crease", "shader"}),
			"shader_source":      strProp("Draw your own avatar: GLSL ES 1.00 (WebGL 1) fragment shader source for the 'shader' head, which this also selects. Write Shadertoy-style `void mainImage(out vec4 fragColor, in vec2 fragCoord)`; do not define main() or declare these uniforms, which are provided: `vec3 iResolution` (pixels, square), `float iTime` (seconds), `vec3 uMouth` (open, wide, round, each 0..1, following your voice), `float uTalk` (0..1 while you speak), `float uBusy` (0..1 while you think), `float uListen` (0..1 while the user's pointer is on you), `vec2 uGaze` (-1..1, x right, y up), `vec3 uHead` (yaw, pitch, roll in radians), `float uBlink` and `float uBrow` (0..1). Rules: every loop needs a constant bound, no textures or samplers, no #version or #extension (#define is fine), plain ASCII, at most 12288 bytes. It is compiled and timed in the viewer's browser, and one that does not compile or draws too slowly is switched off and the default head shown, so keep it cheap (short loops, no heavy ray marching). The result comes back as shader_status when someone is watching: ok with the size it runs at, or the stage and message, with compile errors numbered by your own lines. Otherwise read avatar_config.shaderStatus with action='get'. 'clear' removes the shader. Only where avatar_shaders_enabled is true."),
			"shader_path":        strProp("Path to a fragment shader file in /workspace (e.g. /workspace/bots/mybot/avatar.frag) to use as shader_source."),
			"axiom_projection":   strEnumProp("How the 'axiom' head is drawn: flat ('orthographic', the default) or with depth ('perspective').", []string{"orthographic", "perspective"}),
			"axiom_theme":        strEnumProp("Color theme of the 'axiom' head ('spectrum' gives each of its four layers its own color).", []string{"spectrum", "green", "amber", "purple", "crimson", "greyscale"}),
			"crt_theme":          strEnumProp("Color theme of the 'crt' head: its screen, lamps, chest stripes and rim light ('greyscale' turns the whole picture grey).", []string{"green", "amber", "greyscale", "purple"}),
			"echo_theme":         strEnumProp("Color theme of the 'echo' head.", []string{"cyan", "green", "amber", "greyscale", "purple", "crimson"}),
			"nixie_theme":        strEnumProp("Color theme of the 'nixie' head: the glow of its eyes, mouth and tubes ('greyscale' turns the whole picture grey).", []string{"amber", "green", "cyan", "purple", "crimson", "greyscale"}),
			"oscilloscope_theme": strEnumProp("Color theme of the 'oscilloscope' head: its trace and graticule.", []string{"green", "amber", "greyscale", "purple"}),
			"ratchet_theme":      strEnumProp("Ratchet phosphor color theme ('random' picks a random theme).", []string{"classic", "amber-crt", "outrun", "cobalt", "crimson", "emerald-gold", "ultraviolet", "monochrome", "random"}),
			"primary_color":      strProp("Optional Ratchet primary chassis beam hex color (#RRGGBB), or 'clear' to use theme default."),
			"secondary_color":    strProp("Optional Ratchet secondary trim beam hex color (#RRGGBB), or 'clear'."),
			"accent_color":       strProp("Optional Ratchet accent/chest/title beam hex color (#RRGGBB), or 'clear'."),
			"highlight_color":    strProp("Optional Ratchet eye & spark highlight hex color (#RRGGBB), or 'clear'."),
			"head_shape":         strEnumProp("Ratchet 3D head morph preset.", []string{"standard", "warden", "titan", "scout", "visor", "savant"}),
			"torso_shape":        strEnumProp("Ratchet torso & shoulder frame preset.", []string{"standard", "heavy", "sleek", "compact"}),
			"head_width":         numProp("Optional fine Ratchet head width multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"head_height":        numProp("Optional fine Ratchet head height multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"jaw_width":          numProp("Optional fine Ratchet jaw width multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"eye_scale":          numProp("Optional fine Ratchet eye scale multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"crown_scale":        numProp("Optional fine Ratchet crown gear scale multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"shoulder_width":     numProp("Optional fine Ratchet shoulder width multiplier (0.65 to 1.45; 0 leaves unchanged)."),
			"chest_style":        strEnumProp("Ratchet chest plate style.", []string{"dispatch", "reactor", "waveform", "circuit", "icon", "svg", "none"}),
			"chest_icon":         strEnumProp("Built-in Simple-Icons / tech emblem slug for Ratchet chest plate (sets chest_style='icon').", model.RatchetChestIcons),
			"chest_svg":          strProp("Custom SVG markup (<svg viewBox='0 0 100 100'>...</svg>) to render as glowing phosphor vector beams on Ratchet's chest plate (sets chest_style='svg'). Keep vector paths clean and <= 24 KB."),
			"chest_svg_path":     strProp("Path to an .svg file in /workspace (e.g. /workspace/bots/mybot/emblem.svg) to load and apply onto Ratchet's chest plate."),
			"title":              strProp("Optional custom bottom wireframe nameplate text for Ratchet (pass 'reset' to use your display name)."),
			"goldeneye_preset":   strEnumProp("Goldeneye base character preset.", []string{"agent", "veteran", "scientist", "operative", "diplomat", "template"}),
			"goldeneye_shape":    strEnumProp("Goldeneye 3D skull morph shape.", []string{"square", "oval", "long", "round"}),
			"eye_color":          strProp("Goldeneye iris hex color (#RRGGBB)."),
			"texture_path":       strProp("Path in /workspace to a 1024x1024 PNG/JPEG/WebP GOLDENEYE_UV_V1 texture atlas for Goldeneye (or 'clear' to reset to procedural preset)."),
			"auto_align_texture": boolProp("When true with goldeneye texture_path (or existing Goldeneye custom texture), automatically detects facial landmarks, strips any clothing/collar, and warps the image to GOLDENEYE_UV_V1."),
			"torso_preset":       strEnumProp("Goldeneye upper-torso cloth preset.", []string{"auto", "denton", "agent", "veteran", "scientist", "elder"}),
			"torso_style":        strEnumProp("Goldeneye upper-torso cloth style.", []string{"auto", "trenchcoat", "suit", "armor", "coat"}),
			"torso_texture_path": strProp("Path in /workspace to a 1024x1024 PNG/JPEG/WebP GOLDENEYE_TORSO_UV_V1 upper-torso texture atlas for Goldeneye (empty string clears torsoTexture)."),
		}, "action")),
		toolDef("manage_process", "List, read logs of, or kill background processes in this Pod.", objSchema(map[string]any{
			"action":     strEnumProp("Operation to perform.", []string{"list", "logs", "kill"}),
			"proc_id":    strProp("Process id to act on (for logs/kill)."),
			"tail_lines": intProp("Number of trailing log lines to return (default 100)."),
		}, "action")),
		podServicesToolDef(),
		shaderViewToolDef(),
		toolDef("ask_questions", "Ask the user a multiple-choice question or run a structured multi-step interview, suspending this turn until they reply.", objSchema(map[string]any{
			"title":          strProp("Short header/topic for the question card or interview."),
			"question":       strProp("Question prompt (for a single question)."),
			"options":        strProp("Newline-separated answer choices for `question` (e.g. \"(Recommended) SQLite\\nPostgreSQL\"). Leave empty for a free-text question."),
			"multi_select":   boolProp("Allow selecting multiple choices for `question` (default false)."),
			"allow_other":    boolProp("Allow a custom free-text 'Other' answer alongside choices (default true when omitted)."),
			"questions_json": strProp("JSON array for a multi-question interview, e.g. [{\"header\":\"Database\",\"question\":\"Which DB?\",\"options\":[\"(Recommended) SQLite\",\"Postgres\"],\"multi_select\":false,\"allow_other\":true,\"placeholder\":\"...\"}]."),
		})),
		toolDef("request_secret_file", "Request a secret (API key, token, password, or private key) as a whole file the user will provide securely. The secret is written into /workspace with mode 0600 and is NEVER shown in chat, transcripts, or logs. Use this for any secret, token, or key file.", objSchema(map[string]any{
			"name":             strProp("Short human-readable name for the secret (never include the raw secret value)."),
			"description":      strProp("Why the secret is needed and what it will be used for (never include the raw secret value)."),
			"path":             strProp("Destination path inside /workspace (e.g. /workspace/secrets/token.txt)."),
			"overwrite":        boolProp("Allow replacing an existing file at path (default false)."),
			"trailing_newline": boolProp("Append a trailing newline to the saved secret (default false)."),
		}, "name", "description", "path")),
		toolDef("request_secret_env", "Request a secret as a VAR_NAME=value entry in a .env file. The value is written with mode 0600 and is NEVER shown in chat, transcripts, or logs. Use this for environment-variable secrets.", objSchema(map[string]any{
			"var_name":    strProp("Environment variable name (e.g. DIGITALOCEAN_ACCESS_TOKEN)."),
			"description": strProp("Why the secret is needed and what it will be used for (never include the raw secret value)."),
			"path":        strProp("Destination .env path inside /workspace (e.g. /workspace/.env)."),
			"name":        strProp("Optional display label (defaults to var_name)."),
			"overwrite":   boolProp("Allow updating an already-defined variable (default false)."),
		}, "var_name", "description", "path")),
		toolDef("flag_alert", "Raise a prominent alert banner and card in the user's chat window that stays pinned until the user explicitly dismisses it. You MUST call this tool whenever a real secret, API token, password, or private key is accidentally revealed in your thinking, tool output, or conversation context (never repeat the raw secret inside title or message).", objSchema(map[string]any{
			"title":    strProp("Short urgent alert headline (never include raw secret values)."),
			"message":  strProp("Clear explanation of what happened, which credential/file/command was affected, and recommended action such as rotating the token (never include raw secret values)."),
			"severity": strEnumProp("Alert severity (default critical).", []string{"critical", "warning", "info"}),
			"category": strEnumProp("Alert category (default secret_exposure).", []string{"secret_exposure", "security", "action_required", "notice"}),
		}, "title", "message")),
	}
	if _, ok := e.deps.Sandbox.(actorMonitorSandbox); ok {
		defs = append(defs,
			toolDef("monitor", "Start a background shell command whose stdout is streamed back to this bot as monitor_event wakeups. Use for long-running or watchful work (waiting on a droplet, cloud-init, DNS, a build, dev-server logs, or a file) instead of polling in a loop: pass a quiet filter/watch command that prints nothing while waiting and only prints concise lines on state changes, errors, or readiness. You are woken automatically whenever stdout is emitted or the monitor exits; do NOT poll.", objSchema(map[string]any{
				"command":         strProp("The shell command to run in the background (e.g. `until curl -sf http://localhost:3000 >/dev/null; do sleep 5; done; echo ready`, or `tail -n0 -f app.log | grep --line-buffered -E 'ERROR|Listening'`)."),
				"description":     strProp("Short human-readable label for this monitor (e.g. 'Wait for droplet SSH')."),
				"cwd":             strProp("Working directory inside the sandbox (defaults to the bot's default_cwd)."),
				"timeout_seconds": intProp("Maximum runtime before an automatic timeout notice (default 600, max 86400; ignored when persistent=true)."),
				"persistent":      boolProp("Run until the command exits on its own or is stopped with monitor_stop (default false; non-persistent monitors auto-timeout)."),
			}, "command", "description")),
			toolDef("monitor_stop", "Stop a running background monitor started by this bot (or any monitor in this Pod).", objSchema(map[string]any{
				"monitor_id": strProp("Monitor id to stop."),
			}, "monitor_id")),
			toolDef("monitor_list", "List active background monitors (this bot's by default, or all monitors in this Pod).", objSchema(map[string]any{
				"all_pod_bots": boolProp("List every active monitor in this Pod instead of only this bot's (default false)."),
			})),
		)
	}
	if _, ok := e.deps.Sandbox.(model.ShaderRenderer); ok {
		defs = append(defs, shaderToolDefinitions()...)
	}
	if e.deps.Searcher != nil && e.deps.Searcher.Enabled() {
		defs = append(defs, toolDef("web_search", "Search the web via SearXNG.", objSchema(map[string]any{
			"query":      strProp("The search query."),
			"categories": strProp("Comma-separated SearXNG categories."),
			"time_range": strProp("Time range (e.g. day, week, month, year)."),
			"limit":      intProp("Maximum number of results to return."),
		}, "query")))
	}
	defs = append(defs,
		toolDef("web_fetch", "Fetch an HTTP(S) URL and extract clean Markdown/text.", objSchema(map[string]any{
			"url":       strProp("The URL to fetch."),
			"format":    strEnumProp("Output format.", []string{"markdown", "text", "raw"}),
			"max_chars": intProp("Maximum characters to return inline (large pages spill to a blob)."),
			"offset":    intProp("Character offset to start reading from."),
		}, "url")),
		toolDef("send_bot_message", "Send an order or reply to another bot in this Pod (or a permitted cross-pod bot).", objSchema(map[string]any{
			"to_bot":        strProp("Target bot name, or <pod_slug>/<bot_name> for a permitted cross-pod target."),
			"message":       strProp("The message to deliver."),
			"reply_to_task": strProp("Optional task id to route this reply to (echo it back from a task-stamped envelope's task attribute)."),
		}, "to_bot", "message")),
		toolDef("search_transcript", "Search or page through this bot's lifelong history.", objSchema(map[string]any{
			"query":     strProp("FTS5 search query (falls back to a case-insensitive substring search)."),
			"start_seq": intProp("Starting message sequence for range reads."),
			"end_seq":   intProp("Last message sequence for range reads (inclusive)."),
			"seq":       intProp("Shortcut to read a single message by exact seq in FULL (implies full=true, start_seq=end_seq=seq, limit=1)."),
			"full":      boolProp("Return full, newline-preserving message bodies (default false = match-centered preview)."),
			"max_chars": intProp("Total rune budget in full mode (default 12000, max 32000)."),
			"limit":     intProp("Maximum messages to return."),
			"blob_id":   strProp("Read a spilled transcript blob by id instead of searching."),
		})),
		toolDef("schedule_wake", "Manage one-shot timers or cron wakeups for this bot.", objSchema(map[string]any{
			"action":        strEnumProp("create, list, or cancel.", []string{"create", "list", "cancel"}),
			"delay_seconds": intProp("Seconds until a one-shot timer fires."),
			"cron_expr":     strProp("5-field cron expression (minute hour dom month dow)."),
			"prompt":        strProp("The prompt delivered when the schedule fires."),
			"schedule_id":   strProp("Schedule id to cancel."),
		}, "action")),
		toolDef("list_tasks", "List this bot's child tasks (or, for a task, its parent's tasks) with id, title, status, description, timestamps, and result summary.", objSchema(map[string]any{})),
		toolDef("read_task", "Read the transcript of a task under this bot's parent (bounded, with optional seq range / text query).", objSchema(map[string]any{
			"task_id":   strProp("Task id to read."),
			"start_seq": intProp("First message seq to include (optional)."),
			"end_seq":   intProp("Last message seq to include (optional)."),
			"seq":       intProp("Shortcut to read a single message by exact seq in FULL (implies full=true, start_seq=end_seq=seq, limit=1)."),
			"query":     strProp("Case-insensitive substring filter (optional)."),
			"full":      boolProp("Return full, newline-preserving message bodies (default false = match-centered preview)."),
			"max_chars": intProp("Total rune budget in full mode (default 12000, max 32000)."),
			"limit":     intProp("Maximum messages to return (default 20)."),
		}, "task_id")),
	)
	if !bot.IsTask() {
		defs = append(defs, toolDef("memory_update", "Read or update this bot's pinned /workspace/bots/<name>/MEMORY.md.", objSchema(map[string]any{
			"action":  strEnumProp("read or write.", []string{"read", "write"}),
			"content": strProp("New MEMORY.md content (for write)."),
		}, "action")))
	}
	if bot.IsTask() {
		defs = append(defs, toolDef("read_parent_history", "Read the parent bot's conversation history (task-only, bounded, with optional seq range / text query).", objSchema(map[string]any{
			"start_seq": intProp("First message seq to include (optional)."),
			"end_seq":   intProp("Last message seq to include (optional)."),
			"seq":       intProp("Shortcut to read a single message by exact seq in FULL (implies full=true, start_seq=end_seq=seq, limit=1)."),
			"query":     strProp("Case-insensitive substring filter (optional)."),
			"full":      boolProp("Return full, newline-preserving message bodies (default false = match-centered preview)."),
			"max_chars": intProp("Total rune budget in full mode (default 12000, max 32000)."),
			"limit":     intProp("Maximum messages to return (default 20)."),
		})))
		if bot.IsOneOffTask() {
			defs = append(defs, toolDef("complete_task", "Complete this task and return its deliverable to the parent bot. TERMINAL: no further tool calls run this turn. Record durable facts for the parent in facts (MEMORY.md is read-only for tasks).", objSchema(map[string]any{
				"summary": strProp("Concise one-line summary of what the task accomplished (shown on timeline cards)."),
				"output":  strProp("The full deliverable / answer / produced content to hand back to the parent bot (e.g. the story, report, findings, code, or file paths). The parent bot only sees what is returned here — include the complete result, not just a summary."),
				"facts":   strProp("Optional durable facts for the parent to consider recording in MEMORY.md."),
			}, "summary")))
		}
	} else if e.EnableStartTask {
		if e.canStartTasks(bot) {
			defs = append(defs,
				toolDef("start_task", "Create a new child task under this bot to perform work in its own thread.", objSchema(map[string]any{
					"title":       strProp("Required short task name/title (2-6 words) shown in the task list."),
					"description": strProp("Required one-sentence summary of what the task should accomplish."),
					"mode": strEnumProp(
						"Required lifecycle mode. Decide before creating the task: \"one_off\" for a bounded job with a definite end and a result to hand back (install X, fix a bug, generate a picture, run a multi-step check) — it runs to completion, closes itself, and reports back here (prefer \"one_off\" when another bot requested the work so the result can be relayed back); \"open_ended\" for ongoing or interactive work the user will keep steering in its own chat (build me an app, a long project, an interactive session) — it opens as its own tile and stays open until the user closes it.",
						[]string{model.TaskModeOneOff, model.TaskModeOpenEnded},
					),
					"prompt": strProp("Optional initial work prompt (defaults to description). Include full context and specifics so the task can start immediately."),
				}, "title", "description", "mode")),
			)
		}
		defs = append(defs,
			toolDef("send_to_task", "Evaluate a child task's reported output and send it back with revision notes or a follow-up message (reopening it if closed).", objSchema(map[string]any{
				"task_id": strProp("Task id to send back to."),
				"message": strProp("The revision notes / message to deliver to the task."),
			}, "task_id", "message")),
		)
	}
	return defs
}

// executeTool parses tool-call arguments and dispatches to the right handler.
func (e *Engine) executeTool(tc *toolCtx, call model.ToolCall) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		e.recordLog("warn", "tool:"+call.Function.Name, tc.pod, tc.bot, "Invalid tool-call arguments JSON", err.Error())
		return "error: invalid arguments JSON: " + err.Error()
	}
	result, err := e.dispatchTool(tc, call.Function.Name, args)
	if errors.As(err, new(writeStopped)) {
		return err.Error()
	}
	if err != nil {
		e.recordLog("warn", "tool:"+call.Function.Name, tc.pod, tc.bot, fmt.Sprintf("Tool %s failed", call.Function.Name), err.Error())
		return "error: " + err.Error()
	}
	return result
}

func (e *Engine) dispatchTool(tc *toolCtx, name string, args map[string]any) (string, error) {
	switch name {
	case "bash":
		return e.toolBash(tc, args)
	case "read_file":
		return e.toolReadFile(tc, args)
	case "view_image":
		return e.toolViewImage(tc, args)
	case "generate_image":
		return e.toolGenerateImage(tc, args)
	case "configure_avatar":
		return e.toolConfigureAvatar(tc, args)
	case "write_file":
		return e.toolWriteFile(tc, args)
	case "edit_file":
		return e.toolEditFile(tc, args)
	case "show_file":
		return e.toolShowFile(tc, args)
	case "show_preview":
		return e.toolShowPreview(tc, args)
	case "shader_screenshot":
		return e.toolShaderScreenshot(tc, args)
	case "shader_filmstrip":
		return e.toolShaderFilmstrip(tc, args)
	case "manage_process":
		return e.toolManageProcess(*tc, args)
	case "pod_services":
		return e.toolPodServices(tc, args)
	case "shader_view":
		return e.toolShaderView(tc, args)
	case "ask_questions", "ask_question", "interview":
		return e.toolAskQuestions(tc, args)
	case "request_secret_file":
		return e.toolRequestSecretFile(tc, args)
	case "request_secret_env":
		return e.toolRequestSecretEnv(tc, args)
	case "flag_alert":
		return e.toolFlagAlert(tc, args)
	case "web_search":
		return e.toolWebSearch(*tc, args)
	case "web_fetch":
		return e.toolWebFetch(*tc, args)
	case "send_bot_message":
		return e.toolSendBotMessage(*tc, args)
	case "memory_update":
		if tc.bot.IsTask() {
			return "", fmt.Errorf("tasks cannot call memory_update (MEMORY.md is read-only for tasks); record durable facts via complete_task's facts field")
		}
		return e.toolMemoryUpdate(*tc, args)
	case "search_transcript":
		return e.toolSearchTranscript(*tc, args)
	case "schedule_wake":
		return e.toolScheduleWake(*tc, args)
	case "list_tasks":
		return e.toolListTasks(tc, args)
	case "read_task":
		return e.toolReadTask(tc, args)
	case "read_parent_history":
		return e.toolReadParentHistory(tc, args)
	case "complete_task":
		return e.toolCompleteTask(tc, args)
	case "start_task":
		return e.toolStartTask(tc, args)
	case "send_to_task":
		return e.toolSendToTask(tc, args)
	case "monitor":
		return e.toolMonitor(tc, args)
	case "monitor_stop":
		return e.toolMonitorStop(tc, args)
	case "monitor_list":
		return e.toolMonitorList(tc, args)
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func (e *Engine) ensureMediaSynced(tc toolCtx) {
	if len(tc.pendingMedia) == 0 {
		return
	}
	if tc.mediaSynced != nil && *tc.mediaSynced {
		return
	}
	e.syncPodMediaToSandbox(tc.ctx, tc.pod, tc.bot, tc.pendingMedia)
	if tc.mediaSynced != nil {
		*tc.mediaSynced = true
	}
}

func (e *Engine) toolBash(tc *toolCtx, args map[string]any) (string, error) {
	command := strArg(args, "command")
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("command is required")
	}
	cwd := resolveToolCwd(strArg(args, "cwd"), tc.bot.DefaultCwd)
	waitSeconds := intArg(args, "wait_seconds", 30)
	background := boolArg(args, "background", false)
	notifyOnExit := boolArg(args, "notify_on_exit", false)

	if promptJSON, gated, err := e.checkBashApprovalGate(tc, model.BashApprovalPayload{
		Tool:         model.BashApprovalToolBash,
		Command:      command,
		Cwd:          cwd,
		WaitSeconds:  waitSeconds,
		Background:   background,
		NotifyOnExit: notifyOnExit,
	}); err != nil {
		return "", err
	} else if gated {
		return promptJSON, nil
	}

	e.ensureMediaSynced(*tc)
	res, err := e.deps.Sandbox.RunBash(tc.ctx, model.BashRequest{
		Pod:          tc.pod,
		BotID:        tc.bot.ID,
		BotName:      e.WorkspaceBotName(tc.ctx, tc.bot),
		BotEnv:       tc.bot.Env,
		Command:      command,
		Cwd:          cwd,
		WaitSeconds:  waitSeconds,
		Background:   background,
		NotifyOnExit: notifyOnExit,
	})
	if err != nil {
		return "", err
	}
	if res.Backgrounded {
		return fmt.Sprintf("Background process started: proc_id=%s log=%s\nDo NOT poll manage_process in a loop — end your turn now (or do independent work) and you will be woken automatically when it exits.", res.ProcID, res.LogPath), nil
	}
	e.publishWorkspaceChanged(tc.pod, tc.bot.ID, nil, "bash")
	inline, blobID, _ := e.spill(tc.pod.ID, res.Output)
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	b.WriteString(inline)
	if blobID != "" {
		fmt.Fprintf(&b, "\n(output spilled to blob /data/blobs/%s/%s)", tc.pod.ID, blobID)
	}
	return b.String(), nil
}

func (e *Engine) toolReadFile(tc *toolCtx, args map[string]any) (string, error) {
	path := strArg(args, "path")
	start := intArg(args, "start_line", 0)
	end := intArg(args, "end_line", 0)
	if strings.HasPrefix(path, "/data/blobs/") {
		rest := strings.TrimPrefix(path, "/data/blobs/")
		i := strings.Index(rest, "/")
		if i < 0 {
			return "", fmt.Errorf("invalid blob path %q", path)
		}
		blobPodID := rest[:i]
		blobID := strings.TrimPrefix(rest[i+1:], "/")
		if blobPodID != tc.pod.ID {
			return "", fmt.Errorf("blob access denied: blob belongs to pod %q, not %q", blobPodID, tc.pod.ID)
		}
		return e.readBlob(tc.pod.ID, blobID, start, end)
	}

	// Resolve relative paths against the bot's default_cwd and normalize.
	rawPath := strings.TrimSpace(path)
	if !strings.HasPrefix(rawPath, "/") {
		base := tc.bot.DefaultCwd
		if base == "" {
			base = "/workspace"
		}
		rawPath = filepath.Join(base, rawPath)
	}
	cleanPath := filepath.Clean(rawPath)

	// Auto-route raster images straight into multimodal vision so a model that
	// reaches for read_file on a /workspace/.../photo.png gets it on first try.
	if visionMIME(cleanPath) != "" {
		return e.toolViewImage(tc, map[string]any{"path": cleanPath})
	}

	// Serve built-in skills directly from the embedded FS so they work without
	// waking a reaped Pod or requiring an immediate sandbox image rebuild.
	if strings.HasPrefix(cleanPath, skills.BuiltinSkillsRoot+"/") {
		content, ok := skills.ReadBuiltinFile(cleanPath)
		if !ok {
			return "", nil
		}
		return formatNumberedLines(content, start, end), nil
	}

	if strings.HasPrefix(cleanPath, "/workspace/uploads/") {
		e.ensureMediaSynced(*tc)
	}
	return e.deps.Sandbox.ReadFile(tc.ctx, tc.pod, cleanPath, start, end)
}

func (e *Engine) toolViewImage(tc *toolCtx, args map[string]any) (string, error) {
	rawPath := strings.TrimSpace(strArg(args, "path"))
	if rawPath == "" {
		return "", fmt.Errorf("path is required")
	}
	if !strings.HasPrefix(rawPath, "/") {
		base := tc.bot.DefaultCwd
		if base == "" {
			base = "/workspace"
		}
		rawPath = filepath.Join(base, rawPath)
	}
	cleanPath := filepath.Clean(rawPath)
	if cleanPath != "/workspace" && !strings.HasPrefix(cleanPath, "/workspace/") {
		return "", fmt.Errorf("path must be inside /workspace")
	}
	if cleanPath == "/workspace" {
		return "", fmt.Errorf("cannot view the /workspace directory itself as an image")
	}

	if strings.HasPrefix(cleanPath, "/workspace/uploads/") {
		e.ensureMediaSynced(*tc)
	}

	raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanPath, maxViewImageBytes+1)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("image file is empty")
	}
	if len(raw) > maxViewImageBytes {
		return "", fmt.Errorf("image exceeds 10 MiB limit for vision inspection")
	}

	mime := detectVisionMIME(cleanPath, raw)
	if mime == "" {
		return "", fmt.Errorf("%s is not a supported raster image (supported: PNG, JPEG, GIF, WebP; for .svg files use read_file to inspect the XML)", cleanPath)
	}

	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)

	// Deduplicate by path, then enforce the per-step image budget.
	for _, img := range tc.viewedImages {
		if img.Path == cleanPath {
			return fmt.Sprintf("Loaded image %s (%s, %d bytes) into vision input.", cleanPath, mime, len(raw)), nil
		}
	}
	if len(tc.viewedImages) >= maxVisionImagesPerPrompt {
		return "", fmt.Errorf("maximum of 4 images can be loaded per step — inspect these first, then call view_image again if needed")
	}

	tc.viewedImages = append(tc.viewedImages, viewedWorkspaceImage{
		Path:    cleanPath,
		MIME:    mime,
		Size:    len(raw),
		DataURL: dataURL,
	})
	return fmt.Sprintf("Loaded image %s (%s, %d bytes) into vision input.", cleanPath, mime, len(raw)), nil
}

// resolveAccountImageGen returns the image settings for a turn in pod, whoever started it:
// those of the user who created the pod, completed with the server's by imagegen.Account, and
// never those of another user.
func (e *Engine) resolveAccountImageGen(ctx context.Context, pod model.Pod) (baseURL, apiKey, imgModel string, enabled bool) {
	var settings *model.UserSettings
	if e.deps.Store != nil {
		if us, err := e.deps.Store.GetUserSettings(ctx, pod.CreatedBy); err == nil && us != nil {
			settings = us
		}
	}
	admin := settings != nil && imagegen.IsSSH(settings.ImageBaseURL) && e.isAdmin(ctx, pod.CreatedBy)
	return imagegen.Account(settings, admin, e.deps.Cfg.ImageBaseURL, e.deps.Cfg.ImageAPIKey, e.deps.Cfg.ImageModel)
}

func (e *Engine) isAdmin(ctx context.Context, user string) bool {
	if e.deps.Store == nil {
		return false
	}
	u, err := e.deps.Store.GetUser(ctx, user)
	return err == nil && u.IsAdmin()
}

// goldeneyeAlignOptions builds the Goldeneye texture-alignment options, wiring
// the account's image base URL/API key for the OpenAI vision pass and — when an
// LLM vision model is configured — a FallbackVision that routes through the
// control-plane LLM client with the numbered ruler inspection PNG (mirroring
// Server.buildGoldeneyeAlignOptions).
func (e *Engine) goldeneyeAlignOptions(ctx context.Context, pod model.Pod, bot model.Bot, baseURL, apiKey string) imagegen.GoldeneyeAlignOptions {
	opts := imagegen.GoldeneyeAlignOptions{
		OpenAIBaseURL: baseURL,
		OpenAIAPIKey:  apiKey,
		OutSize:       1024,
	}
	if e.deps.LLM != nil {
		target, rerr := e.resolveBotModel(ctx, pod, bot, "vision")
		if rerr == nil && target != nil && target.SupportsVision {
			ownerID := podOwnerID(pod)
			usageBotID, usageTaskID := model.BotUsageIDs(bot)
			opts.FallbackVision = func(vctx context.Context, rulerPNG []byte, prompt string) (string, error) {
				zero := 0.0
				resp, err := e.deps.LLM.CompleteStream(vctx, model.ChatRequest{
					Priority:    model.PriorityUI,
					UserID:      ownerID,
					BotID:       usageBotID,
					TaskID:      usageTaskID,
					Purpose:     model.UsagePurposeVision,
					Model:       target.ModelID,
					Target:      target,
					Temperature: &zero,
					Messages: []model.ChatMessage{{
						Role:      "user",
						Content:   prompt,
						ImageURLs: []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(rulerPNG)},
					}},
				}, func(model.StreamDelta) {})
				if err != nil {
					return "", err
				}
				return resp.Content, nil
			}
		}
	}
	return opts
}

// mergeAvatarConfig merges key/value pairs into a bot's avatar_config JSON
// object, returning the compact JSON string.
func mergeAvatarConfig(raw string, updates map[string]any) (string, error) {
	m := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return "", fmt.Errorf("avatar_config is not a valid JSON object")
		}
	}
	for k, v := range updates {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (e *Engine) toolGenerateImage(tc *toolCtx, args map[string]any) (string, error) {
	if e.deps.ImageGen == nil {
		return "", fmt.Errorf("account image generation is not configured — ask the user to add their OpenAI-compatible API key in the top-right account menu → Image Generation")
	}
	baseURL, apiKey, imgModel, enabled := e.resolveAccountImageGen(tc.ctx, tc.pod)
	if !enabled {
		return "", fmt.Errorf("account image generation is not configured — ask the user to add their OpenAI-compatible API key in the top-right account menu → Image Generation")
	}

	prompt := strings.TrimSpace(strArg(args, "prompt"))
	if prompt == "" {
		return "", fmt.Errorf("prompt is required")
	}
	goldeneye := boolArg(args, "goldeneye_uv_texture", false)
	goldeneyeTorso := boolArg(args, "goldeneye_torso_uv_texture", false)
	applyAvatar := boolArg(args, "apply_to_my_avatar", false)
	if goldeneye && goldeneyeTorso {
		return "", fmt.Errorf("goldeneye_uv_texture and goldeneye_torso_uv_texture are mutually exclusive")
	}
	if applyAvatar && !goldeneye && !goldeneyeTorso {
		return "", fmt.Errorf("apply_to_my_avatar requires goldeneye_uv_texture=true or goldeneye_torso_uv_texture=true")
	}
	if tc.bot.IsTask() && applyAvatar {
		return "", fmt.Errorf("tasks inherit their avatar from the parent bot; generate the texture and apply it to the parent bot instead")
	}

	// Resolve the destination path strictly inside /workspace (and never
	// /workspace/.ratchet).
	outPath := strings.TrimSpace(strArg(args, "output_path"))
	if outPath == "" {
		outPath = fmt.Sprintf("/workspace/images/gen-%d-%s.png", time.Now().Unix(), uuid.NewString()[:8])
	} else if !strings.HasPrefix(outPath, "/") {
		base := tc.bot.DefaultCwd
		if base == "" {
			base = "/workspace"
		}
		outPath = filepath.Join(base, outPath)
	}
	cleanOut := filepath.Clean(outPath)
	if cleanOut != "/workspace" && !strings.HasPrefix(cleanOut, "/workspace/") {
		return "", fmt.Errorf("output_path must be inside /workspace")
	}
	if cleanOut == "/workspace/.ratchet" || strings.HasPrefix(cleanOut, "/workspace/.ratchet/") {
		return "", fmt.Errorf("output_path must stay inside /workspace")
	}
	if strArg(args, "output_path") != "" {
		if err := e.refuseProtectedOutput(tc, cleanOut); err != nil {
			return "", err
		}
	}

	// Optional reference image (image-to-image edit / UV template repaint).
	var refImage []byte
	var refMIME, refName string
	if refPath := strings.TrimSpace(strArg(args, "reference_image_path")); refPath != "" {
		rawRef := refPath
		if !strings.HasPrefix(rawRef, "/") {
			base := tc.bot.DefaultCwd
			if base == "" {
				base = "/workspace"
			}
			rawRef = filepath.Join(base, rawRef)
		}
		refClean := filepath.Clean(rawRef)
		if refClean != "/workspace" && !strings.HasPrefix(refClean, "/workspace/") {
			return "", fmt.Errorf("reference_image_path must be inside /workspace")
		}
		raw, err := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, refClean, 16<<20)
		if err != nil {
			return "", err
		}
		if len(raw) == 0 {
			return "", fmt.Errorf("reference image is empty")
		}
		switch detectVisionMIME(refClean, raw) {
		case "image/png", "image/jpeg", "image/webp":
			refImage = raw
			refMIME = detectVisionMIME(refClean, raw)
			refName = filepath.Base(refClean)
		default:
			return "", fmt.Errorf("reference image must be a PNG, JPEG, or WebP file")
		}
	}

	size := strArg(args, "size")
	if size == "" {
		size = "1024x1024"
	}
	finalPrompt := prompt
	inputFidelity := ""
	if goldeneye {
		size = "1024x1024"
		finalPrompt = model.GoldeneyeUVPrompt(prompt)
		if len(refImage) == 0 {
			refImage, _ = imagegen.RenderGoldeneyeUVTemplatePNG(1024)
			refName = "template.png"
			refMIME = "image/png"
		}
		inputFidelity = "high"
	}
	if goldeneyeTorso {
		size = "1024x1024"
		finalPrompt = model.GoldeneyeTorsoUVPrompt(prompt)
		if len(refImage) == 0 {
			refImage, _ = imagegen.RenderGoldeneyeTorsoUVTemplatePNG(1024)
			refName = "template.png"
			refMIME = "image/png"
		}
		inputFidelity = "high"
	}

	res, err := e.deps.ImageGen.Generate(tc.ctx, model.ImageGenRequest{
		BaseURL:        baseURL,
		APIKey:         apiKey,
		Model:          imgModel,
		Prompt:         finalPrompt,
		Size:           size,
		ReferenceImage: refImage,
		ReferenceName:  refName,
		ReferenceMIME:  refMIME,
		InputFidelity:  inputFidelity,
	})
	if err != nil { // also in an admin's Pod, whose members read the timeline
		return "", sshconn.PublicError(baseURL, err)
	}
	if len(res.Data) == 0 {
		return "", fmt.Errorf("image generation returned empty data")
	}

	// Automatically align a Goldeneye texture onto GOLDENEYE_UV_V1 (stripping
	// any clothing/collar); fall back to the raw bytes when the result is not a
	// decodable image (e.g. a unit-test fake returning non-image dummy bytes).
	var aligned imagegen.GoldeneyeAlignResult
	if goldeneye {
		aligned, _ = imagegen.AlignGoldeneyeUVTexture(tc.ctx, res.Data, e.goldeneyeAlignOptions(tc.ctx, tc.pod, tc.bot, baseURL, apiKey))
	}
	writeData := res.Data
	if goldeneye && len(aligned.PNG) > 0 {
		writeData = aligned.PNG
	}
	if _, err := e.deps.Sandbox.WriteWorkspaceFile(tc.ctx, tc.pod, cleanOut, bytes.NewReader(writeData)); err != nil {
		return "", err
	}
	e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{cleanOut}, "generate_image")

	msg := fmt.Sprintf("Generated image saved to %s (%s, %d bytes).", cleanOut, res.MIME, len(writeData))

	if applyAvatar {
		fresh, err := e.deps.Store.GetBot(tc.ctx, tc.bot.ID)
		if err != nil {
			return "", err
		}
		texURL := fmt.Sprintf("/api/pods/%s/files?path=%s&t=%d", url.PathEscape(tc.pod.ID), url.QueryEscape(cleanOut), time.Now().UnixMilli())
		updates := map[string]any{}
		if goldeneyeTorso {
			updates["torsoTexture"] = texURL
		} else {
			updates["texture"] = texURL
			if aligned.DetectedEyeColor != "" {
				var existing map[string]any
				if strings.TrimSpace(fresh.AvatarConfig) != "" {
					_ = json.Unmarshal([]byte(fresh.AvatarConfig), &existing)
				}
				if _, ok := existing["eyeColor"]; !ok {
					updates["eyeColor"] = aligned.DetectedEyeColor
				}
			}
		}
		cfg, err := mergeAvatarConfig(fresh.AvatarConfig, updates)
		if err != nil {
			return "", err
		}
		head := model.AvatarHeadGoldeneye
		_, updated, err := e.deps.Store.EditBot(tc.ctx, fresh.ID, func(model.Bot) (model.BotChange, error) {
			return model.BotChange{AvatarHead: &head, AvatarConfig: &cfg}, nil
		})
		if err != nil {
			return "", err
		}
		tc.bot = updated
		e.publishBot(tc.ctx, updated)
		if goldeneyeTorso {
			msg += " Applied as this bot's Goldeneye avatar torso texture."
		} else {
			msg += " Applied as this bot's Goldeneye avatar texture."
		}
	}

	return msg, nil
}

func normalizeWorkspaceEventPath(bot model.Bot, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		base := bot.DefaultCwd
		if base == "" {
			base = "/workspace"
		}
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

func (e *Engine) toolWriteFile(tc *toolCtx, args map[string]any) (string, error) {
	w := model.BashApprovalPayload{
		Tool:        model.BashApprovalToolWriteFile,
		FilePath:    strArg(args, "path"),
		FileContent: strArg(args, "content"),
		FileAppend:  boolArg(args, "append", false),
	}
	return e.gatedFileWrite(tc, w)
}

func (e *Engine) toolEditFile(tc *toolCtx, args map[string]any) (string, error) {
	w := model.BashApprovalPayload{
		Tool:            model.BashApprovalToolEditFile,
		FilePath:        strArg(args, "path"),
		EditTarget:      strArg(args, "target"),
		EditReplacement: strArg(args, "replacement"),
	}
	if w.EditTarget == "" {
		return "", fmt.Errorf("target is required")
	}
	return e.gatedFileWrite(tc, w)
}

// gatedFileWrite writes at once, or after the owner's approval when the file is one
// that the gate protects.
func (e *Engine) gatedFileWrite(tc *toolCtx, w model.BashApprovalPayload) (string, error) {
	if err := bashgate.CheckFilePath(w.Tool, w.FilePath); err != nil {
		return "", err
	}
	w.Command = bashgate.FileWriteCommand(w.Tool, w.FilePath)
	w.Cwd = resolveToolCwd("", tc.bot.DefaultCwd)
	promptJSON, gated, byRule, err := e.checkGate(tc, w)
	if err != nil {
		return "", err
	}
	if gated {
		return promptJSON, nil
	}
	return e.runFileWrite(tc.ctx, tc.pod, tc.bot, w, byRule)
}

// writeStopped is the result of a file write that was cancelled, as by Stop: no failure, and
// nobody saw how it went.
type writeStopped string

func (w writeStopped) Error() string { return string(w) }

// stoppedWrite is err, or what to say instead if the write was cancelled. The new content can
// be in place by then: the sandbox puts it there in one step, and answers after it.
func stoppedWrite(err error) error {
	if errors.Is(err, context.Canceled) {
		return writeStopped("stopped; the file may have changed")
	}
	return err
}

// runFileWrite does what w says and nothing else, now or after an approval. With exact
// (the owner or a rule allowed this path) it fails if a link leads the path elsewhere.
func (e *Engine) runFileWrite(ctx context.Context, pod model.Pod, bot model.Bot, w model.BashApprovalPayload, exact bool) (string, error) {
	write, edit := e.deps.Sandbox.WriteFile, e.deps.Sandbox.EditFile
	if exact {
		write, edit = e.deps.Sandbox.WriteFileExact, e.deps.Sandbox.EditFileExact
	}
	path, result := w.FilePath, "Edit applied."
	changed := func() {
		e.publishWorkspaceChanged(pod, bot.ID, []string{normalizeWorkspaceEventPath(bot, path)}, w.Tool)
	}
	ended := func(err error) (string, error) {
		if err = stoppedWrite(err); errors.As(err, new(writeStopped)) {
			changed()
		}
		return "", err
	}
	switch {
	case w.Tool == model.BashApprovalToolEditFile:
		if err := edit(ctx, pod, path, w.EditTarget, w.EditReplacement); err != nil {
			return ended(err)
		}
	case w.FileAppend:
		existing, rerr := e.deps.Sandbox.ReadFileBytes(ctx, pod, path, 16*1024*1024)
		if rerr != nil {
			// Only a missing file counts as an empty one: after any other error the write
			// would replace what could not be read.
			if errors.Is(rerr, context.Canceled) {
				return "", writeStopped("stopped; nothing was appended")
			}
			if !errors.Is(rerr, model.ErrWorkspaceNotFound) {
				return "", fmt.Errorf("nothing was appended, as the file could not be read: %w", rerr)
			}
			existing = nil
		}
		combined := string(existing) + w.FileContent
		if err := write(ctx, pod, path, combined); err != nil {
			return ended(err)
		}
		result = fmt.Sprintf("Appended %d bytes to %s (total %d bytes).", len(w.FileContent), path, len(combined))
	default:
		if err := write(ctx, pod, path, w.FileContent); err != nil {
			return ended(err)
		}
		result = fmt.Sprintf("Wrote %d bytes to %s.", len(w.FileContent), path)
	}
	changed()
	return result, nil
}

// parseShowFileFragment interprets a trailing `#fragment` stripped from a
// show_file path: `#L42` -> (anchor="", line=42, start=0, end=0),
// `#L10-L20` / `#L10-20` -> (anchor="", line=0, start=10, end=20),
// and `#section-slug` -> (anchor="section-slug", line=0, start=0, end=0).
func parseShowFileFragment(rawFrag string) (fragAnchor string, fragLine, fragStart, fragEnd int) {
	frag := strings.TrimSpace(rawFrag)
	if frag == "" {
		return "", 0, 0, 0
	}
	if unescaped, err := url.PathUnescape(frag); err == nil {
		frag = unescaped
	}
	frag = strings.TrimSpace(strings.TrimLeft(frag, "#"))
	if frag == "" {
		return "", 0, 0, 0
	}
	if len(frag) >= 2 && (frag[0] == 'L' || frag[0] == 'l') {
		rest := frag[1:]
		if dash := strings.IndexByte(rest, '-'); dash > 0 {
			left := rest[:dash]
			right := strings.TrimPrefix(strings.TrimPrefix(rest[dash+1:], "L"), "l")
			n1, err1 := strconv.Atoi(left)
			n2, err2 := strconv.Atoi(right)
			if err1 == nil && err2 == nil && n1 >= 1 && n2 >= 1 {
				if n2 < n1 {
					n2 = n1
				}
				return "", 0, n1, n2
			}
		} else if n1, err1 := strconv.Atoi(rest); err1 == nil && n1 >= 1 {
			return "", n1, 0, 0
		}
	}
	return frag, 0, 0, 0
}

func (e *Engine) toolShowFile(tc *toolCtx, args map[string]any) (string, error) {
	rawPath := strings.TrimSpace(strArg(args, "path"))
	if rawPath == "" {
		return "", fmt.Errorf("path is required")
	}
	base := tc.bot.DefaultCwd
	if base == "" {
		base = "/workspace"
	}
	resolvedPath := rawPath
	if !strings.HasPrefix(resolvedPath, "/") {
		resolvedPath = filepath.Join(base, resolvedPath)
	}
	cleanPath := filepath.Clean(resolvedPath)
	if cleanPath != "/workspace" && !strings.HasPrefix(cleanPath, "/workspace/") {
		return "", fmt.Errorf("path must be inside /workspace")
	}

	if rawAnchorVal, ok := args["anchor"]; ok && rawAnchorVal != nil {
		if _, isStr := rawAnchorVal.(string); !isStr {
			return "", fmt.Errorf("anchor must be a string")
		}
	}
	anchor := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(strArg(args, "anchor")), "#"))

	line, err := optionalLineArg(args, "line")
	if err != nil {
		return "", err
	}
	startLine, err := optionalLineArg(args, "start_line")
	if err != nil {
		return "", err
	}
	endLine, err := optionalLineArg(args, "end_line")
	if err != nil {
		return "", err
	}

	preview := model.WorkspaceFilePreview{Path: cleanPath, IsDir: cleanPath == "/workspace"}
	if cleanPath != "/workspace" {
		preview, err = e.deps.Sandbox.ReadWorkspaceFile(tc.ctx, tc.pod, cleanPath, 64)
		if err != nil {
			if idx := strings.Index(resolvedPath, "#"); idx >= 0 {
				pathPart := strings.TrimSpace(resolvedPath[:idx])
				fragPart := resolvedPath[idx+1:]
				if pathPart != "" {
					if !strings.HasPrefix(pathPart, "/") {
						pathPart = filepath.Join(base, pathPart)
					}
					candidateClean := filepath.Clean(pathPart)
					if candidateClean != "/workspace" && !strings.HasPrefix(candidateClean, "/workspace/") {
						return "", fmt.Errorf("path must be inside /workspace")
					}
					var retryPreview model.WorkspaceFilePreview
					var retryErr error
					if candidateClean == "/workspace" {
						retryPreview = model.WorkspaceFilePreview{Path: "/workspace", IsDir: true}
					} else {
						retryPreview, retryErr = e.deps.Sandbox.ReadWorkspaceFile(tc.ctx, tc.pod, candidateClean, 64)
					}
					if retryErr == nil {
						cleanPath = candidateClean
						preview = retryPreview
						err = nil
						fragAnchor, fragLine, fragStart, fragEnd := parseShowFileFragment(fragPart)
						if fragAnchor != "" && anchor == "" {
							anchor = fragAnchor
						}
						if fragLine > 0 && line == 0 && startLine == 0 {
							line = fragLine
						}
						if fragStart > 0 && startLine == 0 && line == 0 {
							startLine = fragStart
							if endLine == 0 {
								endLine = fragEnd
							}
						}
					}
				}
			}
			if err != nil {
				return "", err
			}
		}
	}

	if startLine == 0 {
		startLine = line
	}
	if startLine > 0 && endLine < startLine {
		endLine = startLine
	}
	if startLine == 0 {
		endLine = 0
	}

	isDir := preview.IsDir || cleanPath == "/workspace"
	if isDir {
		anchor = ""
		line = 0
		startLine = 0
		endLine = 0
	}

	e.publish(model.SSEEvent{
		Type:  "show_file",
		PodID: tc.pod.ID,
		BotID: tc.bot.ID,
		Payload: model.ShowFilePayload{
			PodID:     tc.pod.ID,
			BotID:     tc.bot.ID,
			Path:      cleanPath,
			IsDir:     isDir,
			Anchor:    anchor,
			Line:      line,
			StartLine: startLine,
			EndLine:   endLine,
		},
	})

	if isDir {
		return fmt.Sprintf("Displayed directory %s in the user's File Browser.", cleanPath), nil
	}
	var targetParts []string
	if anchor != "" {
		targetParts = append(targetParts, fmt.Sprintf("section #%s", anchor))
	}
	if startLine > 0 {
		if endLine > startLine {
			targetParts = append(targetParts, fmt.Sprintf("lines %d-%d", startLine, endLine))
		} else {
			targetParts = append(targetParts, fmt.Sprintf("line %d", startLine))
		}
	}
	if len(targetParts) > 0 {
		return fmt.Sprintf("Displayed %s (%s) in the user's File Viewer.", cleanPath, strings.Join(targetParts, ", ")), nil
	}
	return fmt.Sprintf("Displayed %s in the user's File Viewer.", cleanPath), nil
}

const (
	actorPreviewReservedPrefix = "/__ratchet_preview/"
	actorPreviewMaxBookmarks   = 100
	actorPreviewMaxNameLen     = 100
	actorPreviewMaxPathLen     = 2048
	actorDefaultPodCDPPort     = 9222
	actorPreviewMaxWaitMS      = 5000
	actorPreviewMaxEvalJSBytes = 16 * 1024
)

type actorPreviewBookmarkStore interface {
	ListPreviewBookmarks(ctx context.Context, podID string) ([]model.PreviewBookmark, error)
	CreatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) (model.PreviewBookmark, error)
	UpdatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) error
}

func validActorPreviewPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return false
	}
	if len(path) > actorPreviewMaxPathLen || strings.HasPrefix(path, actorPreviewReservedPrefix) {
		return false
	}
	for _, c := range path {
		if c == '\\' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	u, err := url.Parse(path)
	return err == nil && u.Scheme == "" && u.Host == ""
}

func optionalStrictIntArg(args map[string]any, key string) (int, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	switch val := v.(type) {
	case int:
		return val, true, nil
	case int64:
		return int(val), true, nil
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val != math.Trunc(val) {
			return 0, true, fmt.Errorf("%s must be an integer", key)
		}
		return int(val), true, nil
	case json.Number:
		i, err := val.Int64()
		if err != nil {
			return 0, true, fmt.Errorf("%s must be an integer", key)
		}
		return int(i), true, nil
	default:
		return 0, true, fmt.Errorf("%s must be an integer", key)
	}
}

func optionalStrictBoolArg(args map[string]any, key string, def bool) (bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return def, nil
	}
	b, isBool := v.(bool)
	if !isBool {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return b, nil
}

func parseShowPreviewZoom(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	switch z := v.(type) {
	case string:
		s := strings.TrimSpace(z)
		if s == "" {
			return "", nil
		}
		if strings.EqualFold(s, "fit") {
			return "fit", nil
		}
		numStr := strings.TrimSpace(strings.TrimSuffix(s, "%"))
		pct, err := strconv.ParseFloat(numStr, 64)
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 10 || pct > 400 {
			return "", fmt.Errorf("zoom must be 'fit' or a percentage between 10 and 400")
		}
		return s, nil
	case int:
		if z < 10 || z > 400 {
			return "", fmt.Errorf("zoom must be 'fit' or a percentage between 10 and 400")
		}
		return strconv.Itoa(z), nil
	case int64:
		if z < 10 || z > 400 {
			return "", fmt.Errorf("zoom must be 'fit' or a percentage between 10 and 400")
		}
		return strconv.FormatInt(z, 10), nil
	case float64:
		if math.IsNaN(z) || math.IsInf(z, 0) || z < 10 || z > 400 {
			return "", fmt.Errorf("zoom must be 'fit' or a percentage between 10 and 400")
		}
		if z == math.Trunc(z) {
			return strconv.Itoa(int(z)), nil
		}
		return strconv.FormatFloat(z, 'f', -1, 64), nil
	case json.Number:
		pct, err := z.Float64()
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 10 || pct > 400 {
			return "", fmt.Errorf("zoom must be 'fit' or a percentage between 10 and 400")
		}
		return z.String(), nil
	default:
		return "", fmt.Errorf("zoom must be 'fit' or a percentage")
	}
}

func parseShowPreviewScreenshotArg(raw any, defaultCwd string) (capture bool, cleanPath string, err error) {
	if raw == nil {
		return false, "", nil
	}
	switch v := raw.(type) {
	case bool:
		return v, "", nil
	case string:
		s := strings.TrimSpace(v)
		switch strings.ToLower(s) {
		case "", "false", "0", "no":
			return false, "", nil
		case "true", "1", "yes":
			return true, "", nil
		}
		for _, r := range s {
			if r < 0x20 || r == 0x7f || r == '\\' {
				return false, "", fmt.Errorf("screenshot path contains invalid characters")
			}
		}
		for _, seg := range strings.Split(s, "/") {
			if seg == ".." {
				return false, "", fmt.Errorf("screenshot path must not contain '..'")
			}
		}
		resolved := s
		if !strings.HasPrefix(resolved, "/") {
			base := strings.TrimSpace(defaultCwd)
			if base == "" {
				base = "/workspace"
			}
			resolved = filepath.Join(base, resolved)
		}
		clean := filepath.Clean(resolved)
		if !strings.HasPrefix(clean, "/workspace/") {
			return false, "", fmt.Errorf("screenshot path must be inside /workspace")
		}
		if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
			return false, "", fmt.Errorf("screenshot path cannot target /workspace/.ratchet")
		}
		if !strings.EqualFold(filepath.Ext(clean), ".png") || strings.EqualFold(filepath.Base(clean), ".png") {
			return false, "", fmt.Errorf("screenshot path must have a .png filename")
		}
		return true, clean, nil
	default:
		return false, "", fmt.Errorf("screenshot must be a boolean or a /workspace/...png path")
	}
}

func (e *Engine) toolShowPreview(tc *toolCtx, args map[string]any) (string, error) {
	if e.isPodLocked(tc.pod) {
		return "", model.ErrPodLocked
	}

	port, hasPort, err := optionalStrictIntArg(args, "port")
	if err != nil {
		return "", err
	}
	if hasPort && (port < 1 || port > 65535) {
		return "", fmt.Errorf("port must be between 1 and 65535")
	}
	if hasPort {
		if pv, ok := e.previewController().(model.PreviewPortValidator); ok {
			if err := pv.ValidatePreviewPort(tc.ctx, tc.pod, port); err != nil {
				return "", err
			}
		} else if port == actorDefaultPodCDPPort {
			return "", fmt.Errorf("port cannot target the internal CDP debugging endpoint")
		}
	}

	var path string
	if rawPath, ok := args["path"]; ok && rawPath != nil {
		s, isStr := rawPath.(string)
		if !isStr {
			return "", fmt.Errorf("path must be a string")
		}
		path = strings.TrimSpace(s)
		if path != "" && !validActorPreviewPath(path) {
			return "", fmt.Errorf("path must be a valid absolute path starting with '/'")
		}
	}
	if hasPort && path == "" {
		path = "/"
	}

	mode := "cdp"
	if rawMode, ok := args["mode"]; ok && rawMode != nil {
		s, isStr := rawMode.(string)
		if !isStr {
			return "", fmt.Errorf("mode must be 'cdp' or 'iframe'")
		}
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			if s != "cdp" && s != "iframe" {
				return "", fmt.Errorf("mode must be 'cdp' or 'iframe'")
			}
			mode = s
		}
	}

	var viewportMode, preset string
	var presetW, presetH int
	var mobile bool
	if rawVP, ok := args["viewport"]; ok && rawVP != nil {
		s, isStr := rawVP.(string)
		if !isStr {
			return "", fmt.Errorf("viewport must be a string preset")
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "":
		case "responsive":
			viewportMode = "responsive"
		case "mobile":
			viewportMode = "fixed"
			preset = "mobile"
			presetW, presetH = 390, 844
			mobile = true
		case "tablet":
			viewportMode = "fixed"
			preset = "tablet"
			presetW, presetH = 768, 1024
			mobile = true
		case "laptop":
			viewportMode = "fixed"
			preset = "laptop"
			presetW, presetH = 1280, 800
		case "desktop":
			viewportMode = "fixed"
			preset = "desktop"
			presetW, presetH = 1440, 900
		default:
			return "", fmt.Errorf("viewport must be one of: responsive, mobile, tablet, laptop, desktop")
		}
	}

	width, hasWidth, err := optionalStrictIntArg(args, "width")
	if err != nil {
		return "", err
	}
	height, hasHeight, err := optionalStrictIntArg(args, "height")
	if err != nil {
		return "", err
	}
	if hasWidth && (width < 200 || width > 3840) {
		return "", fmt.Errorf("width must be between 200 and 3840")
	}
	if hasHeight && (height < 200 || height > 3840) {
		return "", fmt.Errorf("height must be between 200 and 3840")
	}
	if hasWidth != hasHeight && presetW == 0 {
		return "", fmt.Errorf("both width and height (200..3840) must be provided for a fixed viewport")
	}
	if !hasWidth && presetW > 0 {
		width = presetW
	}
	if !hasHeight && presetH > 0 {
		height = presetH
	}
	if width > 0 && height > 0 {
		viewportMode = "fixed"
		if preset != "" && (width != presetW || height != presetH) {
			preset = ""
		}
	}

	zoom, err := parseShowPreviewZoom(args["zoom"])
	if err != nil {
		return "", err
	}
	if zoom == "" && viewportMode == "fixed" {
		zoom = "fit"
	}

	var bookmarkName string
	if rawBM, ok := args["bookmark_name"]; ok && rawBM != nil {
		s, isStr := rawBM.(string)
		if !isStr {
			return "", fmt.Errorf("bookmark_name must be a string")
		}
		bookmarkName = strings.TrimSpace(s)
		if bookmarkName != "" {
			if utf8.RuneCountInString(bookmarkName) > actorPreviewMaxNameLen {
				return "", fmt.Errorf("bookmark_name must be at most %d characters", actorPreviewMaxNameLen)
			}
			if strings.ContainsFunc(bookmarkName, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return "", fmt.Errorf("bookmark_name must not contain control characters")
			}
		}
	}

	captureScreenshot, screenshotPath, err := parseShowPreviewScreenshotArg(args["screenshot"], tc.bot.DefaultCwd)
	if err != nil {
		return "", err
	}
	if screenshotPath != "" {
		if err := e.refuseProtectedOutput(tc, screenshotPath); err != nil {
			return "", err
		}
	}

	fullPage, err := optionalStrictBoolArg(args, "full_page", false)
	if err != nil {
		return "", err
	}
	openUI, err := optionalStrictBoolArg(args, "open", true)
	if err != nil {
		return "", err
	}
	waitMS, hasWait, err := optionalStrictIntArg(args, "wait_ms")
	if err != nil {
		return "", err
	}
	if hasWait {
		if waitMS < 0 {
			waitMS = 0
		} else if waitMS > actorPreviewMaxWaitMS {
			waitMS = actorPreviewMaxWaitMS
		}
	}

	var evalJS string
	if rawEval, ok := args["eval_js"]; ok && rawEval != nil {
		s, isStr := rawEval.(string)
		if !isStr {
			return "", fmt.Errorf("eval_js must be a string")
		}
		if len(s) > actorPreviewMaxEvalJSBytes {
			return "", fmt.Errorf("eval_js exceeds maximum length of %d bytes", actorPreviewMaxEvalJSBytes)
		}
		if strings.TrimSpace(s) != "" {
			evalJS = s
		}
	}
	if evalJS != "" {
		mode = "cdp"
	}

	var driveRes model.PreviewDriveResult
	if mode == "cdp" || captureScreenshot || evalJS != "" {
		pc := e.previewController()
		if pc == nil {
			return "", fmt.Errorf("live CDP preview is not configured on this server")
		}
		driveRes, err = pc.DrivePodPreview(tc.ctx, tc.pod, model.PreviewDriveRequest{
			Port:              port,
			Path:              path,
			Mode:              mode,
			ViewportMode:      viewportMode,
			Width:             width,
			Height:            height,
			DPR:               1,
			Mobile:            mobile,
			CaptureScreenshot: captureScreenshot,
			ScreenshotPath:    screenshotPath,
			FullPage:          fullPage,
			WaitMS:            waitMS,
			EvalJS:            evalJS,
		})
		if err != nil {
			return "", err
		}
	} else {
		// Pure iframe mode without screenshot requires an explicit port.
		if !hasPort || port < 1 || port > 65535 {
			return "", fmt.Errorf("port (1..65535) is required when mode='iframe'")
		}
		if path == "" {
			path = "/"
		}
		vpMode := viewportMode
		if vpMode == "" {
			vpMode = "responsive"
		}
		driveRes = model.PreviewDriveResult{
			Port:         port,
			Path:         path,
			URL:          fmt.Sprintf("http://127.0.0.1:%d%s", port, path),
			ViewportMode: vpMode,
			Width:        width,
			Height:       height,
		}
	}

	if e.isPodLocked(tc.pod) {
		return "", model.ErrPodLocked
	}

	var bookmarkID, bookmarkAction string
	if bookmarkName != "" {
		bmStore, ok := e.deps.Store.(actorPreviewBookmarkStore)
		if !ok {
			return "", fmt.Errorf("preview bookmarks are not supported by the current store")
		}
		existing, err := bmStore.ListPreviewBookmarks(tc.ctx, tc.pod.ID)
		if err != nil {
			return "", err
		}
		var matched *model.PreviewBookmark
		for i := range existing {
			if existing[i].Port == driveRes.Port && existing[i].Path == driveRes.Path {
				matched = &existing[i]
				break
			}
		}
		if matched == nil {
			for i := range existing {
				if existing[i].Name == bookmarkName {
					matched = &existing[i]
					break
				}
			}
		}
		if matched != nil {
			upd := *matched
			upd.Name = bookmarkName
			upd.Port = driveRes.Port
			upd.Path = driveRes.Path
			if err := bmStore.UpdatePreviewBookmark(tc.ctx, upd); err != nil {
				return "", err
			}
			bookmarkID = upd.ID
			bookmarkAction = "updated"
		} else {
			if len(existing) >= actorPreviewMaxBookmarks {
				return "", fmt.Errorf("this Pod already has the maximum number of preview bookmarks (%d)", actorPreviewMaxBookmarks)
			}
			created, err := bmStore.CreatePreviewBookmark(tc.ctx, model.PreviewBookmark{
				PodID: tc.pod.ID,
				Name:  bookmarkName,
				Port:  driveRes.Port,
				Path:  driveRes.Path,
			})
			if err != nil {
				return "", err
			}
			bookmarkID = created.ID
			bookmarkAction = "created"
		}
	}

	effectiveVPMode := driveRes.ViewportMode
	if viewportMode != "" {
		effectiveVPMode = viewportMode
	}
	if effectiveVPMode == "" {
		effectiveVPMode = "responsive"
	}
	payloadW, payloadH := 0, 0
	if effectiveVPMode == "fixed" {
		payloadW = width
		payloadH = height
		if payloadW == 0 {
			payloadW = driveRes.Width
		}
		if payloadH == 0 {
			payloadH = driveRes.Height
		}
	}

	if openUI && !e.isPodLocked(tc.pod) {
		e.publish(model.SSEEvent{
			Type:  "show_preview",
			PodID: tc.pod.ID,
			BotID: tc.bot.ID,
			Payload: model.ShowPreviewPayload{
				PodID:          tc.pod.ID,
				BotID:          tc.bot.ID,
				Port:           driveRes.Port,
				Path:           driveRes.Path,
				Mode:           mode,
				ViewportMode:   effectiveVPMode,
				Width:          payloadW,
				Height:         payloadH,
				Zoom:           zoom,
				Preset:         preset,
				BookmarkID:     bookmarkID,
				BookmarkName:   bookmarkName,
				ScreenshotPath: driveRes.ScreenshotPath,
			},
		})
	}

	var summary strings.Builder
	if openUI {
		fmt.Fprintf(&summary, "Opened Pod Preview (%s mode) at %s", mode, driveRes.URL)
	} else {
		fmt.Fprintf(&summary, "Updated live Pod Preview session (%s mode) at %s", mode, driveRes.URL)
	}
	if effectiveVPMode == "fixed" {
		if preset != "" {
			fmt.Fprintf(&summary, " [viewport: %s %dx%d, zoom: %s]", preset, payloadW, payloadH, zoom)
		} else {
			fmt.Fprintf(&summary, " [viewport: fixed %dx%d, zoom: %s]", payloadW, payloadH, zoom)
		}
	} else if zoom != "" {
		fmt.Fprintf(&summary, " [viewport: responsive, zoom: %s]", zoom)
	} else {
		summary.WriteString(" [viewport: responsive]")
	}
	summary.WriteString(".")

	if bookmarkID != "" {
		fmt.Fprintf(&summary, "\nBookmark %s: %q -> port %d, path %s (id=%s).", bookmarkAction, bookmarkName, driveRes.Port, driveRes.Path, bookmarkID)
	}
	if driveRes.ScreenshotPath != "" {
		fmt.Fprintf(&summary, "\nSaved screenshot: %s (%dx%d PNG, %d bytes). You can call view_image to visually inspect it or show_file to display it in the user's File Viewer.",
			driveRes.ScreenshotPath, driveRes.ScreenshotWidth, driveRes.ScreenshotHeight, driveRes.ScreenshotBytes)
	}
	if driveRes.EvalResult != "" {
		fmt.Fprintf(&summary, "\neval_result: %s", driveRes.EvalResult)
	}
	if driveRes.EvalError != "" {
		fmt.Fprintf(&summary, "\neval_error: %s", driveRes.EvalError)
	}
	if len(driveRes.ConsoleErrors) > 0 {
		fmt.Fprintf(&summary, "\nconsole_errors (%d):", len(driveRes.ConsoleErrors))
		for _, ce := range driveRes.ConsoleErrors {
			fmt.Fprintf(&summary, "\n- %s", ce)
		}
	}
	return summary.String(), nil
}

func (e *Engine) toolManageProcess(tc toolCtx, args map[string]any) (string, error) {
	action := strArg(args, "action")
	procID := strArg(args, "proc_id")
	tail := intArg(args, "tail_lines", 100)
	out, err := e.deps.Sandbox.ManageProcess(tc.ctx, tc.pod, action, procID, tail)
	if err != nil {
		return "", err
	}
	if action == "kill" {
		e.publishWorkspaceChanged(tc.pod, tc.bot.ID, nil, "manage_process")
	}
	inline, blobID, _ := e.spill(tc.pod.ID, out)
	if blobID != "" {
		return inline + fmt.Sprintf("\n(output spilled to blob /data/blobs/%s/%s)", tc.pod.ID, blobID), nil
	}
	return inline, nil
}

// toolAskQuestions normalizes a single-question or multi-question interview
// request, attaches the resulting InterviewPrompt to the tool context so
// runTurn can suspend the turn, and returns its compact JSON as the result.
func (e *Engine) toolAskQuestions(tc *toolCtx, args map[string]any) (string, error) {
	title := strings.TrimSpace(strArg(args, "title"))
	prompt := model.InterviewPrompt{Title: title}

	if raw := strings.TrimSpace(strArg(args, "questions_json")); raw != "" {
		raw = stripJSONFences(raw)
		qs, err := parseInterviewQuestions(raw)
		if err != nil {
			return "", err
		}
		prompt.Questions = qs
	} else if q := strings.TrimSpace(strArg(args, "question")); q != "" {
		opts := parseOptionsString(strArg(args, "options"))
		prompt.Questions = []model.InterviewQuestion{{
			Question:    q,
			Options:     opts,
			MultiSelect: boolArg(args, "multi_select", false),
			AllowOther:  boolArg(args, "allow_other", true),
		}}
	}

	valid := make([]model.InterviewQuestion, 0, len(prompt.Questions))
	for _, q := range prompt.Questions {
		if strings.TrimSpace(q.Question) == "" {
			continue
		}
		valid = append(valid, q)
	}
	if len(valid) == 0 {
		return "", fmt.Errorf("ask_questions requires a non-empty question or questions_json with at least one question")
	}
	prompt.Questions = valid

	prompt.ID = "iv-" + uuid.NewString()[:8]
	for i := range prompt.Questions {
		if prompt.Questions[i].ID == "" {
			prompt.Questions[i].ID = fmt.Sprintf("q%d", i+1)
		}
	}
	// Record turn origin so SubmitInterviewReply preserves non-human taint and
	// hop/chain/requester on skipped replies or non-human-origin interviews.
	prompt.OriginNonHuman = !tc.wakeSource.HumanStarted
	prompt.OriginHop = tc.hop
	prompt.OriginChainID = tc.chainID
	if tc.requester.botID != "" {
		prompt.OriginRequester = &model.BashApprovalRequester{
			BotID:   tc.requester.botID,
			PodID:   tc.requester.podID,
			ChainID: tc.requester.chainID,
			Hop:     tc.requester.hop,
			TaskID:  tc.requester.taskID,
		}
	}

	tc.interviewOut = &prompt

	b, err := json.Marshal(prompt)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// stripJSONFences removes an optional ```json ... ``` markdown fence.
func stripJSONFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		} else {
			s = strings.TrimSpace(strings.TrimPrefix(s, "```"))
		}
		s = strings.TrimSpace(strings.TrimSuffix(s, "```"))
	}
	return s
}

// parseInterviewQuestions decodes a JSON array of question objects, accepting
// `options` as either []string or a newline/pipe-separated string, and
// defaulting `allow_other` to true when omitted.
func parseInterviewQuestions(raw string) ([]model.InterviewQuestion, error) {
	var items []map[string]any
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("questions_json is not a JSON array: %w", err)
	}
	out := make([]model.InterviewQuestion, 0, len(items))
	for _, m := range items {
		q := model.InterviewQuestion{
			Header:      strArg(m, "header"),
			Question:    strArg(m, "question"),
			MultiSelect: boolArg(m, "multi_select", false),
			AllowOther:  boolArg(m, "allow_other", true),
			Placeholder: strArg(m, "placeholder"),
		}
		opts, err := parseOptionsValue(m["options"])
		if err != nil {
			return nil, err
		}
		q.Options = opts
		out = append(out, q)
	}
	return out, nil
}

// parseOptionsValue accepts options as []any/[]string or a string that is
// newline or pipe separated (or a JSON string array literal).
func parseOptionsValue(v any) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case []any:
		var out []string
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("options array must contain only strings")
			}
			out = append(out, s)
		}
		return trimEmptyOptions(out), nil
	case []string:
		return trimEmptyOptions(append([]string(nil), t...)), nil
	case string:
		return parseOptionsString(t), nil
	default:
		return nil, fmt.Errorf("options must be an array of strings or a string")
	}
}

// parseOptionsString splits a string of options: a JSON []string literal, or
// newline-separated choices, or a single line containing `|` separators.
func parseOptionsString(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(s), &arr); err == nil {
			return trimEmptyOptions(arr)
		}
		// Fall through to plain-text splitting on malformed JSON.
	}
	var parts []string
	switch {
	case strings.Contains(s, "\n"):
		parts = strings.Split(s, "\n")
	case strings.Contains(s, "|"):
		parts = strings.Split(s, "|")
	default:
		parts = []string{s}
	}
	return trimEmptyOptions(parts)
}

func trimEmptyOptions(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (e *Engine) toolWebSearch(tc toolCtx, args map[string]any) (string, error) {
	if e.deps.Searcher == nil {
		return "", fmt.Errorf("web_search is unavailable")
	}
	limit := intArg(args, "limit", 5)
	results, err := e.deps.Searcher.Search(tc.ctx, strArg(args, "query"), strArg(args, "categories"), strArg(args, "time_range"), limit)
	if err != nil {
		return "", err
	}
	if len(results) == 0 {
		return "No results.", nil
	}
	var b strings.Builder
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, r.Title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", r.Snippet)
		}
	}
	return b.String(), nil
}

func (e *Engine) toolWebFetch(tc toolCtx, args map[string]any) (string, error) {
	if e.deps.Fetcher == nil {
		return "", fmt.Errorf("web_fetch is unavailable")
	}
	format := strArg(args, "format")
	if format == "" {
		format = "markdown"
	}
	res, err := e.deps.Fetcher.Fetch(tc.ctx, strArg(args, "url"), format, intArg(args, "max_chars", 0), intArg(args, "offset", 0))
	if err != nil {
		return "", err
	}
	inline, blobID, _ := e.spill(tc.pod.ID, res.Content)
	var b strings.Builder
	if res.Title != "" {
		fmt.Fprintf(&b, "Title: %s\n", res.Title)
	}
	b.WriteString(inline)
	if blobID != "" {
		fmt.Fprintf(&b, "\n(content spilled to blob /data/blobs/%s/%s)", tc.pod.ID, blobID)
	}
	return b.String(), nil
}

func (e *Engine) toolSendBotMessage(tc toolCtx, args map[string]any) (string, error) {
	toBot := strArg(args, "to_bot")
	message := strArg(args, "message")
	if strings.TrimSpace(toBot) == "" || strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("to_bot and message are required")
	}

	targetPod := tc.pod
	crossPod := false

	var targetBot model.Bot
	if strings.Contains(toBot, "/") {
		parts := strings.SplitN(toBot, "/", 2)
		slug, name := parts[0], parts[1]
		if slug == tc.pod.Slug {
			b, err := e.deps.Store.GetBotByPodAndName(tc.ctx, tc.pod.ID, name)
			if err != nil {
				return "", fmt.Errorf("unknown target bot %q", toBot)
			}
			targetBot = b
		} else {
			tp, err := e.deps.Store.GetPodBySlug(tc.ctx, slug)
			if err != nil {
				return "", fmt.Errorf("unknown target pod %q", slug)
			}
			tb, err := e.deps.Store.GetBotByPodAndName(tc.ctx, tp.ID, name)
			if err != nil {
				return "", fmt.Errorf("unknown target bot %q", toBot)
			}
			targetPod = tp
			targetBot = tb
			crossPod = true
		}
	} else {
		if toBot == tc.bot.Name {
			return "", fmt.Errorf("cannot message yourself")
		}
		b, err := e.deps.Store.GetBotByPodAndName(tc.ctx, tc.pod.ID, toBot)
		if err != nil {
			return "", fmt.Errorf("unknown target bot %q", toBot)
		}
		targetBot = b
	}

	if targetBot.Archived {
		return "", fmt.Errorf("bot %q is archived; restore it in Pod Settings -> Bots before messaging it", targetBot.Name)
	}

	privileged := false
	if crossPod {
		allowed, priv := e.crossPodAllowed(tc, targetPod, targetBot)
		if !allowed {
			if tc.userOwned && tc.clearedPeerChain != "" {
				prevTC := tc
				prevTC.chainID = tc.clearedPeerChain
				if e.replyAllowed(prevTC, targetPod, targetBot) {
					return "", fmt.Errorf("cross-pod messaging denied: bot %q in pod %q cannot reply to %q in this turn because a user-owned event entered the turn and cleared the prior peer reply chain (user work takes precedence in mixed turns); finish handling the user's event in this chat rather than replying cross-pod during this turn", tc.bot.Name, tc.pod.Slug, toBot)
				}
			}
			return "", fmt.Errorf("cross-pod messaging denied: bot %q in pod %q cannot message %q", tc.bot.Name, tc.pod.Slug, toBot)
		}
		privileged = priv
	}

	// Incoming task routing: reply_to_task override first, then the chain→task
	// mapping; closed/missing tasks fall back to the parent bot.
	targetBot = e.routeTaskTarget(tc.ctx, targetBot, tc.bot.ID, strArg(args, "reply_to_task"), tc.chainID)
	if targetBot.Archived {
		return "", fmt.Errorf("bot %q is archived; restore it in Pod Settings -> Bots before messaging it", targetBot.Name)
	}

	// A task sends as its parent (from="<parent>") and stamps its own id, and
	// records the chain on every outgoing message so replies route back.
	sender := tc.bot.Name
	senderBotID := tc.bot.ID
	taskID := ""
	if tc.bot.IsTask() {
		sender = e.WorkspaceBotName(tc.ctx, tc.bot)
		if tc.bot.ParentBotID != "" {
			senderBotID = tc.bot.ParentBotID
		}
		taskID = tc.bot.ID
		_ = e.deps.Store.RecordTaskChain(tc.ctx, tc.chainID, tc.bot.ID, tc.pod.ID)
	}

	nextHop := tc.hop + 1
	if nextHop > e.maxHops() {
		if err := e.pauseHop(tc.ctx, targetPod, targetBot, deliverSpec{
			eventType:     model.EventBotMessage,
			content:       message,
			sender:        sender,
			senderBotID:   senderBotID,
			senderPodID:   tc.pod.ID,
			senderPodSlug: tc.pod.Slug,
			authority:     "delegated_user",
			privileged:    privileged,
			hopCount:      nextHop,
			chainID:       tc.chainID,
			task:          taskID,
		}, nextHop); err != nil {
			return "", err
		}
		return fmt.Sprintf("MAX_BOT_HOPS (%d) reached: message to %q paused and awaits operator resume in the UI.", e.maxHops(), toBot), nil
	}

	if _, _, err := e.deliver(tc.ctx, targetPod, targetBot, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       message,
		sender:        sender,
		senderBotID:   senderBotID,
		senderPodID:   tc.pod.ID,
		senderPodSlug: tc.pod.Slug,
		authority:     "delegated_user",
		privileged:    privileged,
		hopCount:      nextHop,
		chainID:       tc.chainID,
		task:          taskID,
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Message sent to %q.", toBot), nil
}

// crossPodAllowed enforces the two-sided privileged cross-pod ACL strictly
// within the same tenant. It returns (allowed, senderIsPrivileged).
func (e *Engine) crossPodAllowed(tc toolCtx, targetPod model.Pod, targetBot model.Bot) (bool, bool) {
	if srcOwner, dstOwner := podOwnerID(tc.pod), podOwnerID(targetPod); srcOwner != "" && dstOwner != "" && srcOwner != dstOwner {
		return false, false
	}
	// (a) Sender pod is privileged-active AND target pod opted in.
	if e.deps.Store.IsPodPrivilegedActive(tc.pod.ID) &&
		targetPod.AllowPrivilegedMessages &&
		(len(targetPod.AllowedPrivilegedPods) == 0 || containsString(targetPod.AllowedPrivilegedPods, tc.pod.Slug)) {
		return true, true
	}
	// (b) Reply path on an authorized chain.
	if e.replyAllowed(tc, targetPod, targetBot) {
		return true, false
	}
	return false, false
}

// replyAllowed reports whether bot (in tc.pod) may reply back to targetBot in
// targetPod on the active chain.
func (e *Engine) replyAllowed(tc toolCtx, targetPod model.Pod, targetBot model.Bot) bool {
	if !e.deps.Store.IsPodPrivilegedActive(targetPod.ID) {
		return false
	}
	if !tc.pod.AllowPrivilegedMessages {
		return false
	}
	msgs, _ := e.deps.Store.ListMessages(tc.ctx, tc.bot.ID, 0, 500)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.ChainID == tc.chainID && m.EventType == model.EventBotMessage &&
			m.SenderPodID == targetPod.ID && m.Sender == targetBot.Name {
			return true
		}
	}
	return false
}

func (e *Engine) toolMemoryUpdate(tc toolCtx, args map[string]any) (string, error) {
	action := strArg(args, "action")
	memPath := "/workspace/bots/" + tc.bot.Name + "/MEMORY.md"
	switch action {
	case "read":
		content, err := e.deps.Sandbox.ReadFile(tc.ctx, tc.pod, memPath, 0, 0)
		if err != nil {
			return "", err
		}
		_ = e.deps.Store.SaveCachedMemory(tc.ctx, tc.bot.ID, content)
		return content, nil
	case "write":
		content := strArg(args, "content")
		if err := e.deps.Sandbox.WriteFile(tc.ctx, tc.pod, memPath, content); err != nil {
			if err = stoppedWrite(err); errors.As(err, new(writeStopped)) {
				e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{memPath}, "memory_update")
			}
			return "", err
		}
		_ = e.deps.Store.SaveCachedMemory(tc.ctx, tc.bot.ID, content)
		e.publishWorkspaceChanged(tc.pod, tc.bot.ID, []string{memPath}, "memory_update")
		return "MEMORY.md updated.", nil
	default:
		return "", fmt.Errorf("unknown action %q", action)
	}
}

func (e *Engine) toolSearchTranscript(tc toolCtx, args map[string]any) (string, error) {
	if blobID := strArg(args, "blob_id"); blobID != "" {
		return e.readBlob(tc.pod.ID, blobID, 0, 0)
	}
	opts := transcriptOptionsFromArgs(args)
	startSeq := int64(intArg(args, "start_seq", 0))
	endSeq := int64(intArg(args, "end_seq", 0))
	limit := intArg(args, "limit", 20)
	if seq := intArg(args, "seq", 0); seq > 0 {
		startSeq, endSeq, limit = int64(seq), int64(seq), 1
		opts.full = true
	}

	var msgs []model.Message
	var err error
	if query := strArg(args, "query"); query != "" {
		msgs, err = e.searchTranscriptWithQuery(tc, query, startSeq, endSeq, limit)
	} else {
		msgs, err = e.deps.Store.SearchBotHistory(tc.ctx, tc.bot.ID, startSeq, endSeq, limit, "")
	}
	if err != nil {
		return "", err
	}
	return formatTranscript(msgs, opts), nil
}

// searchTranscriptWithQuery runs FTS5 first, then falls back to / supplements
// with a case-insensitive substring search so camelCase/compound substrings
// (e.g. "DrQuinn" inside "DrQuinnQuellsQuantumQuirks#3") and FTS5-unfriendly
// special characters are still found.
func (e *Engine) searchTranscriptWithQuery(tc toolCtx, query string, startSeq, endSeq int64, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return nil, nil
	}
	fts, ftsErr := e.deps.Store.SearchMessagesFTS(tc.ctx, tc.bot.ID, query, limit)
	if ftsErr != nil {
		fts = nil
	}
	fts = filterSeqRange(fts, startSeq, endSeq)
	if len(fts) >= limit {
		fts = fts[:limit]
		sort.Slice(fts, func(i, j int) bool { return fts[i].Seq < fts[j].Seq })
		return fts, nil
	}
	hist, histErr := e.deps.Store.SearchBotHistory(tc.ctx, tc.bot.ID, startSeq, endSeq, limit, query)
	if histErr != nil {
		if len(fts) > 0 {
			return fts, nil
		}
		return nil, histErr
	}
	return mergeDedupBySeq(fts, hist, limit), nil
}

// filterSeqRange narrows messages to the inclusive [startSeq, endSeq] range;
// bounds <= 0 are treated as unbounded.
func filterSeqRange(msgs []model.Message, startSeq, endSeq int64) []model.Message {
	if startSeq <= 0 && endSeq <= 0 {
		return msgs
	}
	out := make([]model.Message, 0, len(msgs))
	for _, m := range msgs {
		if startSeq > 0 && m.Seq < startSeq {
			continue
		}
		if endSeq > 0 && m.Seq > endSeq {
			continue
		}
		out = append(out, m)
	}
	return out
}

// mergeDedupBySeq combines two message lists, de-duplicating by Seq and
// returning them in chronological (ascending) order capped at limit.
func mergeDedupBySeq(primary, supplement []model.Message, limit int) []model.Message {
	if limit <= 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(primary)+len(supplement))
	out := make([]model.Message, 0, len(primary)+len(supplement))
	for _, m := range primary {
		if _, ok := seen[m.Seq]; ok {
			continue
		}
		seen[m.Seq] = struct{}{}
		out = append(out, m)
	}
	for _, m := range supplement {
		if _, ok := seen[m.Seq]; ok {
			continue
		}
		seen[m.Seq] = struct{}{}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (e *Engine) toolScheduleWake(tc toolCtx, args map[string]any) (string, error) {
	action := strArg(args, "action")
	switch action {
	case "create":
		prompt := strArg(args, "prompt")
		if strings.TrimSpace(prompt) == "" {
			return "", fmt.Errorf("prompt is required to create a schedule")
		}
		now := time.Now().UTC()
		sc := model.Schedule{BotID: tc.bot.ID, Prompt: prompt, Enabled: true}
		if cronExpr := strArg(args, "cron_expr"); cronExpr != "" {
			sched, err := cron.ParseStandard(cronExpr)
			if err != nil {
				return "", fmt.Errorf("invalid cron_expr (must be 5 fields): %w", err)
			}
			sc.Kind = "cron"
			sc.Spec = cronExpr
			sc.NextRunAt = sched.Next(now)
			if sc.NextRunAt.IsZero() {
				return "", fmt.Errorf("invalid cron_expr: no date ever matches it")
			}
		} else {
			delay := intArg(args, "delay_seconds", 0)
			if delay <= 0 {
				return "", fmt.Errorf("delay_seconds must be > 0 for a one-shot timer")
			}
			sc.Kind = "once"
			sc.Spec = fmt.Sprintf("%d", delay)
			sc.NextRunAt = now.Add(time.Duration(delay) * time.Second)
		}
		created, err := e.deps.Store.CreateSchedule(tc.ctx, sc)
		if err != nil {
			return "", err
		}
		e.publishBot(tc.ctx, tc.bot)
		return fmt.Sprintf("Schedule created: id=%s kind=%s next_run=%s", created.ID, created.Kind, created.NextRunAt.Format(time.RFC3339)), nil
	case "list":
		scs, err := e.deps.Store.ListSchedulesByBot(tc.ctx, tc.bot.ID)
		if err != nil {
			return "", err
		}
		if len(scs) == 0 {
			return "No schedules.", nil
		}
		sort.Slice(scs, func(i, j int) bool { return scs[i].NextRunAt.Before(scs[j].NextRunAt) })
		var b strings.Builder
		for _, s := range scs {
			fmt.Fprintf(&b, "- id=%s kind=%s next_run=%s enabled=%v prompt=%q\n", s.ID, s.Kind, s.NextRunAt.Format(time.RFC3339), s.Enabled, s.Prompt)
		}
		return b.String(), nil
	case "cancel":
		id := strArg(args, "schedule_id")
		if id == "" {
			return "", fmt.Errorf("schedule_id is required to cancel")
		}
		if err := e.deps.Store.CancelSchedule(tc.ctx, id, tc.bot.ID); err != nil {
			return "", err
		}
		e.publishBot(tc.ctx, tc.bot)
		return "Schedule cancelled.", nil
	default:
		return "", fmt.Errorf("unknown action %q", action)
	}
}

// ---- helpers ----------------------------------------------------------------

func (e *Engine) spill(podID, output string) (string, string, error) {
	if e.deps.Blobs == nil {
		return output, "", nil
	}
	return e.deps.Blobs.MaybeSpill(podID, output)
}

func (e *Engine) readBlob(podID, blobID string, start, end int) (string, error) {
	if e.deps.Blobs == nil {
		return "", fmt.Errorf("blob storage is unavailable")
	}
	return e.deps.Blobs.ReadBlob(podID, blobID, start, end)
}

func formatNumberedLines(content string, startLine, endLine int) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	start := startLine
	if start <= 0 {
		start = 1
	}
	end := endLine
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) || start > end {
		return ""
	}
	var sb strings.Builder
	for i := start; i <= end; i++ {
		if i > start {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "%d: %s", i, lines[i-1])
	}
	return sb.String()
}

// ---- transcript formatting -------------------------------------------------

const (
	// transcriptPreviewRunes is the preview window for single-line transcript
	// previews (collapsed newlines). Kept in the 240-300 rune band.
	transcriptPreviewRunes = 260
	// transcriptMaxCharsDefault is the total rune budget for full-mode reads.
	transcriptMaxCharsDefault = 12000
	// transcriptMaxCharsCap is the hard ceiling for the full-mode rune budget.
	transcriptMaxCharsCap = 32000
)

// transcriptOptions controls how a transcript tool result is formatted.
type transcriptOptions struct {
	full     bool
	maxChars int
	query    string
}

// transcriptOptionsFromArgs reads the shared seq/full/max_chars/query
// parameters. A positive seq implies full mode; max_chars is defaulted and
// clamped to the safe ceiling.
func transcriptOptionsFromArgs(args map[string]any) transcriptOptions {
	full := boolArg(args, "full", false)
	if intArg(args, "seq", 0) > 0 {
		full = true
	}
	maxChars := intArg(args, "max_chars", 0)
	if maxChars <= 0 {
		maxChars = transcriptMaxCharsDefault
	}
	if maxChars > transcriptMaxCharsCap {
		maxChars = transcriptMaxCharsCap
	}
	return transcriptOptions{full: full, maxChars: maxChars, query: strArg(args, "query")}
}

// formatTranscript renders messages either as a match-centered single-line
// preview or as full, newline-preserving bodies bounded by maxChars runes.
// All slicing is rune-safe so multi-byte UTF-8 is never split.
func formatTranscript(msgs []model.Message, opts transcriptOptions) string {
	if len(msgs) == 0 {
		return "No messages."
	}
	if opts.full {
		return formatTranscriptFull(msgs, opts.maxChars)
	}
	return formatTranscriptPreview(msgs, opts.query)
}

// formatTranscriptPreview collapses newlines and truncates long messages to a
// match-centered window so the query's matching text is always visible, with an
// explicit truncation footer that tells the model exactly how to read the rest.
func formatTranscriptPreview(msgs []model.Message, query string) string {
	var b strings.Builder
	for _, m := range msgs {
		collapsed := strings.ReplaceAll(m.Content, "\n", " ")
		runes := []rune(collapsed)
		content := collapsed
		footer := ""
		if len(runes) > transcriptPreviewRunes {
			snippet, shown := centerOnMatch(runes, query, transcriptPreviewRunes)
			content = snippet
			footer = fmt.Sprintf(" [truncated: showing %d of %d chars — pass seq=%d or full=true for complete text]", shown, len(runes), m.Seq)
		}
		fmt.Fprintf(&b, "#%d [%s] %s: %s%s\n", m.Seq, m.Role, m.Sender, content, footer)
	}
	return b.String()
}

// formatTranscriptFull renders full, newline-preserving bodies, enforcing a
// single total maxChars rune budget across all returned messages, with a clear
// footer noting what was cut and how to narrow the range or raise the budget.
func formatTranscriptFull(msgs []model.Message, maxChars int) string {
	var b strings.Builder
	budget := maxChars
	truncated := false
	var truncatedNote string
	var skipped []string
	for _, m := range msgs {
		header := fmt.Sprintf("#%d [%s] %s: ", m.Seq, m.Role, m.Sender)
		hr := []rune(header)
		content := m.Content // newlines preserved
		cr := []rune(content)
		cost := len(hr) + len(cr) + 1 // header + content + newline
		if cost <= budget {
			b.WriteString(header)
			b.WriteString(content)
			b.WriteByte('\n')
			budget -= cost
			continue
		}
		truncated = true
		if budget <= 0 {
			skipped = append(skipped, fmt.Sprintf("%d", m.Seq))
			continue
		}
		avail := budget - len(hr) - 1
		if avail < 0 {
			avail = 0
		}
		b.WriteString(header)
		b.WriteString(string(cr[:avail]))
		b.WriteByte('\n')
		truncatedNote = fmt.Sprintf(" seq %d cut to %d of %d runes", m.Seq, avail, len(cr))
		budget = 0
	}
	if truncated {
		b.WriteString("\n[truncated: full body exceeds max_chars=")
		fmt.Fprintf(&b, "%d", maxChars)
		if truncatedNote != "" {
			b.WriteString(" —")
			b.WriteString(truncatedNote)
		}
		if len(skipped) > 0 {
			b.WriteString("; not shown: seq ")
			b.WriteString(strings.Join(skipped, ", "))
		}
		b.WriteString(". Narrow seq/start_seq..end_seq or raise max_chars (up to ")
		fmt.Fprintf(&b, "%d", transcriptMaxCharsCap)
		b.WriteString(") to read the rest.]")
	}
	return b.String()
}

// centerOnMatch returns a window-sized snippet of runes centered on the first
// case-insensitive match of a query token, with leading/trailing "..." as
// appropriate, plus the number of content runes shown.
func centerOnMatch(runes []rune, query string, window int) (string, int) {
	n := len(runes)
	if n <= window {
		return string(runes), n
	}
	start, length := matchSpan(runes, query)
	if start < 0 {
		return string(runes[:window]) + "...", window
	}
	if length > window {
		s, e := start, start+window
		if e > n {
			e = n
		}
		prefix, suffix := "", ""
		if s > 0 {
			prefix = "..."
		}
		if e < n {
			suffix = "..."
		}
		return prefix + string(runes[s:e]) + suffix, e - s
	}
	s := start - (window-length)/2
	if s < 0 {
		s = 0
	}
	e := s + window
	if e > n {
		e = n
		s = e - window
		if s < 0 {
			s = 0
		}
	}
	// Ensure the whole match stays inside the window.
	if start < s {
		s = start
		e = s + window
	}
	if start+length > e {
		e = start + length
		s = e - window
		if s < 0 {
			s = 0
		}
	}
	prefix, suffix := "", ""
	if s > 0 {
		prefix = "..."
	}
	if e < n {
		suffix = "..."
	}
	return prefix + string(runes[s:e]) + suffix, e - s
}

// matchSpan locates the first case-insensitive match of the first matching
// whitespace-separated query token within runes, returning its start index and
// rune length (or -1, 0 when no token matches).
func matchSpan(runes []rune, query string) (int, int) {
	tokens := strings.Fields(query)
	if len(tokens) == 0 {
		return -1, 0
	}
	lower := []rune(strings.ToLower(string(runes)))
	for _, tok := range tokens {
		// Strip surrounding quotes so FTS quoted phrases (e.g. `"foo bar"`)
		// center on their content rather than the quote characters.
		tok = strings.Trim(tok, `"`)
		needle := []rune(strings.ToLower(tok))
		if len(needle) == 0 {
			continue
		}
		if i := indexRunes(lower, needle); i >= 0 {
			return i, len(needle)
		}
	}
	return -1, 0
}

func indexRunes(haystack, needle []rune) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func strArg(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func optionalLineArg(args map[string]any, key string) (int, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, nil
	}
	var n int64
	switch val := v.(type) {
	case int:
		n = int64(val)
	case int64:
		n = val
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val != math.Trunc(val) {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		n = int64(val)
	case json.Number:
		i, err := val.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		n = i
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s must be >= 1 (got %d)", key, n)
	}
	return int(n), nil
}

func intArg(args map[string]any, key string, def int) int {
	if v, ok := args[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return int(i)
			}
		}
	}
	return def
}

func floatArg(args map[string]any, key string, def float64) float64 {
	if v, ok := args[key]; ok {
		switch n := v.(type) {
		case float64:
			return n
		case int:
			return float64(n)
		case json.Number:
			if f, err := n.Float64(); err == nil {
				return f
			}
		}
	}
	return def
}

func boolArg(args map[string]any, key string, def bool) bool {
	if v, ok := args[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}
