// Studio page: polls the server's state, shows the clips, and plays the live
// preview. The preview is the stage the renderer films (in a frame of this
// page), stepped in real time against the audio track.

const $ = (id) => document.getElementById(id);
const PX_PER_SEC = 46;

let state = null;
let shown = -1; // timeline version the preview has loaded
let selected = ""; // clip key
let stopAt = null; // when playing one clip: where to stop
let playingKey = ""; // the clip being auditioned, while it plays
let shownPlaying = null; // the clip whose button currently reads Stop
let autoPlay = ""; // clip to audition as soon as its new take arrives
const audio = new Audio();
audio.preload = "auto";

const fmt = (s) => `${Math.floor(s / 60)}:${String(Math.floor(s % 60)).padStart(2, "0")}`;
const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[c]);
const color = (id) => state.cast.find((c) => c.id === id)?.color || "#888";
const name = (id) => state.cast.find((c) => c.id === id)?.name || id;
const clip = (key) => state?.clips.find((c) => c.key === key);

async function post(action, body = {}) {
  try {
    const res = await fetch("/api/" + action, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
    const data = await res.json();
    if (!res.ok) return notice(data.error || "the request failed");
    apply(data);
  } catch (err) {
    notice("cannot reach the studio server: " + err.message);
  }
}

function notice(text) {
  $("notice").textContent = text || "";
  $("notice").classList.toggle("on", !!text);
}

// ---------------------------------------------------------------- preview

function fitStage() {
  const box = $("screen").getBoundingClientRect();
  const k = Math.min(box.width / 360, box.height / 640);
  $("stage").style.transform = `translate(-50%, -50%) scale(${k})`;
}
new ResizeObserver(fitStage).observe($("screen"));

function loadPreview() {
  shown = state.version;
  const at = audio.currentTime || 0;
  audio.pause();
  audio.src = "/api/audio.wav?v=" + state.version;
  audio.currentTime = Math.min(at, Math.max(0, state.duration - 0.05));
  showStage();
  $("seek").max = state.duration;
  $("wait").hidden = true;
}

// The stage goes into its frame as srcdoc rather than by address: behind
// Ratchet's Pod Preview a page may be framed only by Ratchet, so this page
// could not frame another page of its own server.
let stagePage = null;
async function showStage() {
  const version = state.version;
  stagePage ??= await (await fetch("/stage/")).text();
  if (version !== state.version) return;
  $("stage").srcdoc = stagePage.replace("<head>", `<head><script>window.__seed = ${Number(state.seed) || 1};</script><!-- v${version} -->`);
}

function playFrom(t, until = null, key = "") {
  stopAt = until;
  playingKey = key;
  audio.currentTime = Math.max(0, t);
  audio.play().catch((err) => notice("the browser would not play audio: " + err.message));
}

function playClip(key) {
  const c = clip(key);
  if (c && !c.busy) playFrom(c.start - 0.08, c.end + 0.1, key);
}

// Play on a clip that is already playing stops it.
function toggleClip(key) {
  if (playingKey === key && !audio.paused) audio.pause();
  else playClip(key);
}

function tick() {
  requestAnimationFrame(tick);
  if (!state || !state.duration) return;
  const t = audio.currentTime || 0;
  if (stopAt != null && t >= stopAt) {
    audio.pause();
    stopAt = null;
  }
  if (audio.paused) playingKey = "";
  if (playingKey !== shownPlaying) {
    shownPlaying = playingKey;
    for (const b of document.querySelectorAll('.clip button[data-do="play"]')) {
      const on = b.closest(".clip").dataset.key === playingKey;
      b.textContent = on ? "■ Stop" : "▶ Play";
      b.classList.toggle("on", on);
    }
    for (const el of document.querySelectorAll(".block")) el.classList.toggle("playing", el.dataset.key === playingKey);
  }
  const stage = $("stage").contentWindow?.stage;
  if (stage) {
    try {
      stage.frame(Math.min(stage.frames - 1, Math.floor(t * stage.fps)), performance.now());
    } catch {
      /* the frame is reloading */
    }
  }
  if (document.activeElement !== $("seek")) $("seek").value = t;
  $("clock").textContent = `${fmt(t)} / ${fmt(state.duration)}`;
  $("playhead").style.left = t * PX_PER_SEC + "px";
  $("play").textContent = audio.paused || playingKey ? "▶ Preview" : "❚❚ Pause";
}
requestAnimationFrame(tick);

$("play").onclick = () => (audio.paused || playingKey ? playFrom(audio.currentTime >= state.duration - 0.1 ? 0 : audio.currentTime) : audio.pause());
$("seek").oninput = () => {
  stopAt = null;
  playingKey = "";
  audio.currentTime = Number($("seek").value);
};
audio.onended = () => (stopAt = null);

// ---------------------------------------------------------------- clips

function select(key, { scroll = false } = {}) {
  selected = key;
  for (const el of document.querySelectorAll("[data-key]")) el.classList.toggle("sel", el.dataset.key === key);
  if (scroll) {
    document.querySelector(`.clip[data-key="${key}"]`)?.scrollIntoView({ block: "nearest" });
    document.querySelector(`.block[data-key="${key}"]`)?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }
}

function draw() {
  $("title").textContent = state.title || "Avatar video studio";
  $("file").textContent = state.script;
  const locked = state.clips.filter((c) => c.locked).length;
  $("tally").innerHTML = state.clips.length ? `<b>${locked}</b> of ${state.clips.length} clips locked` : "";
  $("tally").classList.toggle("all", !!state.clips.length && locked === state.clips.length);
  $("roll-all").disabled = !state.clips.some((c) => !c.locked && !c.busy);
  $("lock-all").textContent = state.clips.length && locked === state.clips.length ? "Unlock all" : "Lock all";
  $("render").disabled = !state.clips.length || state.render.state === "running";

  // Timeline strip: one lane per character.
  const width = Math.max(200, state.duration * PX_PER_SEC);
  $("track").style.width = width + "px";
  let ruler = "";
  for (let s = 0; s < state.duration; s += 5) ruler += `<span style="left:${s * PX_PER_SEC}px">${fmt(s)}</span>`;
  $("ruler").innerHTML = ruler;
  $("lanes").innerHTML = state.cast
    .map(
      (who) =>
        `<div class="lane"><span class="lane-name">${esc(who.name)}</span>` +
        state.clips
          .filter((c) => c.speaker === who.id)
          .map(
            (c) =>
              `<div class="block${c.locked ? " locked" : ""}${c.busy ? " busy" : ""}${c.key === selected ? " sel" : ""}" data-key="${c.key}" ` +
              `style="--c:${esc(who.color)};left:${c.start * PX_PER_SEC}px;width:${Math.max(6, (c.end - c.start) * PX_PER_SEC - 1)}px" ` +
              `title="${esc(c.words)}">${c.locked ? "✓ " : ""}${esc(c.words)}</div>`
          )
          .join("") +
        `</div>`
    )
    .join("");

  $("clips").innerHTML = state.clips
    .map((c, i) => {
      const n = c.takes.indexOf(c.seed) + 1;
      const label = c.busy ? "Re-rolling…" : c.locked ? "✓ Locked" : "Not locked";
      return (
        `<article class="clip${c.locked ? " locked" : ""}${c.busy ? " busy" : ""}${c.key === selected ? " sel" : ""}" data-key="${c.key}" tabindex="0" style="--c:${esc(color(c.speaker))}">` +
        `<div class="clip-head"><span class="who">${esc(name(c.speaker))}</span><span class="meta">${i + 1} · ${fmt(c.start)} · ${(c.end - c.start).toFixed(1)} s · ${esc(c.tone)} · <span class="${c.quiet ? "quiet" : ""}" title="How loud the speech in this take is${c.quiet ? ": probably a whisper" : ""}">${c.level.toFixed(0)} dB${c.quiet ? " quiet" : ""}</span></span><span class="state">${label}</span></div>` +
        `<p class="words">${esc(c.words)}</p>` +
        (c.spoken ? `<p class="spoken">Sent to the voice as: ${esc(c.spoken.replace(/<p:\d+>/g, "…"))}</p>` : "") +
        (c.error ? `<p class="err">Re-roll failed: ${esc(c.error)}</p>` : "") +
        `<div class="row">` +
        `<button data-do="play" ${c.busy ? "disabled" : ""}>▶ Play</button>` +
        `<button data-do="lock" class="lock${c.locked ? " on" : ""}" ${c.busy ? "disabled" : ""}>${c.locked ? "Unlock" : "✓ Lock (good)"}</button>` +
        `<button data-do="roll" ${c.busy || c.locked ? "disabled" : ""} title="${c.locked ? "Unlock to re-roll" : "Ask for a new reading"}">↻ Re-roll (bad)</button>` +
        `<button data-do="edit" ${c.busy ? "disabled" : ""} title="Change the words or the style">✎ Edit</button>` +
        `<span class="takes"><button data-do="prev" ${c.busy || c.locked || n <= 1 ? "disabled" : ""} aria-label="Earlier take">‹</button>` +
        `take ${n} of ${c.takes.length}` +
        `<button data-do="next" ${c.busy || c.locked || n >= c.takes.length ? "disabled" : ""} aria-label="Later take">›</button></span>` +
        `</div></article>`
      );
    })
    .join("");

  // Status line and render progress.
  const r = state.render;
  let status = "";
  if (state.building) status = `Speech: line ${state.building.line} of ${state.building.of}…`;
  else if (state.working) status = `Re-rolling ${state.working} clip${state.working > 1 ? "s" : ""}…`;
  else if (r.state === "running") status = `Rendering: frame ${r.done} of ${r.total}`;
  else if (!state.aligned) status = "Word timing is estimated (no transcription server set).";
  $("status").textContent = status;
  $("bar").classList.toggle("on", r.state === "running");
  $("bar").firstElementChild.style.width = r.total ? (100 * r.done) / r.total + "%" : "0";
  $("result").innerHTML =
    r.state === "done"
      ? `Rendered in ${r.seconds} s${r.stale ? " (before your latest changes)" : ""}: <a href="/api/video.mp4" target="_blank" rel="noopener">watch</a> · <a href="/api/video.mp4" download>download</a> · ${esc(r.out)}`
      : r.state === "error"
        ? `<span style="color:var(--bad)">Render failed: ${esc(r.error)}</span>`
        : "";
  $("wait").textContent = state.error && !state.duration ? "" : state.building ? `Making the first pass of the speech: line ${state.building.line} of ${state.building.of}…` : "Loading…";
}

function act(key, what) {
  const c = clip(key);
  if (!c) return;
  select(key);
  if (what === "play") toggleClip(key);
  else if (what === "lock") post("lock", { key, locked: !c.locked });
  else if (what === "edit" && !c.busy) openEdit(c);
  else if (what === "roll" && !c.locked && !c.busy) {
    autoPlay = key;
    audio.pause();
    post("roll", { key });
  } else if (what === "prev" || what === "next") {
    const i = c.takes.indexOf(c.seed) + (what === "next" ? 1 : -1);
    if (c.locked || i < 0 || i >= c.takes.length) return;
    autoPlay = key;
    post("take", { key, seed: c.takes[i] });
  }
}

$("clips").onclick = (e) => {
  const card = e.target.closest(".clip");
  if (!card) return;
  const btn = e.target.closest("button[data-do]");
  if (btn) act(card.dataset.key, btn.dataset.do);
  else select(card.dataset.key);
};
$("strip").onclick = (e) => {
  const block = e.target.closest(".block");
  if (block) {
    select(block.dataset.key, { scroll: true });
    toggleClip(block.dataset.key);
  } else {
    stopAt = null;
    playingKey = "";
    audio.currentTime = Math.max(0, (e.clientX - $("track").getBoundingClientRect().left) / PX_PER_SEC);
  }
};
$("roll-all").onclick = () => post("rollUnlocked");
$("lock-all").onclick = () => post("lockAll", { locked: !(state.clips.length && state.clips.every((c) => c.locked)) });
$("reload").onclick = () => post("reload");

// Edit a clip: its words (with any [pause N], [cut NAME], [shot ...] tags) and its style.
let editing = "";
function openEdit(c) {
  editing = c.key;
  audio.pause();
  $("edit-who").textContent = name(c.speaker);
  $("edit-text").value = c.source;
  $("edit-tone").innerHTML = state.tones.map((t) => `<option${t === c.tone ? " selected" : ""}>${esc(t)}</option>`).join("");
  $("edit").showModal();
  $("edit-text").focus();
}
$("edit-cancel").onclick = () => $("edit").close();
$("edit-text").onkeydown = (e) => {
  if (e.key === "Enter" && !e.shiftKey) {
    e.preventDefault();
    $("edit-form").requestSubmit();
  }
};
$("edit-form").onsubmit = () => {
  autoPlay = ""; // the edited clip has a new key; do not replay the old one
  post("edit", { key: editing, text: $("edit-text").value, tone: $("edit-tone").value });
};

// Pronunciations: a small editor over the server's rules file.
function sayRow(term = "", spoken = "") {
  const mk = (value, label) => Object.assign(document.createElement("input"), { value, placeholder: label, ariaLabel: label, spellcheck: false });
  const del = Object.assign(document.createElement("button"), { type: "button", textContent: "✕", title: "Remove" });
  const cells = [mk(term, "Written"), mk(spoken, "Said as"), del];
  del.onclick = () => cells.forEach((el) => el.remove());
  $("say-rows").append(...cells);
  return cells[0];
}
$("say-open").onclick = () => {
  $("say-rows").innerHTML = "<label>Written</label><label>Said as</label><span></span>";
  for (const r of state?.pronunciations || []) sayRow(r.term, r.spoken);
  if (!state?.pronunciations?.length) sayRow();
  const account = state?.accountPronunciations;
  $("say-account").hidden = !account;
  $("say-account-list").textContent = (account || []).map((r) => `${r.term} → ${r.spoken}`).join("\n") || "(none)";
  $("say").showModal();
};
$("say-add").onclick = () => sayRow().focus();
$("say-cancel").onclick = () => $("say").close();
$("say-form").onsubmit = () => {
  const inputs = [...$("say-rows").querySelectorAll("input")];
  const rules = [];
  for (let i = 0; i < inputs.length; i += 2) rules.push({ term: inputs[i].value, spoken: inputs[i + 1].value });
  post("pronunciations", { rules });
};
$("render").onclick = () => post("render");

document.addEventListener("keydown", (e) => {
  if (!state?.clips.length || e.ctrlKey || e.metaKey || e.altKey || /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName)) return;
  const i = Math.max(0, state.clips.findIndex((c) => c.key === selected));
  const k = e.key.toLowerCase();
  if (k === "arrowdown" || k === "arrowup") select(state.clips[Math.min(state.clips.length - 1, Math.max(0, i + (k === "arrowdown" ? 1 : -1)))].key, { scroll: true });
  else if (k === " ") {
    if (e.target.tagName === "BUTTON") return; // Space presses the focused button
    audio.paused ? playClip(state.clips[i].key) : audio.pause();
  } else if (k === "l") act(state.clips[i].key, "lock");
  else if (k === "r") act(state.clips[i].key, "roll");
  else if (k === "e") act(state.clips[i].key, "edit");
  else if (k === "p") $("play").click();
  else return;
  e.preventDefault();
});

