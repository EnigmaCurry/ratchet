// Loaded first in the stage page and in every actor frame. It takes the clock
// away from the browser so a video frame depends only on its number:
//
//   - performance.now(), Date.now() and requestAnimationFrame follow a virtual
//     clock that only the stage's __vt.step(ms) moves;
//   - Math.random() is seeded (per frame name, so the avatars differ);
//   - CSS animations and transitions are paused and moved by the same clock.
//
// The stage page sets window.__stage before loading this; an actor frame uses
// its parent's clock. (window.top is not used: the stage may itself be framed,
// by the studio or by a page of another origin.)
(() => {
  const top = window.__stage ? window : window.parent;
  window.__realRAF = window.requestAnimationFrame.bind(window);
  if (top === window) {
    top.__vt = {
      now: 0,
      ticks: [],
      // resting: windows whose animation frames are held back this step. A
      // character who is off screen is not drawn; its callbacks wait.
      step(ms, resting) {
        this.now = ms;
        for (const tick of this.ticks) if (!resting?.has(tick.win)) tick();
      },
    };
  }
  const vt = top.__vt;

  performance.now = () => vt.now;
  Date.now = () => 1767225600000 + Math.round(vt.now);

  let nextId = 0;
  let queue = new Map();
  window.requestAnimationFrame = (cb) => {
    queue.set(++nextId, cb);
    return nextId;
  };
  window.cancelAnimationFrame = (id) => queue.delete(id);

  // mulberry32, seeded from the stage's seed (window.__seed, or ?seed=) and
  // this frame's name.
  let seed = Number(top.__seed ?? new URLSearchParams(top.location.search).get("seed")) || 1;
  for (const ch of window.name || "stage") seed = (Math.imul(seed, 31) + ch.charCodeAt(0)) | 0;
  Math.random = () => {
    seed = (seed + 0x6d2b79f5) | 0;
    let x = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    x = (x + Math.imul(x ^ (x >>> 7), 61 | x)) ^ x;
    return ((x ^ (x >>> 14)) >>> 0) / 4294967296;
  };

  const born = new WeakMap(); // animation -> virtual time it was first seen
  const tick = () => {
    const run = queue;
    queue = new Map();
    for (const cb of run.values()) cb(vt.now);
    for (const anim of document.getAnimations()) {
      if (!born.has(anim)) {
        born.set(anim, vt.now);
        anim.pause();
      }
      anim.currentTime = vt.now - born.get(anim);
    }
  };
  tick.win = window;
  vt.ticks.push(tick);
})();
