// The peanut gallery: a cinema screen with three seats under it. The cast sit
// facing us, heads live from the avatars on bodies made for each, and talk over
// whatever is on the screen. Their words are white at the foot of the screen;
// the film's own dialogue is yellow at its top.

import { ARM_POSES, BODY_W, DEBUG, RIG, blendPose, lightFrom, makeBody } from "/stage/bodies.js";

const ROW_TOP = 456; // where the screen ends and the row of seats begins
const ROW_H = 640 - ROW_TOP;
// The row: where the middle of each seat is, and how wide a seat is, in stage
// pixels. Which seats a cast of one, two or three takes.
const ROW = { seats: [67, 180, 293], seat: 113, light: 1 };
const SEATING = { 1: [1], 2: [0, 2], 3: [0, 1, 2] };
// Cyber's head is drawn in a picture this many pixels across (RES in
// web/avatar.js): its body is drawn in pixels of the same size.
const CYBER_RES = 80;

const el = (tag, cls, parent) => {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  parent?.appendChild(node);
  return node;
};

// ---- The row: the wall and the seats. The bodies are in stage/bodies.js.

const DEFS = `
  <defs>
    <linearGradient id="wall" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="#1c0f0d"/><stop offset=".35" stop-color="#0c0605"/><stop offset="1" stop-color="#040202"/>
    </linearGradient>
    <linearGradient id="velvet" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="#8a1826"/><stop offset=".3" stop-color="#6a101b"/><stop offset="1" stop-color="#2a060b"/>
    </linearGradient>
    <linearGradient id="velvetSide" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0" stop-color="#000" stop-opacity=".45"/><stop offset=".22" stop-color="#000" stop-opacity="0"/>
      <stop offset=".78" stop-color="#000" stop-opacity="0"/><stop offset="1" stop-color="#000" stop-opacity=".45"/>
    </linearGradient>
    <filter id="soft" x="-30%" y="-30%" width="160%" height="160%"><feGaussianBlur stdDeviation="5"/></filter>
    <linearGradient id="arm" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="#a3202f"/><stop offset="1" stop-color="#5d0e18"/>
    </linearGradient>
  </defs>`;

// A seat's back: its top is at 77% of the picture's height.
const seat = (w) => {
  const h = w / 2 - 1;
  const d = `M${-h} ${ROW_H}V68C${-h} 47 ${-h + 13} 37 ${-h + 29} 37H${h - 29}C${h - 13} 37 ${h} 47 ${h} 68V${ROW_H}Z`;
  return `<path d="${d}" fill="url(#velvet)"/><path d="${d}" fill="url(#velvetSide)"/>
  <path d="M${-h + 10} ${ROW_H}V76C${-h + 10} 59 ${-h + 21} 50 ${-h + 35} 50H${h - 35}C${h - 21} 50 ${h - 10} 59 ${h - 10} 76V${ROW_H}Z" fill="#000" opacity=".2"/>
  <path d="M${-h + 1} 66C${-h + 1} 48 ${-h + 14} 38 ${-h + 29} 38H${h - 29}C${h - 14} 38 ${h - 1} 48 ${h - 1} 66" fill="none" stroke="#c9404f" stroke-opacity=".5" stroke-width="1.6"/>`;
};

// An armrest, seen from a little above: a padded top that comes toward us,
// for a forearm to lie along, and a rounded front edge for fingers to hang over.
const armrest = () => `
  <path d="M-19 156Q-19 164 -11 164H11Q19 164 19 156L20 ${ROW_H}H-20Z" fill="#430a13"/>
  <path d="M-12 128Q-12 119 0 119Q12 119 12 128L19 156Q19 164 11 164H-11Q-19 164 -19 156Z" fill="url(#arm)"/>
  <path d="M-9.500 127Q0 119.500 9.500 127" fill="none" stroke="#e0606e" stroke-opacity=".6" stroke-width="1.3"/>
  <path d="M-17 159Q-17 163 -11 163H11Q17 163 17 159" fill="none" stroke="#e0606e" stroke-opacity=".45" stroke-width="1"/>
  <path d="M12 128L19 156" stroke="#000" stroke-opacity=".4" stroke-width="1.2"/>
  <path d="M-12 128L-19 156" stroke="#e0606e" stroke-opacity=".35" stroke-width="1"/>`;

const rowDrawing = () => `<svg viewBox="0 0 360 ${ROW_H}" class="row">${DEFS}
    <rect width="360" height="${ROW_H}" fill="url(#wall)"/>
    ${ROW.seats.map((x) => `<g transform="translate(${x} 0)">${seat(ROW.seat)}</g>`).join("")}
    ${ROW.seats.map((x) => `<ellipse cx="${x}" cy="150" rx="46" ry="62" fill="#000" opacity=".5" filter="url(#soft)"/>`).join("")}
    ${armrestsAt().map((x) => `<g transform="translate(${x} 0)">${armrest()}</g>`).join("")}</svg>`;

