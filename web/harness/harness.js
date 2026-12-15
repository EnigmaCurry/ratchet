// Avatar test harness: mounts the real avatarTV from ../avatar.js and feeds it
// the same speech snapshot shape app.js's sampleSpeech() produces, from fake
// sources (synthetic speech, Morse tone, manual sliders) or the microphone.
//
// Every control is mirrored into the query string, so a reload (including the
// dev server's live reload) comes back in the same state.

import { avatarTV, AVATAR_HEADS, getStaticAvatarDataURL } from "../avatar.js";
import { morseTimeline } from "../morse-paddle.js";

const BOT_ID = "harness-bot";
const $ = (id) => document.getElementById(id);

const DEFAULTS = {
  head: "ratchet",
  mode: "open",
  zoom: "1",
  src: "synth",
  text: "Ratchet online. All systems nominal, ready for the next step.",
  level: "0.15",
  bright: "0.5",
  busy: "0",
  gl: "1",
  cfg: "",
  shader: "",
};
const MODES = {
  open: { width: 283, collapsed: false, popped: false },
  mini: { width: 40, collapsed: true, popped: false },
  pop: { width: 196, collapsed: true, popped: true },
};

const query = new URLSearchParams(location.search);
const state = {};
for (const [k, v] of Object.entries(DEFAULTS)) state[k] = query.has(k) ? query.get(k) : v;
if (!MODES[state.mode]) state.mode = "open";
// A shader is too long for the address bar: it is kept in localStorage instead.
const SHADER_KEY = "ratchet.harness.shader";
if (!query.has("shader")) {
  try {
    state.shader = localStorage.getItem(SHADER_KEY) || "";
  } catch {
    /* no storage */
  }
}

function saveState() {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(DEFAULTS)) if (state[k] !== v && k !== "shader") q.set(k, state[k]);
  try {
    localStorage.setItem(SHADER_KEY, state.shader);
  } catch {
    /* no storage */
  }
  const s = q.toString();
  history.replaceState(null, "", s ? "?" + s : location.pathname);
}

// "No WebGL": hide the GL contexts before avatarTV creates any canvas, so the
// Canvas2D fallback renderer (headless / software-GL path) can be checked too.
if (state.gl === "0") {
  const getContext = HTMLCanvasElement.prototype.getContext;
  HTMLCanvasElement.prototype.getContext = function (type, ...rest) {
    if (/webgl/i.test(String(type))) return null;
    return getContext.call(this, type, ...rest);
  };
}

// ---------------------------------------------------------------------------
// Fake speech sources
// ---------------------------------------------------------------------------

const VOWEL_BRIGHT = { a: 0.5, e: 0.72, i: 0.88, o: 0.2, u: 0.1, y: 0.8 };
const HISS = /[sfthkpcxz]/;

// Text -> a syllable-like loudness / brightness envelope: vowels swell,
// consonants dip, whitespace and punctuation pause.
function buildSynth(text) {
  const pts = [];
  let t = 0;
  let word = 0;
  let inWord = false;
  for (const ch of text.toLowerCase()) {
    let dur = 320, rms = 0, bright = 0.5;
    if (ch in VOWEL_BRIGHT) {
      dur = 120; rms = 0.17; bright = VOWEL_BRIGHT[ch];
    } else if (/[a-z0-9]/.test(ch)) {
      dur = 65; rms = HISS.test(ch) ? 0.03 : 0.07; bright = HISS.test(ch) ? 0.85 : 0.45;
    } else if (/\s/.test(ch)) {
      dur = 90;
    }
    const spoken = rms > 0;
    if (spoken && !inWord) word++;
    if (/\s/.test(ch)) inWord = false;
    else if (spoken) inWord = true;
    pts.push({ t: t + dur / 2, rms, bright, word });
    t += dur;
  }
  return { pts, total: t + 700 };
}

