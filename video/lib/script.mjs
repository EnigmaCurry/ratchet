// Script parser for avatar videos.
//
//   # comment
//   @title A walk in the park
//   @set fps=30 gap=300 seed=7
//   @cast CLAUDE head=ratchet voice=caramel-2-male name=Claude color=#ffc533
//   @cast QWEN head=crt voice=caramel-2-female config={"theme":"green"}
//   @say doctl = Doe cuttle
//
//   CLAUDE (happy): Hello Qwen. [pause 300] [thinking] Where do you run?
//   QWEN: On a disk. [cut CLAUDE] He looks surprised. [shot split] Now both.
//     A line with no label continues the previous speaker.
//
// Tags inside a line: a tone, [pause N] (milliseconds), [cut NAME] (show that
// character alone from here), [shot solo|split], [next] or a lone / (the next
// line starts here, over this one), and [overlap N] at the start of a line
// (start N milliseconds before the line before it ends).
//
// A presentation ("@scene gallery") seats the cast under a screen:
//
//   @scene gallery
//   @play clips/lobster.mp4 from=12 to=1:40 volume=80
//   @at 3.5
//   RATCHET: We're gonna need / more butter.
//   CYBER: He IS the butter.
//   @show slides/credits.png for=4
//   @wait
//
// Scripts written for ~/t/caramel.py work as they are: MAN and WOMAN (or MALE
// and FEMALE) are a built-in cast.

export const TONES = ["normal", "thinking", "happy", "excited", "serious", "shout"];
export const SHOTS = ["solo", "split"];
// What a seated host can do with a hand ([point] and so on, in the gallery).
export const GESTURES = ["point", "palm", "fist", "rest"];
export const SCENES = ["talk", "gallery"];
// Who has a body to sit in the gallery's seats.
export const GALLERY_HEADS = ["cyber", "goldeneye", "ratchet"];
export const GALLERY_SEATS = 3;
export const FITS = ["cover", "contain"];
const PALETTE = ["#ffc533", "#5fd7ff", "#ff6ad5", "#7dff8a", "#c9a2ff", "#ff8a5c"];
const BUILTIN = {
  MAN: { head: "ratchet", voice: "caramel-2-male", name: "Man" },
  MALE: { head: "ratchet", voice: "caramel-2-male", name: "Man" },
  WOMAN: { head: "crt", voice: "caramel-2-female", name: "Woman" },
  FEMALE: { head: "crt", voice: "caramel-2-female", name: "Woman" },
};
const SETTINGS = { fps: "int", gap: "signed", seed: "int", lead: "int", tail: "int", turns: "int", duck: "int" };
const PLAY_KEYS = ["from", "to", "volume", "fit", "focus", "captions"];
const SHOW_KEYS = ["for", "fit", "focus"];
// What the film needs, then what only the conversation writer reads.
const CAST_KEYS = ["head", "voice", "name", "color", "config", "brain", "model", "url", "about", "stance"];

export class ScriptError extends Error {}

const LABEL_RE = /^([A-Za-z][A-Za-z0-9_-]*)\s*(?:\(\s*([^)]*?)\s*\))?\s*:\s*(.*)$/;
const TAG_RE = /\[([^\]]*)\]/g;

// key=value pairs; a value may be "quoted", and config={...} runs to the end.
function parsePairs(text, num) {
  const out = {};
  let rest = text.trim();
  while (rest) {
    const m = /^([A-Za-z_]+)=/.exec(rest);
    if (!m) throw new ScriptError(`line ${num}: expected key=value, found '${rest}'`);
    rest = rest.slice(m[0].length);
    let value;
    if (m[1] === "config") {
      value = rest;
      rest = "";
    } else if (rest[0] === '"') {
      const end = rest.indexOf('"', 1);
      if (end < 0) throw new ScriptError(`line ${num}: unclosed quote`);
      value = rest.slice(1, end);
      rest = rest.slice(end + 1).trim();
    } else {
      const end = rest.search(/\s/);
      value = end < 0 ? rest : rest.slice(0, end);
      rest = end < 0 ? "" : rest.slice(end).trim();
    }
    out[m[1]] = value;
  }
  return out;
}

// Seconds from "12.5", "1:02.5" or "1:02:03".
export function parseTime(text) {
  if (!/^(\d+:){0,2}\d+(\.\d+)?$/.test(text)) return null;
  return text.split(":").reduce((total, part) => total * 60 + Number(part), 0);
}

