// The stage: draws any frame of a timeline. window.stage.frame(i) sets every
// character's speech state, the shot and the captions for frame i, then moves
// the virtual clock, which makes each avatar draw.

const tl = await (await fetch("/timeline.json")).json();
const $ = (id) => document.getElementById(id);
const byId = new Map();
const isGallery = tl.scene === "gallery";
// ?film=1: the renderer is photographing this page frame by frame.
const film = new URLSearchParams(location.search).has("film");

$("title").textContent = tl.title || "";
if (isGallery) document.body.className = "gallery";

// Each actor's page is put in its frame as srcdoc, not loaded by address. A
// page shown through a proxy such as Ratchet's Pod Preview may be framed only
// by the proxy's own site, which rules out a frame within a frame; a srcdoc
// frame is not a page load, so that rule does not apply to it.
const actorPage = await (await fetch("/stage/actor.html")).text();
for (const c of tl.cast) {
  const frame = document.createElement("iframe");
  frame.className = "actor";
  frame.name = c.id;
  const actor = JSON.stringify({ id: c.id, name: c.name, head: c.head, config: c.config || "", mode: isGallery ? "head" : "tv" }).replace(/</g, "\\u003c");
  frame.srcdoc = actorPage.replace("<head>", `<head><script>window.__actor = ${actor};</script>`);
  document.body.appendChild(frame);
  byId.set(c.id, { ...c, frame });
}
await Promise.all(
  [...byId.values()].map(
    (c) =>
      new Promise((resolve, reject) => {
        const poll = setInterval(() => {
          if (c.frame.contentWindow?.actor) {
            clearInterval(poll);
            resolve();
          }
        }, 20);
        setTimeout(() => reject(new Error(`actor ${c.id} did not load`)), 15000);
      })
  )
);

const gallery = isGallery ? await (await import("/stage/gallery.js")).build(tl, byId, { film }) : null;

let shotKey = "";
let pageKey = "";
let wordEls = [];

function applyShot(shot) {
  if (gallery) return; // everybody is always in their seat
  const key = shot.mode + "|" + shot.focus + "|" + splitPair(shot).join(",");
  if (key === shotKey) return;
  shotKey = key;
  document.body.className = shot.mode;
  const pair = splitPair(shot);
  for (const c of byId.values()) {
    const slot = pair.indexOf(c.id);
    c.frame.className = "actor" + (slot >= 0 ? " on slot" + slot : "");
  }
}

// Who is in a shot: the timeline says (lib/timeline.mjs). It depends only on
// the timeline, so any frame can be drawn without the ones before it.
function splitPair(shot) {
  return shot.show || [shot.focus];
}

function at(list, t, key = "start") {
  let found = null;
  for (const item of list) {
    if (item[key] <= t) found = item;
    else break;
  }
  return found;
}

function drawCaption(t, active) {
  const speakerNow = active.length > 0;
  // A page stays up until the next one starts, or a moment after the line
  // ends. When two speak at once, the one who started last has the captions.
  const u = active[active.length - 1] || at(tl.utterances, t);
  const page = u && t < u.end + 0.35 ? at(u.pages, t) || (t >= u.start - 0.1 ? u.pages[0] : null) : null;
  const key = page ? u.start + ":" + page.start : "";
  if (key !== pageKey) {
    pageKey = key;
    const who = page ? byId.get(u.speaker) : null;
    $("caption").style.setProperty("--accent", who ? who.color : "#fff");
    $("who").textContent = who ? who.name : "";
    $("words").replaceChildren();
    wordEls = page
      ? page.words.map((w) => {
          const el = document.createElement("span");
          el.textContent = w.text;
          $("words").appendChild(el);
          return el;
        })
      : [];
  }
  if (!page) return;
  page.words.forEach((w, i) => {
    const next = page.words[i + 1];
    // The current word stays lit through a short gap, so the eye has somewhere to rest.
    const now = t >= w.start && (next ? t < next.start : t < w.end + 0.25);
    wordEls[i].className = now && speakerNow ? "now" : t >= w.start ? "said" : "";
  });
}

const WARM_UP = 1; // seconds a character is drawn before it is seen

window.stage = {
  frames: tl.frames,
  fps: tl.fps,
  // clock: milliseconds for the avatars' own motion. The renderer leaves it out
  // (frame time); a live player passes real time, which never runs backwards
  // when the viewer seeks.
  frame(i, clock) {
    const t = i / tl.fps;
    const shot = at(tl.shots, t, "t") || tl.shots[0];
    applyShot(shot);
    // Everybody speaking now, in the order they started.
    const active = tl.utterances.filter((x) => t >= x.start && t < x.end);
    for (const c of byId.values()) {
      let state = null;
      const u = active.find((x) => x.speaker === c.id);
      if (u) {
        let spoken = 0;
        for (const p of u.pages) for (const w of p.words) if (w.start <= t) spoken++;
        // Each mouth follows its own voice (older timelines have one track for all).
        const v = tl.voices?.[c.id] || tl.audio;
        state = { rms: v.rms[i] || 0, low: v.low[i] || 0, high: v.high[i] || 0, text: u.text, key: String(u.start), spoken };
      }
      c.frame.contentWindow.actor.set(state);
      c.frame.classList.toggle("dim", shot.mode === "split" && active.length > 0 && !u);
    }
    const loading = gallery ? gallery.frame(i, t, active) : drawCaption(t, active);
    // Only the characters in the picture are drawn, and those about to enter
    // it, so that they are already moving when the shot changes. With a large
    // cast this is most of the work of a frame.
    const shown = new Set(splitPair(shot));
    for (const s of tl.shots) if (s.t > t && s.t <= t + WARM_UP) for (const id of splitPair(s)) shown.add(id);
    const resting = new Set();
    for (const c of byId.values()) if (!shown.has(c.id)) resting.add(c.frame.contentWindow);
    window.__vt.step(clock ?? t * 1000, resting);
    return loading ? loading.then(() => true) : true;
  },
};