// ---------------------------------------------------------------- state

function apply(next) {
  const focus = document.activeElement?.closest?.(".clip")?.dataset.key;
  const focusDo = document.activeElement?.dataset?.do;
  const scroll = $("clips").scrollTop;
  state = next;
  notice(state.error || (state.notes || []).join(" · "));
  if (!clip(selected)) selected = state.clips[0]?.key || "";
  draw();
  shownPlaying = null; // the buttons were rebuilt: label them again on the next frame
  $("clips").scrollTop = scroll;
  if (focus) (document.querySelector(`.clip[data-key="${focus}"] button[data-do="${focusDo}"]:not(:disabled)`) || document.querySelector(`.clip[data-key="${focus}"]`))?.focus({ preventScroll: true });
  if (state.duration && state.version !== shown) {
    loadPreview();
    // Hear a new take as soon as it is in.
    const c = clip(autoPlay);
    if (c && !c.busy) {
      autoPlay = "";
      audio.addEventListener("canplay", () => playClip(c.key), { once: true });
    }
  }
}

async function poll() {
  try {
    apply(await (await fetch("/api/state")).json());
  } catch {
    notice("The studio server is not answering. Is it still running?");
  }
  const busy = state && (state.building || state.working || state.render.state === "running");
  setTimeout(poll, busy ? 600 : 2500);
}
poll();
