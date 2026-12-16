// The stage: draws any frame of a timeline. window.stage.frame(i) sets every
// character's speech state, the shot and the captions for frame i, then moves
// the virtual clock, which makes each avatar draw.

const tl = await (await fetch("/timeline.json")).json();
const $ = (id) => document.getElementById(id);
const byId = new Map();

$("title").textContent = tl.title || "";

// Each actor's page is put in its frame as srcdoc, not loaded by address. A
// page shown through a proxy such as Ratchet's Pod Preview may be framed only
// by the proxy's own site, which rules out a frame within a frame; a srcdoc
// frame is not a page load, so that rule does not apply to it.
const actorPage = await (await fetch("/stage/actor.html")).text();
for (const c of tl.cast) {
  const frame = document.createElement("iframe");
  frame.className = "actor";
  frame.name = c.id;
  const actor = JSON.stringify({ id: c.id, name: c.name, head: c.head, config: c.config || "" }).replace(/</g, "\\u003c");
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

let shotKey = "";
let pageKey = "";
let wordEls = [];

function applyShot(shot) {
  const key = shot.mode + "|" + shot.focus + "|" + (shot.mode === "split" ? splitPair(shot.focus).join(",") : "");
  if (key === shotKey) return;
  shotKey = key;
  document.body.className = shot.mode;
  const pair = shot.mode === "split" ? splitPair(shot.focus) : [shot.focus];
  for (const c of byId.values()) {
    const slot = pair.indexOf(c.id);
    c.frame.className = "actor" + (slot >= 0 ? " on slot" + slot : "");
  }
}

// Split shows two characters: the first two of the cast, or, when someone else
// speaks, that speaker with whoever spoke before.
let lastPair = tl.cast.slice(0, 2).map((c) => c.id);
function splitPair(focus) {
  if (!lastPair.includes(focus)) lastPair = [lastPair[1] ?? lastPair[0], focus];
  return lastPair;
}

function at(list, t, key = "start") {
  let found = null;
  for (const item of list) {
    if (item[key] <= t) found = item;
    else break;
  }
  return found;
}

function drawCaption(t, speakerNow) {
  // A page stays up until the next one starts, or a moment after the line ends.
  const u = at(tl.utterances, t);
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
    const u = tl.utterances.find((x) => t >= x.start && t < x.end);
    for (const c of byId.values()) {
      let state = null;
      if (u && u.speaker === c.id) {
        let spoken = 0;
        for (const p of u.pages) for (const w of p.words) if (w.start <= t) spoken++;
        state = { rms: tl.audio.rms[i] || 0, low: tl.audio.low[i] || 0, high: tl.audio.high[i] || 0, text: u.text, key: String(u.start), spoken };
      }
      c.frame.contentWindow.actor.set(state);
      c.frame.classList.toggle("dim", shot.mode === "split" && !!u && u.speaker !== c.id);
    }
    drawCaption(t, !!u);
    window.__vt.step(clock ?? t * 1000);
    return true;
  },
};