function sampleSynth(synth, ms) {
  const pts = synth.pts;
  if (!pts.length) return { rms: 0, bright: 0.5, word: 0 };
  let i = 0;
  while (i < pts.length - 1 && pts[i + 1].t <= ms) i++;
  const a = pts[i];
  const b = pts[Math.min(i + 1, pts.length - 1)];
  const f = b.t > a.t ? Math.min(1, Math.max(0, (ms - a.t) / (b.t - a.t))) : 0;
  const tail = ms > pts[pts.length - 1].t + 120 ? 0 : 1;
  return {
    rms: tail * (a.rms + (b.rms - a.rms) * f) * (0.85 + 0.15 * Math.sin(ms * 0.045)),
    bright: a.bright + (b.bright - a.bright) * f,
    word: a.word,
  };
}

let mic = null;
async function startMic() {
  const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
  const ctx = new AudioContext();
  const an = ctx.createAnalyser();
  an.fftSize = 1024;
  ctx.createMediaStreamSource(stream).connect(an);
  mic = { stream, ctx, an, time: new Uint8Array(an.fftSize), freq: new Uint8Array(an.frequencyBinCount) };
}
function stopMic() {
  if (!mic) return;
  for (const track of mic.stream.getTracks()) track.stop();
  mic.ctx.close();
  mic = null;
}
// Same RMS and 200-750 Hz / 1200-3400 Hz band sums as app.js's sampleSpeech().
function sampleMic() {
  const { an, time, freq, ctx } = mic;
  an.getByteTimeDomainData(time);
  an.getByteFrequencyData(freq);
  let sum = 0;
  for (let i = 0; i < time.length; i++) {
    const v = (time[i] - 128) / 128;
    sum += v * v;
  }
  const binW = ctx.sampleRate / an.fftSize;
  let low = 0, high = 0;
  for (let i = Math.floor(200 / binW); i <= Math.ceil(750 / binW) && i < freq.length; i++) low += freq[i];
  for (let i = Math.floor(1200 / binW); i <= Math.ceil(3400 / binW) && i < freq.length; i++) high += freq[i];
  return { rms: Math.sqrt(sum / time.length), low, high };
}

let utterance = { src: "", text: "", start: 0, seq: 0, synth: null, morse: null, words: [] };
let lastSample = null;

function sampleSpeech() {
  const src = state.src;
  if (src === "none" || (src === "mic" && !mic)) {
    lastSample = null;
    return null;
  }
  const now = performance.now();
  if (utterance.src !== src || utterance.text !== state.text) {
    utterance = {
      src,
      text: state.text,
      start: now,
      seq: utterance.seq + 1,
      synth: src === "synth" ? buildSynth(state.text) : null,
      morse: src === "morse" ? morseTimeline(state.text) : null,
      words: state.text.split(/\s+/).filter(Boolean),
    };
  }
  const u = utterance;
  let ms = now - u.start;
  const total = u.synth ? u.synth.total : u.morse ? u.morse.total : 0;
  if (total && ms >= total) {
    // Loop: each pass is a fresh utterance, as when a bot speaks again.
    u.start = now;
    u.seq++;
    ms = 0;
  }
  const sp = {
    speaking: true,
    hasActiveAudio: true,
    analyserDead: false,
    rms: 0,
    lowBand: 0,
    highBand: 0,
    botId: BOT_ID,
    botName: "Harness",
    kind: "direct",
    headId: state.head,
    text: u.text,
    queueDepth: 0,
    utteranceKey: u.seq + "\0" + u.text,
    words: u.words,
    wordCount: u.words.length,
    totalWords: u.words.length,
  };
  const setBright = (b) => {
    sp.lowBand = 100 * (1 - b);
    sp.highBand = 100 * b;
  };
  if (src === "synth") {
    const s = sampleSynth(u.synth, ms);
    sp.rms = s.rms;
    setBright(s.bright);
    sp.wordCount = s.word;
  } else if (src === "morse") {
    sp.rms = u.morse.els.some((el) => ms >= el.t0 && ms < el.t1) ? 0.25 : 0;
    setBright(0.5);
  } else if (src === "dead") {
    sp.analyserDead = true;
  } else if (src === "manual") {
    sp.rms = Number(state.level) || 0;
    setBright(Number(state.bright) || 0);
  } else if (src === "mic") {
    const m = sampleMic();
    sp.rms = m.rms;
    sp.lowBand = m.low;
    sp.highBand = m.high;
  }
  lastSample = sp;
  return sp;
}

