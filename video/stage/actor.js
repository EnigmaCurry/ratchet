// One character: the real avatarTV from web/avatar.js in its own frame (the
// module keeps one TV per page, so each character gets a page). The stage
// tells it, frame by frame, whether it is speaking and how loud.

import { avatarTV } from "/avatar.js";

// Who this is: set by the stage in the page it writes into the frame.
// mode: "tv" is the whole set; "head" is the figure alone, for the gallery.
const { id = "actor", name = id, head = "ratchet", config = "", mode = "tv" } = window.__actor || {};
// The avatars size their pictures by the screen's pixel density. A head is
// shown larger than it is drawn, so ask for the sharpest there is.
if (mode === "head") Object.defineProperty(window, "devicePixelRatio", { get: () => 3 });

let state = null; // { rms, low, high, text, key } while speaking

if (mode === "head") avatarTV.setForm("seated");
avatarTV.mount(document.getElementById("avatar-tv-dock"));
avatarTV.setFrameThrottle(false); // the stage steps the clock: draw every frame
avatarTV.setShadersAllowed(true);
avatarTV.setSidebarCollapsedCb(() => false);
avatarTV.setSampleSpeech(() => {
  if (!state) return null;
  const words = state.text.split(/\s+/).filter(Boolean);
  return {
    speaking: true,
    hasActiveAudio: true,
    analyserDead: false,
    rms: state.rms,
    lowBand: state.low,
    highBand: state.high,
    botId: id,
    botName: name,
    kind: "direct",
    headId: head,
    text: state.text,
    queueDepth: 0,
    utteranceKey: state.key + "\0" + state.text,
    words,
    wordCount: state.spoken,
    totalWords: words.length,
  };
});

function sync() {
  avatarTV.syncMeta({
    speaking: !!state,
    collapsed: false,
    popped: false,
    label: name,
    channelNum: 1,
    queueDepth: 0,
    jumpable: false,
    botId: id,
    headId: head,
    avatarConfig: config,
    botBusy: false,
    captionText: "",
    captionLive: false,
    captionBotId: id,
    isPreview: false,
  });
}
sync();

// The gallery shows each of the cast with nothing round them. The avatars
// draw themselves on a backdrop, in a picture with no transparency, so each
// frame the wanted part of that picture is copied out and the backdrop is
// removed: everything backdrop-coloured that can be reached from the top and
// sides without crossing the figure. Colours inside the figure are never
// touched. Only the head and neck are kept: stage/bodies.js draws the body.
// Cyber and ratchet draw no more than that when seated (avatarTV.setForm).
//
// crop: the part of the picture that is kept (left, top, right, bottom, as
// fractions). backdrop(r, g, b): is this a colour of the backdrop?
// glow: light spilling from bright lines fades out instead of ending sharply.
// neck: [below, left, right], fractions of the whole picture. Below that
// height only what lies between left and right is kept: the neck, without the
// shoulders the avatar draws beside it; a fourth number widens that at the
// top, narrowing to nothing at the bottom, so the neck goes into a collar
// narrower than itself however the head is turned. fade: this much of the bottom of the
// crop fades away, so that the neck does not end in a line inside its collar.
const CUTS = {
  cyber: { crop: [0.1, 0.0, 0.9, 1], pixels: true, backdrop: (r, g, b) => r < 70 && g < 150 && !(r > 34 && b > 90 && r > g * 0.9) },
  goldeneye: { crop: [0.2, 0.02, 0.8, 0.75], neck: [0.715, 0.385, 0.595, 0.05], soft: true, fade: 0.05, backdrop: (r, g, b) => r < 60 && b >= r && g >= r * 0.85 && r + g + b < 260 },
  ratchet: { crop: [0, 0, 1, 1], glow: 120, backdrop: (r, g, b) => Math.max(r, g, b) < 120 },
};