// Where the armrests are: either side of each seat, one between each pair.
const armrestsAt = () => [ROW.seats[0] - ROW.seat / 2, ...ROW.seats.slice(1).map((x, i) => (x + ROW.seats[i]) / 2), ROW.seats[2] + ROW.seat / 2];

// ---- The screen.

// film: the renderer is photographing frames one by one, so a video is shown
// as the still picture for each frame. Otherwise this is a live preview, and
// a video simply plays, kept in step with the clock.
export async function build(tl, byId, { film }) {
  const cast = tl.cast.map((c, i) => ({ ...byId.get(c.id), seat: SEATING[tl.cast.length][i] }));
  // The head frames are already in the page and stay where they are (a frame
  // that is moved loads again): the rest is put round them.
  const firstFrame = cast[0].frame;
  const screen = el("div", "");
  firstFrame.before(screen);
  screen.id = "screen";
  const card = el("div", "card", screen);
  card.textContent = tl.title || "";
  const back = el("img", "back", screen);
  const picture = el("img", "main", screen);
  const video = el("video", "main", screen);
  video.muted = true; // its sound is already in the film's own track
  video.playsInline = true;
  video.preload = "auto";
  const said = el("div", "", document.body); // the film's dialogue
  said.id = "said";
  const lines = el("div", "", document.body); // the cast's
  lines.id = "lines";

  // From the back: the seats, each body, the heads (already in the page), the
  // lip of each collar over its neck, and the upholstery in front.
  const seats = el("div", "");
  firstFrame.before(seats);
  const bodiesBack = el("div", "");
  firstFrame.before(bodiesBack);
  const bodiesFront = el("div", "", document.body);
  document.body.append(said, lines); // captions over everything
  for (const c of cast) c.frame.classList.add("on");

  // Put the row together from ROW and RIG. A head's picture goes where the
  // foot of its neck meets its body's.
  let light = null;
  let glowAt = 0;
  const hands = gestureTimes(tl, cast);
  // How each of the cast is sitting at a time: each arm as it usually is,
  // lifted into a gesture and let down again. The body is drawn again only
  // when that, or the light, has changed.
  function pose(c, t, anyway) {
    if (!c.body || !light) return;
    const rig = RIG[c.head];
    const poses = rig.arms.map((name, arm) => {
      let best = null;
      let most = 0;
      for (const g of hands.get(c.id)) {
        if (g.arm !== arm) continue;
        const k = ease((t - g.t + 0.12) / 0.3) * (1 - ease((t - g.end) / 0.42));
        if (k > most) (most = k), (best = g);
      }
      return best ? blendPose(ARM_POSES[name], ARM_POSES[best.kind], Math.round(most * 24) / 24) : ARM_POSES[name];
    });
    const key = JSON.stringify(poses);
    if (!anyway && key === c.poses) return;
    c.poses = key;
    c.body.draw(light, poses);
  }
  DEBUG.silhouette = DEBUG.silhouette || asked("silhouette"); // ?silhouette: the bodies as flat shapes, to judge how they sit
  function arrange() {
    seats.innerHTML = rowDrawing();
    bodiesBack.replaceChildren();
    bodiesFront.replaceChildren();
    for (const c of cast) {
      const rig = RIG[c.head];
      const x = ROW.seats[c.seat];
      Object.assign(c.frame.style, {
        left: x + rig.headX - rig.neckAt[0] * rig.head + "px",
        top: ROW_TOP + rig.top + rig.neckY * rig.height + rig.headY - rig.neckAt[1] * rig.head + "px",
        width: rig.head + "px",
        height: rig.head + "px",
      });
      c.body = makeBody(c.head, rig, { pixel: rig.head / CYBER_RES });
      if (!c.body) continue;
      for (const part of [c.body.back, c.body.front]) Object.assign(part.style, { left: x - BODY_W / 2 + "px", top: ROW_TOP + "px", width: BODY_W + "px", height: ROW_H + "px" });
      bodiesBack.appendChild(c.body.back);
      (rig.under ? bodiesBack : bodiesFront).appendChild(c.body.front);
      c.poses = null;
      if (light) pose(c, glowAt, true);
    }
  }
  arrange();

  // The screen lights the row. Its average colour is followed slowly, so the
  // light does not flicker, and the bodies are drawn again only when it has
  // changed by a step.
  const probe = document.createElement("canvas");
  probe.width = probe.height = 4;
  const pctx = probe.getContext("2d", { willReadFrequently: true });
  let glow = null;
  let lightKey = "";
  function relight(t) {
    let now = [0.1, 0.16, 0.26]; // the title card
    const src = !picture.hidden && picture.naturalWidth ? picture : !video.hidden && video.readyState >= 2 ? video : null;
    if (src) {
      try {
        pctx.drawImage(src, 0, 0, 4, 4);
        const d = pctx.getImageData(0, 0, 4, 4).data;
        now = [0, 1, 2].map((k) => d.reduce((s, v, i) => (i % 4 === k ? s + v : s), 0) / (16 * 255));
      } catch {
        // a picture that cannot be read lights the row as the card does
      }
    }
    const k = glow && t >= glowAt && t - glowAt < 1 ? 1 - Math.exp(-(t - glowAt) / 0.7) : 1;
    glow = glow ? glow.map((v, i) => v + (now[i] - v) * k) : now;
    glowAt = t;
    const steps = glow.map((v) => Math.round(v * 24));
    const key = steps.join() + "/" + ROW.light;
    if (key === lightKey) return;
    lightKey = key;
    light = lightFrom(steps.map((v) => v / 24), ROW.light);
    for (const c of cast) pose(c, t, true);
  }
  if (wantsTuning()) tuner(cast, arrange, () => ((lightKey = ""), relight(glowAt)));

  let shown = ""; // what the screen is set up for
  let saidKey = "";
  let linesKey = "";
  let rows = [];
  let pauseTimer = 0;

  const loaded = (img) => img.decode().catch(() => {});

  function drawScreen(i, t) {
    const item = tl.media.find((m) => t >= m.start && t < m.end);
    const key = item ? item.id : "";
    const waits = [];
    if (key !== shown) {
      shown = key;
      const still = item && (item.kind === "picture" || film);
      card.hidden = !!item;
      picture.hidden = !still;
      video.hidden = !item || still;
      back.hidden = !still || item.fit !== "contain";
      for (const node of [picture, video]) Object.assign(node.style, { objectFit: item?.fit || "cover", objectPosition: `${item?.focus ?? 50}% 50%` });
      if (item?.kind === "picture") {
        picture.src = back.src = `/media/${item.id}/file`;
        waits.push(loaded(picture), loaded(back));
      }
      if (video.hidden) {
        video.pause();
        video.removeAttribute("src");
      } else video.src = `/media/${item.id}/file`;
    }
    if (item?.kind !== "video") return waits;
    if (film) {
      const src = `/media/${item.id}/${i - Math.round(item.start * tl.fps)}.jpg`;
      picture.src = src;
      waits.push(loaded(picture));
      if (!back.hidden) {
        back.src = src;
        waits.push(loaded(back));
      }
    } else {
      // Live: let it run, and pull it back when it has drifted. It stops by
      // itself soon after the player stops asking for frames.
      const want = item.from + (t - item.start);
      if (Math.abs(video.currentTime - want) > 0.25) video.currentTime = want;
      if (video.paused) video.play().catch(() => {});
      clearTimeout(pauseTimer);
      pauseTimer = setTimeout(() => video.pause(), 250);
    }
    return waits;
  }

  function drawCaptions(t, active) {
    const cue = tl.screenCaptions.find((c) => t >= c.start && t < c.end);
    const sk = cue ? String(cue.start) : "";
    if (sk !== saidKey) {
      saidKey = sk;
      said.textContent = cue ? cue.text : "";
    }
    // One row for each of the cast who is speaking, the first to start on
    // top. A row stays a moment after its line ends unless another is going.
    let now = active.map((u) => ({ u, page: [...u.pages].reverse().find((p) => p.start <= t) || u.pages[0] }));
    if (!now.length) {
      const last = [...tl.utterances].reverse().find((u) => u.end <= t && t < u.end + 0.35);
      if (last) now = [{ u: last, page: last.pages[last.pages.length - 1] }];
    }
    const lk = now.map((r) => r.u.start + ":" + r.page.start).join("|");
    if (lk !== linesKey) {
      linesKey = lk;
      lines.replaceChildren();
      lines.className = now.length > 1 ? "many" : "";
      rows = now.map((r) => {
        const row = el("div", "line", lines);
        return r.page.words.map((w) => {
          const span = el("span", "", row);
          span.textContent = w.text;
          return span;
        });
      });
    }
    now.forEach((r, n) => r.page.words.forEach((w, k) => rows[n][k].classList.toggle("said", t >= w.start)));
  }

  // Where each of the cast looks: at whoever else is speaking; when starting
  // to answer somebody, at them for a moment; otherwise out at the screen,
  // which is where we are. Never quite still.
  function look(t, active) {
    for (const c of cast) {
      const mine = active.find((u) => u.speaker === c.id);
      const others = active.filter((u) => u.speaker !== c.id);
      let to = others.length ? others[others.length - 1].speaker : null;
      if (mine) {
        const before = [...tl.utterances].reverse().find((u) => u.speaker !== c.id && u.start < mine.start && u.end > mine.start - 1.5);
        to = before && t < mine.start + 1.1 ? before.speaker : others.length && t > mine.start + 1.1 ? to : null;
      }
      const target = to && cast.find((o) => o.id === to);
      const sway = [0.07 * Math.sin(t * 0.83 + c.seat * 2.1), 0.06 * Math.sin(t * 1.07 + c.seat * 1.3)];
      const [x, y] = target ? [Math.sign(target.seat - c.seat) * 0.92, -0.08] : [(1 - c.seat) * 0.14, 0.22];
      c.frame.contentWindow.actor.look(x + sway[0], y + sway[1]);
    }
  }

  return {
    // Returns a promise when the screen's picture for this frame is still loading.
    frame(i, t, active) {
      const waits = drawScreen(i, t);
      drawCaptions(t, active);
      look(t, active);
      const bodies = () => {
        relight(t);
        for (const c of cast) pose(c, t, false);
      };
      if (waits.length) return Promise.all(waits).then(bodies);
      bodies();
      return null;
    },
  };
}

