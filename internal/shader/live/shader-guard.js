// ---------------------------------------------------------------------------
// The hang guard for shaders a bot wrote, shared by the avatar's shader head
// (web/shader-head.js) and the live Shader view a Pod serves
// (internal/shader/live/, which gets a copy of this file from web/build.mjs;
// a Go test keeps the copy identical).
//
// A fragment shader cannot read the page, its storage or the network, so what
// it can do is cost: freeze the graphics card, and with it the tab. The guard
// is three parts, none of which touches WebGL itself:
//
//   * The trial (probeSmall, probeLevel): draw it tiny first, then at growing
//     sizes, each step timed; it gets the largest size it can draw within the
//     budget, and is switched off if even the smallest is far too slow.
//   * The watch (newWatch, watchFrame): every frame after that is timed. One
//     that slows down is given fewer pixels, and at the smallest size it is
//     switched off.
//   * The notes (createGuardNotes): while one is being tried or shown, that is
//     noted in localStorage. A page that froze or crashed leaves the note
//     behind, and the next page to load will not run that shader again.
// ---------------------------------------------------------------------------

export const BUDGET_MS = 7; // what a frame may take to draw
export const PROBE_FAIL_MS = 30; // a 16 or 64 pixel probe slower than this ends the trial
export const COMPILE_MS = 5000; // how long compiling may take
export const SMALL = Object.freeze([16, 64]); // probe sizes (square) that are never shown
export const STRIKES = 3; // slow frames in a row, more or less, before it is given fewer pixels
export const GUARD_STALE_MS = 10000; // a "running" note older than this was left by a page that died
export const GUARD_KEEP_MS = 7 * 24 * 3600 * 1000;

// A short name for a source, for the notes.
export function hashOf(s) {
  s = String(s);
  let a = 0xdeadbeef, b = 0x41c6ce57;
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    a = Math.imul(a ^ c, 2654435761);
    b = Math.imul(b ^ c, 1597334677);
  }
  a = Math.imul(a ^ (a >>> 16), 2246822507) ^ Math.imul(b ^ (b >>> 13), 3266489909);
  b = Math.imul(b ^ (b >>> 16), 2246822507) ^ Math.imul(a ^ (a >>> 13), 3266489909);
  return (b >>> 0).toString(16).padStart(8, "0") + (a >>> 0).toString(16).padStart(8, "0");
}

// ---------------------------------------------------------------------------
// The trial
// ---------------------------------------------------------------------------

// A probe at SMALL size `size` took `ms`: "" to go on, or why it ends the trial.
export function probeSmall(size, ms) {
  return ms > PROBE_FAIL_MS ? `too slow: ${ms.toFixed(0)} ms to draw ${size} by ${size} pixels` : "";
}

// A probe at level `level` of `pixels` (the pixel count of each size it may be
// shown at, ascending), the largest wanted being level `top`, took `ms` (the
// lower of two draws). `haveBest` is whether a smaller level already passed.
// Returns { keep, next, fail }: keep this level as the best so far, go on to
// the next level up, or end the trial with the message `fail`.
// opts: { budget (ms, default BUDGET_MS), describe(level) (words for a size,
// e.g. "at 128 by 128 pixels") }.
export function probeLevel(level, top, ms, haveBest, pixels, opts = {}) {
  const budget = opts.budget || BUDGET_MS;
  if (ms <= budget + 1) {
    // Not the next size up if that would plainly be too slow.
    const next = level < top && ms * (pixels[level + 1] / pixels[level]) <= 3 * budget;
    return { keep: true, next, fail: "" };
  }
  if (!haveBest) {
    // Even the smallest size is over: a little is let pass, more is not.
    if (ms > 2 * budget) return { keep: false, next: false, fail: `too slow: ${ms.toFixed(0)} ms a frame${sizeWords(opts, level)}, and the limit is ${2 * budget}` };
    return { keep: true, next: false, fail: "" };
  }
  return { keep: false, next: false, fail: "" };
}

function sizeWords(opts, level) {
  const d = opts && typeof opts.describe === "function" ? String(opts.describe(level) || "") : "";
  return d ? " " + d : "";
}

// ---------------------------------------------------------------------------
// The watch
// ---------------------------------------------------------------------------

// A shader being shown at level `level` (of the `pixels` given to watchFrame),
// whose frames took about `ms`.
export function newWatch(level, ms) {
  return { level, ms: Number(ms) || 0, strikes: 0, good: 0, frames: 0 };
}