// ---------------------------------------------------------------------------
// Controls
// ---------------------------------------------------------------------------

function setMsg(text, isErr = false) {
  $("msg").textContent = text;
  $("msg").classList.toggle("err", isErr);
}

// The avatar_config string exactly as a bot row would carry it ("" = default).
// A shader typed into its own box is added as the config's `shader`, the way
// configure_avatar's shader_source stores it.
function currentConfig() {
  const raw = state.cfg.trim();
  let cfg = null;
  if (raw) {
    try {
      cfg = JSON.parse(raw);
    } catch (err) {
      setMsg("avatar_config is not valid JSON: " + err.message, true);
    }
  }
  if (!state.shader.trim()) return cfg ? raw : "";
  return JSON.stringify(Object.assign({}, cfg && typeof cfg === "object" ? cfg : {}, { shader: state.shader, shaderId: "harness" }));
}

function buildThumbs() {
  const row = (h) => `
    <div class="thumb">
      <div class="bot-avatar-badge">
        <canvas class="bot-row-avatar ${h.id === "cyber" ? "is-pixelated" : ""}" width="${h.id === "cyber" ? 80 : 96}" height="${h.id === "cyber" ? 80 : 96}" data-head-id="${h.id}"></canvas>
      </div>
      <span>${h.id}</span>
    </div>`;
  $("thumbs-small").innerHTML = AVATAR_HEADS.map(row).join("");
  $("thumbs-big").innerHTML = AVATAR_HEADS.map(row).join("");
  $("statics").innerHTML = AVATAR_HEADS.map(
    (h) => `
    <div class="thumb">
      <img class="bot-msg-avatar ${h.id === "cyber" ? "is-pixelated" : ""}" data-head-id="${h.id}" alt="${h.id}" />
      <span>${h.id}</span>
    </div>`
  ).join("");
}

function refreshStatics() {
  const cfg = currentConfig();
  for (const img of document.querySelectorAll("#statics img")) {
    const url = getStaticAvatarDataURL(img.dataset.headId, cfg || null);
    if (url && img.getAttribute("src") !== url) img.setAttribute("src", url);
  }
}

function apply() {
  setMsg("");
  const mode = MODES[state.mode];
  const cfg = currentConfig();
  const speaking = state.src !== "none" && (state.src !== "mic" || !!mic);

  document.body.classList.toggle("sidebar-collapsed", mode.collapsed);
  document.body.classList.toggle("avatar-tv-speaking-pop", mode.popped);
  $("avatar-tv-dock").style.setProperty("--harness-tv-w", mode.width + "px");
  $("tv-zoom").style.zoom = state.zoom;
  for (const el of document.querySelectorAll(".src-only")) el.classList.toggle("on", el.dataset.src === state.src);

  // The selected head's 96px thumbnail is "the speaking bot" and gets the live
  // mouth (avatarTV animates one canvas per bot id; the rest stay calm).
  for (const cv of document.querySelectorAll("canvas.bot-row-avatar")) {
    const live = cv.dataset.headId === state.head && !!cv.closest("#thumbs-big");
    cv.dataset.botId = live ? BOT_ID : "thumb-" + cv.dataset.headId;
    cv.dataset.avatarConfig = cfg;
  }

  avatarTV.syncMeta({
    speaking,
    collapsed: mode.collapsed,
    popped: mode.popped,
    label: "Harness",
    channelNum: 1,
    queueDepth: 0,
    jumpable: false,
    botId: BOT_ID,
    headId: state.head,
    avatarConfig: cfg,
    botBusy: state.busy === "1",
    captionText: speaking ? state.text : "",
    captionLive: speaking,
    captionBotId: BOT_ID,
    isPreview: false,
  });
  refreshStatics();
  saveState();
}