// "@play FILE key=value ..." and "@show FILE key=value ...": the file, which
// may be "quoted", then the options.
function parseMedia(word, rest, num) {
  const m = /^(?:"([^"]+)"|(\S+))\s*(.*)$/.exec(rest);
  if (!m || /^[A-Za-z_]+=/.test(m[2] || "")) throw new ScriptError(`line ${num}: expected '@${word} FILE' (the file is missing)`);
  const p = parsePairs(m[3], num);
  const cue = { type: word, num, src: m[1] || m[2] };
  const seconds = (k) => {
    if (p[k] == null) return undefined;
    const v = parseTime(p[k]);
    if (v == null) throw new ScriptError(`line ${num}: ${k} must be a time in seconds, or m:ss`);
    return v;
  };
  const percent = (k, max) => {
    if (p[k] == null) return undefined;
    if (!/^\d+$/.test(p[k]) || Number(p[k]) > max) throw new ScriptError(`line ${num}: ${k} must be a whole number from 0 to ${max}`);
    return Number(p[k]);
  };
  for (const k of Object.keys(p)) {
    if (!(word === "play" ? PLAY_KEYS : SHOW_KEYS).includes(k)) throw new ScriptError(`line ${num}: unknown @${word} option '${k}' (use ${(word === "play" ? PLAY_KEYS : SHOW_KEYS).join(", ")})`);
  }
  if (p.fit != null && !FITS.includes(p.fit)) throw new ScriptError(`line ${num}: fit must be ${FITS.join(" or ")}`);
  cue.fit = p.fit || "cover";
  cue.focus = percent("focus", 100) ?? 50;
  if (word === "play") {
    cue.from = seconds("from") ?? 0;
    cue.to = seconds("to");
    if (cue.to != null && cue.to <= cue.from) throw new ScriptError(`line ${num}: to must be later than from`);
    cue.volume = percent("volume", 200) ?? 100;
    cue.captions = p.captions || "auto";
  } else {
    cue.for = seconds("for");
  }
  return cue;
}

// The words and tags of a line's text, in order.
function parseBody(body, num, cast) {
  const items = [];
  const words = (text) => {
    // A lone slash is the stage convention for "the next speaker comes in here".
    for (const w of text.split(/\s+/).filter(Boolean)) items.push(w === "/" ? { type: "next" } : { type: "word", text: w });
  };
  let pos = 0;
  for (const m of body.matchAll(TAG_RE)) {
    words(body.slice(pos, m.index));
    pos = m.index + m[0].length;
    const tag = m[1].trim();
    const lower = tag.toLowerCase();
    let p;
    if (TONES.includes(lower)) {
      items.push({ type: "tone", tone: lower });
    } else if ((p = /^pause\s+(\d+)(?:\s*ms)?$/.exec(lower))) {
      items.push({ type: "pause", ms: Number(p[1]) });
    } else if (lower === "next") {
      items.push({ type: "next" });
    } else if (GESTURES.includes(lower)) {
      items.push({ type: "gesture", kind: lower });
    } else if ((p = /^overlap\s+(\d+)(?:\s*ms)?$/.exec(lower))) {
      items.push({ type: "overlap", ms: Number(p[1]) });
    } else if ((p = /^cut\s+(\S+)$/.exec(lower))) {
      const target = p[1].toUpperCase();
      if (!cast[target]) throw new ScriptError(`line ${num}: [cut ${p[1]}] names no character in the cast`);
      items.push({ type: "cut", target });
    } else if ((p = /^shot\s+(\S+)$/.exec(lower))) {
      if (!SHOTS.includes(p[1])) throw new ScriptError(`line ${num}: unknown shot '${p[1]}' (use ${SHOTS.join(" or ")})`);
      items.push({ type: "shot", mode: p[1] });
    } else {
      throw new ScriptError(`line ${num}: unknown tag '[${tag}]' (use a tone, [pause N], [cut NAME], [shot solo|split], [next], [overlap N], or a gesture: ${GESTURES.map((g) => `[${g}]`).join(" ")})`);
    }
  }
  words(body.slice(pos));
  return items;
}

// Items written back as script text.
export function formatItems(items) {
  return items
    .map((it) =>
      it.type === "word" ? it.text
      : it.type === "tone" ? `[${it.tone}]`
      : it.type === "pause" ? `[pause ${it.ms}]`
      : it.type === "cut" ? `[cut ${it.target}]`
      : it.type === "next" ? "/"
      : it.type === "overlap" ? `[overlap ${it.ms}]`
      : it.type === "gesture" ? `[${it.kind}]`
      : `[shot ${it.mode}]`
    )
    .join(" ");
}