// A frame it has just drawn took `ms`. A few very slow frames count against it,
// and so does being a little over for a second or so: either way it is given
// fewer pixels. Returns "" while it may go on at w.level (which may now be
// lower), or why it is switched off. opts as for probeLevel.
export function watchFrame(w, ms, pixels, opts = {}) {
  const budget = opts.budget || BUDGET_MS;
  w.ms += (ms - w.ms) * 0.1;
  w.frames++;
  if (ms > 3 * budget) {
    w.strikes += ms > 400 ? STRIKES : 1;
    w.good = 0;
  } else if (++w.good >= 60) {
    w.good = 0;
    if (w.strikes > 0) w.strikes--;
  }
  if (w.strikes >= STRIKES) return lowerLevel(w, ms, pixels, opts);
  // (the smallest size has the slack its trial gave it)
  if (w.frames > 30 && w.ms > (w.level === 0 ? 2 : 1.5) * budget) return lowerLevel(w, w.ms, pixels, opts);
  return "";
}

// Give it the largest smaller level at which a frame that took `ms` would have
// been quick enough, going by its pixels. If even the smallest would not be,
// it is switched off.
export function lowerLevel(w, ms, pixels, opts = {}) {
  const budget = opts.budget || BUDGET_MS;
  const was = w.level;
  w.strikes = w.good = w.frames = 0;
  for (let at = was - 1; at >= 0; at--) {
    const guess = ms * (pixels[at] / pixels[was]);
    if (guess <= (at ? 1 : 2) * budget) {
      w.level = at;
      w.ms = guess;
      return "";
    }
  }
  return `it became too slow while running: ${ms.toFixed(0)} ms for a frame${sizeWords(opts, was)}`;
}

// ---------------------------------------------------------------------------
// The notes, in localStorage (or any object with getItem/setItem/removeItem)
// ---------------------------------------------------------------------------

// Notes kept under `key` in `storage`, by source hash: { s: "running" | "blocked", at }.
// `now` is the clock (Date.now by default).
export function createGuardNotes(key, storage, now = () => Date.now()) {
  const running = new Set(); // the shaders this page has a "running" note for
  let swept = false;
  const read = () => {
    try {
      const g = JSON.parse((storage && storage.getItem(key)) || "{}");
      return g && typeof g === "object" ? g : {};
    } catch {
      return {};
    }
  };
  const write = (g) => {
    try {
      if (storage) storage.setItem(key, JSON.stringify(g));
    } catch {
      /* no storage: the guard is off */
    }
  };
  const notes = {
    running,
    // Once a page: a "running" note that nothing has renewed was left by a
    // page that froze or crashed, and becomes "blocked".
    sweep() {
      if (swept) return;
      swept = true;
      const g = read(), t = now();
      let changed = false;
      for (const k of Object.keys(g)) {
        const n = g[k] || {};
        if (n.s === "running" && t - (n.at || 0) > GUARD_STALE_MS) {
          g[k] = { s: "blocked", at: t };
          changed = true;
        } else if (t - (n.at || 0) > GUARD_KEEP_MS) {
          delete g[k];
          changed = true;
        }
      }
      if (changed) write(g);
    },
    blocked(k) {
      notes.sweep();
      const n = read()[k];
      return !!n && n.s === "blocked";
    },
    // Renew this page's notes (every two seconds or so while any runs).
    beat() {
      if (!running.size) return;
      const g = read(), t = now();
      for (const k of running) if (!g[k] || g[k].s !== "blocked") g[k] = { s: "running", at: t };
      write(g);
    },
    begin(k) {
      if (running.has(k)) return;
      running.add(k);
      notes.beat();
    },
    end(k) {
      if (!running.delete(k)) return;
      const g = read();
      if (g[k] && g[k].s === "running") {
        delete g[k];
        write(g);
      }
    },
    endAll() {
      for (const k of Array.from(running)) notes.end(k);
    },
    block(k) {
      running.delete(k);
      const g = read();
      g[k] = { s: "blocked", at: now() };
      write(g);
    },
    // Forget which shaders froze the page, so that they are tried again.
    reset() {
      try {
        if (storage) storage.removeItem(key);
      } catch {
        /* no storage */
      }
    },
  };
  return notes;
}