function bind(id, key, event = "input") {
  const el = $(id);
  if (el.type === "checkbox") el.checked = state[key] === "1";
  else el.value = state[key];
  el.addEventListener(event, () => {
    state[key] = el.type === "checkbox" ? (el.checked ? "1" : "0") : el.value;
    apply();
  });
}

$("head").innerHTML = AVATAR_HEADS.map((h) => `<option value="${h.id}">${h.label}</option>`).join("");
if (!AVATAR_HEADS.some((h) => h.id === state.head)) state.head = DEFAULTS.head;
buildThumbs();

for (const key of ["head", "mode", "zoom", "text", "level", "bright", "busy", "cfg", "shader"]) bind(key, key);

$("src").value = state.src;
$("src").addEventListener("input", async () => {
  state.src = $("src").value;
  if (state.src === "mic") {
    try {
      await startMic();
    } catch (err) {
      setMsg("Microphone unavailable: " + err.message, true);
    }
  } else {
    stopMic();
  }
  apply();
});
// The microphone needs a user gesture, so a reload falls back to silence.
if (state.src === "mic") state.src = $("src").value = "none";

$("nogl").checked = state.gl === "0";
$("nogl").addEventListener("input", () => {
  state.gl = $("nogl").checked ? "0" : "1";
  saveState();
  location.reload();
});

// Bots' own shaders are off unless the server allows them; here they are on.
// Under the box: where the shader stands, and what would be reported to the bot.
avatarTV.setShadersAllowed(true);
setInterval(() => {
  const info = state.shader.trim() ? avatarTV.shaderInfo(currentConfig()) : null;
  $("shader-status").textContent = !info
    ? ""
    : info.state === "ok"
      ? `Running at ${info.resolution} by ${info.resolution} pixels, about ${info.frameMs} ms a frame.`
      : info.state === "failed"
        ? `Switched off (${info.stage}): ${info.message}`
        : state.head === "shader" ? "Being tried…" : "Choose the shader head to run it.";
  $("shader-status").classList.toggle("err", !!info && info.state === "failed");
}, 400);

avatarTV.mount($("avatar-tv-dock"));
avatarTV.setSampleSpeech(sampleSpeech);
avatarTV.setSidebarCollapsedCb(() => {
  const mode = MODES[state.mode];
  return mode.collapsed && !mode.popped;
});
apply();

setInterval(refreshStatics, 1000); // the cyber head finishes baking asynchronously
setInterval(() => {
  const f = (v) => (Number(v) || 0).toFixed(2);
  const sp = lastSample;
  const tr = avatarTV.getTrackingState();
  const bright = sp ? sp.highBand / (sp.lowBand + sp.highBand + 1e-4) : 0;
  $("readout").textContent = [
    `head    ${state.head}   renderer ${state.gl === "0" ? "canvas2d fallback" : "webgl"}`,
    sp
      ? `speech  rms ${(sp.rms || 0).toFixed(3)}  bright ${f(bright)}  word ${sp.wordCount}/${sp.totalWords}${sp.analyserDead ? "  (analyser dead)" : ""}`
      : "speech  silent",
    `pose    yaw ${f(tr.yaw)}  pitch ${f(tr.pitch)}  gaze ${f(tr.gazeX)}, ${f(tr.gazeY)}${tr.hovering ? "  (pointer)" : ""}`,
  ].join("\n");
}, 150);

// Live reload from web/harness/serve.mjs (absent on any other static server).
try {
  new EventSource("/__reload").onmessage = () => location.reload();
} catch {
  /* no live reload */
}