// Rewrite part of one spoken line in a script's source: the items first..last
// of script line number lineIndex (a clip, as lib/timeline.mjs groups them)
// become `text`, spoken in `tone`. What follows in the line keeps its tone.
// The line is written back on one row of the file. Returns the new source.
export function editLine(source, lineIndex, [first, last], { text, tone }) {
  const script = parseScript(source);
  const line = script.lines[lineIndex];
  if (!line || !(first >= 1 && last >= first && last < line.items.length)) throw new ScriptError("that clip is no longer in the script");
  if (!TONES.includes(tone)) throw new ScriptError(`unknown style '${tone}' (choose from ${TONES.join(", ")})`);
  const fresh = parseBody(String(text).replace(/\s+/g, " ").trim(), line.num, script.cast);
  if (!fresh.some((it) => it.type === "word")) throw new ScriptError("a clip needs some words (to remove a line, edit the script file)");
  const toneAt = (items, start) => items.reduce((t, it) => (it.type === "tone" ? it.tone : t), start);
  const before = line.items.slice(0, first);
  const after = line.items.slice(last + 1);
  const was = toneAt(before, "normal");
  const now = toneAt(fresh, tone);
  const next = after.find((it) => it.type === "word" || it.type === "tone");
  const all = [...before, { type: "tone", tone }, ...fresh, ...(next?.type === "word" && now !== was ? [{ type: "tone", tone: was }] : []), ...after];
  // Drop tone tags that change nothing, or that another tag overrides at once.
  const items = [];
  let cur = null;
  for (const [i, it] of all.entries()) {
    if (it.type === "tone") {
      if (all[i + 1]?.type === "tone" || it.tone === cur) continue;
      cur = it.tone;
    }
    items.push(it);
  }
  const head = items[0].type === "tone" ? items.shift().tone : "normal";
  const row = `${line.speaker}${head === "normal" ? "" : ` (${head})`}: ${formatItems(items)}`;
  const rows = source.split(/\r?\n/);
  rows.splice(line.num - 1, line.end - line.num + 1, row);
  const out = rows.join("\n");
  parseScript(out); // never write a script that no longer reads
  return out;
}