const ease = (x) => {
  const k = Math.max(0, Math.min(1, x));
  return k * k * (3 - 2 * k);
};

// When each of the cast gestures, and with which arm: { t, end, kind, arm }.
// A line with gesture marks ([point], [palm], [rest]) does what they say, each
// until the next mark or the end of the line. Any other line of a second or
// more may get a gesture of its own, chosen by when it is said, so the same
// script always moves the same way.
function gestureTimes(tl, cast) {
  const out = new Map(cast.map((c) => [c.id, []]));
  for (const c of cast) {
    const list = out.get(c.id);
    const arms = RIG[c.head].gesture;
    const marks = (tl.gestures || []).filter((g) => g.speaker === c.id);
    for (const u of tl.utterances.filter((x) => x.speaker === c.id)) {
      const mine = marks.filter((g) => g.t >= u.start - 0.01 && g.t <= u.end + 0.01);
      if (mine.length) {
        mine.forEach((g, i) => g.kind !== "rest" && list.push({ t: g.t, end: mine[i + 1]?.t ?? u.end + 0.25, kind: g.kind, arm: arms[list.length % arms.length] }));
        continue;
      }
      const chance = (Math.sin(u.start * 91.7 + c.seat * 13.3) * 43758.5453) % 1;
      const pick = Math.abs(chance);
      if (u.end - u.start < 1 || pick > 0.55) continue;
      list.push({ t: u.start + 0.12, end: Math.min(u.end, u.start + 2.2), kind: pick < 0.3 ? "palm" : "point", arm: arms[list.length % arms.length] });
    }
  }
  return out;
}