function cutOutHead() {
  const cut = CUTS[head];
  if (!cut) throw new Error(`head '${head}' cannot be cut out for the gallery`);
  document.documentElement.classList.add("head");
  const out = document.getElementById("cut");
  out.classList.toggle("pixels", !!cut.pixels);
  // The frame is the avatar's whole picture; the cut-out lies where it was in it.
  Object.assign(out.style, { left: cut.crop[0] * 100 + "%", top: cut.crop[1] * 100 + "%", width: (cut.crop[2] - cut.crop[0]) * 100 + "%", height: (cut.crop[3] - cut.crop[1]) * 100 + "%" });
  const octx = out.getContext("2d");
  const scratch = document.createElement("canvas");
  const sctx = scratch.getContext("2d", { willReadFrequently: true });
  let mark = new Uint8Array(0);
  let stack = new Int32Array(0);
  const draw = () => {
    requestAnimationFrame(draw);
    const src = document.querySelector("#avatar-tv canvas");
    if (!src || !src.width) return;
    const x0 = Math.round(cut.crop[0] * src.width);
    const y0 = Math.round(cut.crop[1] * src.height);
    const w = Math.round(cut.crop[2] * src.width) - x0;
    const h = Math.round(cut.crop[3] * src.height) - y0;
    if (scratch.width !== w || scratch.height !== h) {
      scratch.width = out.width = w;
      scratch.height = out.height = h;
      mark = new Uint8Array(w * h);
      stack = new Int32Array(w * h);
    }
    sctx.drawImage(src, x0, y0, w, h, 0, 0, w, h);
    const img = sctx.getImageData(0, 0, w, h);
    const d = img.data;
    const n = w * h;
    // A picture that was not drawn this frame reads as nothing: keep the last one.
    if (!d[(n >> 1) * 4 + 3] && !d[3]) return;
    mark.fill(0);
    let top = 0;
    const push = (p) => {
      if (!mark[p] && cut.backdrop(d[p * 4], d[p * 4 + 1], d[p * 4 + 2])) {
        mark[p] = 1;
        stack[top++] = p;
      }
    };
    // Not from the bottom: a body stands on it, and its dark parts would go.
    for (let x = 0; x < w; x++) push(x);
    for (let y = 0; y < h; y++) push(y * w), push(y * w + w - 1);
    while (top) {
      const p = stack[--top];
      const x = p % w;
      if (x > 0) push(p - 1);
      if (x < w - 1) push(p + 1);
      if (p >= w) push(p - w);
      if (p < n - w) push(p + w);
    }
    for (let p = 0; p < n; p++) {
      if (mark[p]) d[p * 4 + 3] = cut.glow ? Math.min(255, (Math.max(d[p * 4], d[p * 4 + 1], d[p * 4 + 2]) * 255) / cut.glow) : 0;
      else if (cut.soft && ((p % w > 0 && mark[p - 1]) || (p % w < w - 1 && mark[p + 1]) || (p >= w && mark[p - w]) || (p < n - w && mark[p + w]))) d[p * 4 + 3] = 150;
    }
    if (cut.neck) {
      const [below, left, right, wider = 0] = cut.neck;
      const from = Math.max(0, Math.round(below * src.height) - y0);
      for (let y = from; y < h; y++) {
        const more = wider * (1 - (y - from) / Math.max(1, h - 1 - from));
        const xl = Math.round((left - more) * src.width) - x0;
        const xr = Math.round((right + more) * src.width) - x0;
        for (let x = 0; x < w; x++) if (x < xl || x >= xr) d[(y * w + x) * 4 + 3] = 0;
      }
    }
    for (let y = Math.floor(h * (1 - (cut.fade || 0))); y < h; y++) {
      const keep = (h - 1 - y) / (h * cut.fade);
      for (let p = y * w; p < y * w + w; p++) d[p * 4 + 3] *= keep;
    }
    octx.putImageData(img, 0, 0);
  };
  // Asked for after the set's own drawing was, so it runs after it each frame.
  requestAnimationFrame(draw);
}
if (mode === "head") cutOutHead();

const tv = document.getElementById("avatar-tv");

window.actor = {
  // next: null while silent, or { rms, low, high, text, key, spoken }.
  set(next) {
    const changed = !!next !== !!state;
    state = next;
    if (changed) sync();
  },
  // Turn the head and eyes: x from -1 (its left of picture) to 1, y from -1
  // (down) to 1. The avatars follow a pointer over their set; this is one.
  look(x, y) {
    const r = tv.getBoundingClientRect();
    tv.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", clientX: r.left + ((x + 1) / 2) * r.width, clientY: r.top + ((1 - y) / 2) * r.height }));
  },
};