// allowEmpty: accept a setup file, which has a cast but nothing said yet.
export function parseScript(source, { allowEmpty = false } = {}) {
  const script = { title: "", topic: "", scene: "talk", settings: {}, cast: {}, say: [], lines: [], tailCues: [] };
  const castOrder = [];
  const raw = []; // { num, speaker, tone, body, cues }
  let cues = []; // @play, @show, @at and @wait lines waiting for the next spoken line
  let sceneLine = 0;

  for (const [i, rawLine] of source.split(/\r?\n/).entries()) {
    const num = i + 1;
    const line = rawLine.trim();
    if (!line || line.startsWith("#")) continue;
    if (line.startsWith("@")) {
      const [, word, rest = ""] = /^@(\S+)\s*(.*)$/.exec(line);
      if (word === "title") {
        script.title = rest;
      } else if (word === "topic") {
        script.topic = rest;
      } else if (word === "say") {
        // @say doctl = Doe cuttle   (a pronunciation for this script only)
        const m = /^(.+?)\s+=\s+(.+)$/.exec(rest);
        if (!m) throw new ScriptError(`line ${num}: expected '@say WORD = how to say it'`);
        script.say.push({ term: m[1].trim(), spoken: m[2].trim() });
      } else if (word === "set") {
        for (const [k, v] of Object.entries(parsePairs(rest, num))) {
          if (!SETTINGS[k]) throw new ScriptError(`line ${num}: unknown setting '${k}' (use ${Object.keys(SETTINGS).join(", ")})`);
          if (!(SETTINGS[k] === "signed" ? /^-?\d+$/ : /^\d+$/).test(v)) throw new ScriptError(`line ${num}: ${k} must be a whole number`);
          script.settings[k] = Number(v);
        }
      } else if (word === "scene") {
        if (!SCENES.includes(rest)) throw new ScriptError(`line ${num}: unknown scene '${rest}' (use ${SCENES.join(" or ")})`);
        script.scene = rest;
        sceneLine = num;
      } else if (word === "play" || word === "show") {
        cues.push(parseMedia(word, rest, num));
      } else if (word === "at") {
        // @at 12.5: the next line starts this far into what is on the screen.
        const t = parseTime(rest);
        if (t == null) throw new ScriptError(`line ${num}: expected '@at SECONDS' or '@at m:ss'`);
        cues.push({ type: "at", num, t });
      } else if (word === "wait") {
        // @wait: until the video on the screen ends. @wait 3: three seconds.
        const t = rest ? parseTime(rest) : undefined;
        if (t === null) throw new ScriptError(`line ${num}: expected '@wait' or '@wait SECONDS'`);
        cues.push({ type: "wait", num, t });
      } else if (word === "cast") {
        const m = /^([A-Za-z][A-Za-z0-9_-]*)\s*(.*)$/.exec(rest);
        if (!m) throw new ScriptError(`line ${num}: expected '@cast NAME head=... voice=...'`);
        const id = m[1].toUpperCase();
        const p = parsePairs(m[2], num);
        for (const k of Object.keys(p)) {
          if (!CAST_KEYS.includes(k)) throw new ScriptError(`line ${num}: unknown cast option '${k}'`);
        }
        if (p.config) {
          try {
            JSON.parse(p.config);
          } catch (err) {
            throw new ScriptError(`line ${num}: config is not valid JSON (${err.message})`);
          }
        }
        if (!script.cast[id]) castOrder.push(id);
        script.cast[id] = { ...BUILTIN[id], ...p };
      } else {
        throw new ScriptError(`line ${num}: unknown directive '@${word}' (use @title, @topic, @scene, @set, @cast, @say, @play, @show, @at, @wait)`);
      }
      continue;
    }
    const m = LABEL_RE.exec(line);
    const id = m && m[1].toUpperCase();
    if (m && (script.cast[id] || BUILTIN[id])) {
      if (!script.cast[id]) {
        script.cast[id] = { ...BUILTIN[id] };
        castOrder.push(id);
      }
      const tone = (m[2] || "normal").toLowerCase();
      if (!TONES.includes(tone)) throw new ScriptError(`line ${num}: unknown tone '${tone}' (choose from ${TONES.join(", ")})`);
      raw.push({ num, end: num, speaker: id, tone, body: m[3], cues });
      cues = [];
    } else if (m && /^[A-Z][A-Z0-9_-]*$/.test(m[1]) && !raw.length) {
      throw new ScriptError(`line ${num}: no character called ${m[1]} (add '@cast ${m[1]} head=... voice=...')`);
    } else if (raw.length) {
      raw[raw.length - 1].body += " " + line;
      raw[raw.length - 1].end = num;
    } else {
      throw new ScriptError(`line ${num}: expected a speaker label such as 'MAN:' before any text`);
    }
  }

  castOrder.forEach((id, i) => {
    const c = script.cast[id];
    c.id = id;
    c.head ||= "ratchet";
    c.name ||= id[0] + id.slice(1).toLowerCase();
    c.color ||= PALETTE[i % PALETTE.length];
    if (!c.voice) throw new ScriptError(`character ${id} has no voice (add voice=... to its @cast line)`);
  });
  script.castOrder = castOrder;

  let carried = []; // cues of a line that turned out to say nothing
  for (const { num, end, speaker, tone, body, cues: lineCues } of raw) {
    const items = [{ type: "tone", tone }, ...parseBody(body, num, script.cast)];
    // num..end: the lines of the file this line was read from.
    if (items.some((it) => it.type === "word")) {
      script.lines.push({ num, end, speaker, items, cues: [...carried, ...lineCues] });
      carried = [];
    } else carried.push(...lineCues);
  }
  script.tailCues = [...carried, ...cues];

  // @at and @wait N only place lines in time; the rest need the gallery's screen.
  const media = [...script.lines.flatMap((l) => l.cues), ...script.tailCues].find((c) => c.type === "play" || c.type === "show" || (c.type === "wait" && c.t == null));
  if (script.scene !== "gallery") {
    if (media) throw new ScriptError(`line ${media.num}: @${media.type} needs a screen; add '@scene gallery' to the script`);
  } else {
    if (castOrder.length > GALLERY_SEATS) throw new ScriptError(`line ${sceneLine}: the gallery has ${GALLERY_SEATS} seats, and the cast is ${castOrder.length}`);
    for (const id of castOrder) {
      if (!GALLERY_HEADS.includes(script.cast[id].head)) throw new ScriptError(`character ${id}: head '${script.cast[id].head}' has no body to sit in the gallery (use ${GALLERY_HEADS.join(", ")})`);
    }
  }
  if (!script.lines.length && !allowEmpty) throw new ScriptError("the script has no spoken lines");
  return script;
}