// The shadow each body throws on its seat is drawn with the seats.
// ?tune on the address of the stage, or of the studio showing it: sliders for
// how the row is put together. The numbers that come out go in RIG
// (stage/bodies.js) and ROW.
const asked = (name) => {
  try {
    return [location, parent.location].some((l) => new URLSearchParams(l.search).has(name));
  } catch {
    return false;
  }
};
const wantsTuning = () => asked("tune");

function tuner(cast, arrange, relight) {
  const panel = el("div", "", document.body);
  panel.id = "tune";
  const out = el("textarea", "", null);
  out.readOnly = true;
  const show = () => (out.value = JSON.stringify({ ROW, RIG: Object.fromEntries(cast.map((c) => [c.head, RIG[c.head]])) }));
  const slider = (label, obj, key, min, max, step, then = arrange) => {
    const row = el("label", "", panel);
    const name = el("span", "", row);
    const input = el("input", "", row);
    Object.assign(input, { type: "range", min, max, step, value: obj[key] });
    const say = () => (name.textContent = label + " " + obj[key]);
    say();
    input.oninput = () => {
      obj[key] = +input.value;
      say();
      then();
      if (then === arrange) relight();
      show();
    };
  };
  for (const c of cast) {
    const rig = RIG[c.head];
    el("b", "", panel).textContent = c.head;
    slider("head", rig, "head", 40, 160, 1);
    slider("head x", rig, "headX", -20, 20, 0.5);
    slider("head y", rig, "headY", -20, 20, 0.5);
    slider("neck", rig, "neck", 0.1, 0.4, 0.01);
    slider("shoulders", rig, "shoulders", 70, 130, 1);
    slider("torso", rig, "height", 70, 130, 1);
    slider("top", rig, "top", 40, 100, 1);
    slider("collar", rig, "collar", -0.05, 0.1, 0.005);
    const at = { get seat() { return ROW.seats[c.seat]; }, set seat(v) { ROW.seats[c.seat] = v; } };
    slider("seat", at, "seat", 30, 330, 1);
  }
  el("b", "", panel).textContent = "row";
  slider("seat width", ROW, "seat", 90, 130, 1);
  slider("light", ROW, "light", 0, 2, 0.05, relight);
  panel.appendChild(out);
  show();
}
