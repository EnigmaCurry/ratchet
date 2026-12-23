// Turns a parsed script into everything the stage needs to draw any frame:
// one audio track, when each word is spoken, which shot is on screen, what
// plays on the gallery's screen, and the loudness figures that move each
// avatar's mouth.
//
// Lines are placed one after another unless the script says otherwise. A line
// may start while another is still being spoken: at a [next] mark in the line
// before it, [overlap N] milliseconds before that line ends, or at an @at
// time. Each character's speech is therefore kept on a track of its own; the
// mouths follow their own track, and the tracks are mixed at the end.

import { decodeAudio, findMedia, isPicture, movieCaptions, probe } from "./media.mjs";
import { applyRules, normalizeRules } from "./pronounce.mjs";
import { ScriptError, formatItems } from "./script.mjs";
import { CARAMEL_PAUSES, SAMPLE_RATE, isCaramel, speechLevel } from "./tts.mjs";

const sec = (samples) => samples / SAMPLE_RATE;

// Split a line's items into speech requests and silences. Caramel takes one
// tone per request and three pause lengths inside one; anything else splits.
function groupLine(line, voice) {
  const groups = [];
  let tone = "normal";
  let cur = null;
  let marks = []; // cuts and shots waiting for the next word
  const flush = () => {
    if (cur && cur.words.length) groups.push(cur);
    cur = null;
  };
  for (const [i, it] of line.items.entries()) {
    if (it.type === "tone") {
      if (it.tone !== tone) flush();
      tone = it.tone;
    } else if (it.type === "pause") {
      if (cur && cur.words.length && isCaramel(voice) && CARAMEL_PAUSES.includes(it.ms)) cur.parts.push(`<p:${it.ms}>`);
      else {
        flush();
        groups.push({ silence: it.ms });
      }
    } else if (it.type === "word") {
      cur ||= { tone, parts: [], words: [], marks: [], first: i }; // first..last: its items in the line
      cur.last = i;
      // A lone dash or ellipsis is spoken as nothing: show it with the word before.
      if (!/[A-Za-z0-9]/.test(it.text) && cur.words.length) {
        cur.words[cur.words.length - 1] += " " + it.text;
        continue;
      }
      for (const m of marks) cur.marks.push({ ...m, word: cur.words.length });
      marks = [];
      cur.words.push(it.text);
      cur.parts.push(it.text);
    } else if (it.type !== "overlap") {
      marks.push(it); // a cut, a shot or a [next]
    }
  }
  flush();
  // Trailing pause tags inside a request would only add silence the server may drop.
  for (const g of groups) if (g.parts) while (/^<p:/.test(g.parts[g.parts.length - 1])) g.parts.pop();
  return { groups, trailing: marks };
}

// Break a line's words into caption pages short enough to read at a glance.
function paginate(words, maxChars = 44) {
  const pages = [];
  let page = [];
  let chars = 0;
  for (const [i, w] of words.entries()) {
    const prev = words[i - 1];
    const gap = prev ? w.start - prev.end : 0;
    const sentence = prev && /[.!?…]["')]?$/.test(prev.text);
    const clause = prev && /[,;:—–]$/.test(prev.text);
    if (page.length && (chars + w.text.length + 1 > maxChars || (sentence && chars >= 12) || (clause && chars >= 30) || (gap > 0.6 && chars >= 10))) {
      pages.push(page);
      page = [];
      chars = 0;
    }
    page.push(w);
    chars += w.text.length + 1;
  }
  if (page.length) pages.push(page);
  return pages.map((p) => ({ start: p[0].start, end: p[p.length - 1].end, words: p }));
}

function fft(re, im) {
  const n = re.length;
  for (let i = 1, j = 0; i < n; i++) {
    let bit = n >> 1;
    for (; j & bit; bit >>= 1) j ^= bit;
    j ^= bit;
    if (i < j) {
      [re[i], re[j]] = [re[j], re[i]];
      [im[i], im[j]] = [im[j], im[i]];
    }
  }
  for (let len = 2; len <= n; len <<= 1) {
    const ang = (-2 * Math.PI) / len;
    for (let i = 0; i < n; i += len) {
      for (let k = 0; k < len / 2; k++) {
        const c = Math.cos(ang * k);
        const s = Math.sin(ang * k);
        const a = i + k;
        const b = a + len / 2;
        const xr = re[b] * c - im[b] * s;
        const xi = re[b] * s + im[b] * c;
        re[b] = re[a] - xr;
        im[b] = im[a] - xi;
        re[a] += xr;
        im[a] += xi;
      }
    }
  }
}

// What web/app.js's sampleSpeech() reads from its AnalyserNode (fftSize 512,
// smoothing 0.42, byte-scaled decibels), computed once per video frame.
function analyse(pcm, frames, fps) {
  const N = 512;
  const win = Float64Array.from({ length: N }, (_, i) => 0.42 - 0.5 * Math.cos((2 * Math.PI * i) / N) + 0.08 * Math.cos((4 * Math.PI * i) / N));
  const binW = SAMPLE_RATE / N;
  const band = (lo, hi) => [Math.floor(lo / binW), Math.min(N / 2 - 1, Math.ceil(hi / binW))];
  const [l0, l1] = band(200, 750);
  const [h0, h1] = band(1200, 3400);
  const smooth = new Float64Array(N / 2);
  const re = new Float64Array(N);
  const im = new Float64Array(N);
  const rms = new Array(frames);
  const low = new Array(frames);
  const high = new Array(frames);
  for (let f = 0; f < frames; f++) {
    const end = Math.round(((f + 1) / fps) * SAMPLE_RATE);
    let sum = 0;
    for (let i = 0; i < N; i++) {
      const v = (pcm[end - N + i] || 0) / 32768;
      sum += v * v;
      re[i] = v * win[i];
      im[i] = 0;
    }
    fft(re, im);
    const bytes = (a, b) => {
      let total = 0;
      for (let i = a; i <= b; i++) total += Math.max(0, Math.min(255, Math.floor((255 / 70) * (20 * Math.log10(smooth[i] || 1e-12) + 100))));
      return total;
    };
    for (let i = 0; i < N / 2; i++) smooth[i] = 0.42 * smooth[i] + 0.58 * (Math.hypot(re[i], im[i]) / N);
    rms[f] = Math.round(Math.sqrt(sum / N) * 1e4) / 1e4;
    low[f] = bytes(l0, l1);
    high[f] = bytes(h0, h1);
  }
  return { rms, low, high };
}

// A video's sound, decoded once for as long as the same stretch is asked for:
// the studio builds the timeline again after every change to the speech.
const soundCache = new Map();
async function mediaSound(file, from, seconds, ffmpeg) {
  const key = JSON.stringify([file, from, Math.round(seconds * 1000)]);
  if (!soundCache.has(key)) {
    if (soundCache.size >= 8) soundCache.delete(soundCache.keys().next().value);
    soundCache.set(key, decodeAudio(file, from, seconds, ffmpeg));
  }
  try {
    return await soundCache.get(key);
  } catch (err) {
    soundCache.delete(key);
    throw err;
  }
}

// takes: a Takes (lib/takes.mjs) choosing each clip's seed, or nothing for the defaults.
// rules: pronunciation rules (lib/pronounce.mjs); the script's own @say lines come first.
// scriptDir: the folder the script's media paths are relative to. ffmpeg: the binary.
export async function buildTimeline(script, { speech, aligner, fps, takes, rules = [], onProgress, scriptDir = ".", ffmpeg }) {
  const scriptSeed = script.settings.seed ?? 1;
  const say = normalizeRules([...rules, ...(script.say || [])]); // a later rule for the same word wins
  takes?.begin();
  const gallery = script.scene === "gallery";
  const S = (seconds) => Math.round(seconds * SAMPLE_RATE);
  const clipList = []; // what the studio shows: one entry per speech request
  const gap = S((script.settings.gap ?? 300) / 1000); // negative: every line starts over the end of the one before
  const lead = S((script.settings.lead ?? 700) / 1000);
  const tail = S((script.settings.tail ?? 1000) / 1000);
  const clips = []; // { at, pcm, speaker }
  const utterances = [];
  const shots = [];
  const media = []; // what is on the gallery's screen, in order
  const notes = []; // things the author may want to know
  let mode = "solo";
  // Where the film has got to: the end of everything placed so far. The
  // gallery's screen may start at once, before anybody has spoken.
  let cursor = gallery ? 0 : lead;
  let screen = null; // what is on the screen now
  let nexts = []; // [next] marks nobody has come in on yet, in samples
  const free = {}; // character -> where their last line ends

  const gestures = []; // { speaker, t, kind }: a hand does something as a word is said
  const shotAt = (t, mark, speaker) => {
    if (mark.type === "gesture") return; // only the gallery's hosts have hands
    if (mark.type === "shot") {
      mode = mark.mode;
      shots.push({ t, mode, focus: speaker });
    } else {
      mode = "solo";
      shots.push({ t, mode, focus: mark.target });
    }
  };

  // @play, @show and @wait, where the film has got to.
  const applyCue = async (cue) => {
    if (cue.type === "wait") {
      if (cue.t != null) cursor += S(cue.t);
      else if (!screen || screen.length == null) throw new ScriptError(`line ${cue.num}: @wait has nothing to wait for (give it a time, or put it after an @play or an '@show ... for=N')`);
      else cursor = Math.max(cursor, screen.at + S(screen.length));
      return;
    }
    if (cue.type !== "play" && cue.type !== "show") return;
    let file;
    try {
      file = await findMedia(cue.src, scriptDir, cue.num);
    } catch (err) {
      throw new ScriptError(err.message);
    }
    const picture = isPicture(file);
    if (picture !== (cue.type === "show")) throw new ScriptError(`line ${cue.num}: ${cue.src} is a ${picture ? "picture; put it up with @show" : "video; start it with @play"}`);
    const item = { id: "m" + media.length, kind: picture ? "picture" : "video", src: cue.src, file, at: cursor, fit: cue.fit, focus: cue.focus, num: cue.num };
    if (picture) item.length = cue.for ?? null; // null: until something replaces it
    else {
      let info;
      try {
        info = await probe(file, ffmpeg);
      } catch (err) {
        throw new ScriptError(`line ${cue.num}: ${err.message}`);
      }
      if (cue.from >= info.duration) throw new ScriptError(`line ${cue.num}: from=${cue.from} is past the end of ${cue.src}, which is ${info.duration.toFixed(1)} s long`);
      Object.assign(item, { from: cue.from, length: Math.min(cue.to ?? info.duration, info.duration) - cue.from, volume: cue.volume, sound: info.audio, captions: cue.captions });
    }
    media.push(item);
    screen = item;
  };

  for (const [n, line] of script.lines.entries()) {
    onProgress?.(n, script.lines.length);
    const voice = script.cast[line.speaker].voice;
    const { groups, trailing } = groupLine(line, voice);
    let placed = null; // where an @at puts this line
    for (const cue of line.cues || []) {
      if (cue.type === "at") placed = (screen ? screen.at : 0) + S(cue.t);
      else await applyCue(cue);
    }
    const overlap = S((line.items.find((it) => it.type === "overlap")?.ms ?? 0) / 1000);
    let lineStart = placed ?? (nexts.length ? nexts.shift() : n === 0 ? Math.max(cursor, lead) : cursor + gap - overlap);
    // Nobody talks over themselves.
    const earliest = Math.max(0, free[line.speaker] ?? 0);
    if (lineStart < earliest) {
      if (placed != null) notes.push(`line ${line.num}: ${line.speaker} is still speaking at that time, so the line starts ${sec(earliest - lineStart).toFixed(1)} s later`);
      lineStart = earliest;
    }
    nexts = nexts.filter((t) => t >= lineStart);
    let pos = lineStart;
    const words = [];
    const pending = []; // marks that fall before the line's first clip
    for (const g of groups) {
      if (g.silence != null) {
        pos += S(g.silence / 1000);
        continue;
      }
      // What is sent to the speech server; captions keep the written words.
      const written = g.parts.join(" ");
      const text = applyRules(written, say);
      const key = takes ? takes.key(voice, g.tone, text) : null;
      const take = takes ? takes.get(key, scriptSeed) : { seed: script.settings.seed ?? null, locked: false, takes: [] };
      const pcm = await speech.synth(text, voice, g.tone, take.seed);
      const timed = await aligner.align(g.words, pcm);
      const at = sec(pos);
      clipList.push({ key, line: n, speaker: line.speaker, voice, tone: g.tone, text, words: g.words.join(" "), respelled: text !== written, level: speechLevel(pcm),
        range: [g.first, g.last], source: formatItems(line.items.slice(g.first, g.last + 1).filter((it) => it.type !== "tone")), start: at, end: at + sec(pcm.length), ...take });
      for (const m of g.marks) {
        // The next line comes in on the word after the mark, as it was really spoken.
        if (m.type === "next") nexts.push(pos + S(timed[m.word].start));
        else pending.push({ mark: m, t: at + timed[m.word].start });
      }
      for (const w of timed) words.push({ text: w.text, start: at + w.start, end: at + w.end });
      clips.push({ at: pos, pcm, speaker: line.speaker });
      pos += pcm.length;
    }
    free[line.speaker] = pos;
    cursor = Math.max(cursor, pos);
    if (!words.length) continue;
    for (const p of pending) if (p.mark.type === "gesture") gestures.push({ speaker: line.speaker, t: p.t, kind: p.mark.kind });
    for (const m of trailing) if (m.type === "gesture") gestures.push({ speaker: line.speaker, t: sec(pos), kind: m.kind });
    if (!gallery) {
      // The picture changes to the speaker a moment before the voice starts.
      const cutT = Math.max(0, sec(lineStart) - Math.min(0.12, Math.max(0, sec(gap)) / 2));
      shots.push({ t: shots.length ? cutT : 0, mode, focus: line.speaker });
      for (const p of pending) shotAt(Math.max(p.t - 0.05, cutT), p.mark, line.speaker);
      for (const m of trailing) if (m.type !== "next") shotAt(sec(pos), m, line.speaker);
    }
    utterances.push({
      speaker: line.speaker,
      start: sec(lineStart),
      end: sec(pos),
      text: words.map((w) => w.text).join(" "),
      pages: paginate(words, gallery ? 34 : 44),
    });
  }
  for (const cue of script.tailCues || []) await applyCue(cue);
  onProgress?.(script.lines.length, script.lines.length);

  const total = cursor + tail;
  const frames = Math.ceil((total / SAMPLE_RATE) * fps);
  utterances.sort((a, b) => a.start - b.start);
  shots.sort((a, b) => a.t - b.t);
  if (gallery) shots.push({ t: 0, mode: "gallery", focus: script.castOrder[0], show: [...script.castOrder] });
  // Who is in each picture. A split shows the one the shot is on and whoever
  // spoke last before it (at the very start, whoever speaks next), in cast
  // order, so that a pair trading lines does not swap places.
  for (const shot of shots) {
    if (shot.show) continue;
    const other = (list) => list.find((u) => u.speaker !== shot.focus)?.speaker;
    const partner = shot.mode === "split" ? other(utterances.filter((u) => u.start <= shot.t + 0.5).reverse()) ?? other(utterances) : null;
    shot.show = [shot.focus, ...(partner ? [partner] : [])].sort((x, y) => script.castOrder.indexOf(x) - script.castOrder.indexOf(y));
  }

  // Each character's speech on a track of its own, for its own mouth.
  const tracks = {};
  for (const c of clips) (tracks[c.speaker] ||= new Int16Array(total)).set(c.pcm.subarray(0, Math.max(0, total - c.at)), c.at);
  const voices = {};
  for (const [id, track] of Object.entries(tracks)) voices[id] = analyse(track, frames, fps);

  const mix = new Float32Array(total);
  for (const track of Object.values(tracks)) for (let i = 0; i < total; i++) mix[i] += track[i];

  // The screen: each thing stays up until its own end, the next thing, or the
  // end of the film. A video's sound goes under the voices, turned down while
  // anybody is speaking.
  const screenCaptions = [];
  if (media.length) {
    const duck = Math.min(100, script.settings.duck ?? 35) / 100;
    // 1 while somebody speaks (and a moment either side), else 0, per sample.
    const speaking = new Uint8Array(total);
    for (const u of utterances) speaking.fill(1, Math.max(0, S(u.start - 0.12)), Math.min(total, S(u.end + 0.2)));
    const ease = 1 - Math.exp(-1 / (0.09 * SAMPLE_RATE));
    for (const [i, item] of media.entries()) {
      const end = Math.min(total, media[i + 1]?.at ?? total, item.length != null ? item.at + S(item.length) : total);
      item.start = sec(item.at);
      item.end = sec(end);
      if (item.kind !== "video") continue;
      const seconds = sec(end - item.at);
      if (!(seconds > 0)) continue;
      const sound = item.sound && item.volume > 0 ? await mediaSound(item.file, item.from, seconds, ffmpeg) : null;
      if (sound) {
        const volume = item.volume / 100;
        let gain = speaking[item.at] ? duck : 1;
        for (let i2 = 0, n2 = Math.min(sound.length, end - item.at); i2 < n2; i2++) {
          gain += ((speaking[item.at + i2] ? duck : 1) - gain) * ease;
          mix[item.at + i2] += sound[i2] * volume * gain;
        }
      }
      const said = await movieCaptions({ file: item.file, captions: item.captions, from: item.from, seconds, pcm: sound, aligner, scriptDir });
      if (said.note) notes.push(`line ${item.num}: ${item.src}: ${said.note}`);
      for (const c of said.cues) screenCaptions.push({ start: item.start + c.start, end: item.start + c.end, text: c.text });
    }
  }
  const pcm = new Int16Array(total);
  for (let i = 0; i < total; i++) pcm[i] = Math.max(-32768, Math.min(32767, Math.round(mix[i])));

  return {
    pcm,
    timeline: {
      title: script.title,
      scene: script.scene || "talk",
      fps,
      frames,
      duration: sec(total),
      seed: scriptSeed,
      clips: clipList,
      cast: script.castOrder.map((id) => script.cast[id]),
      utterances,
      shots,
      media: media.map(({ at, sound, captions, ...item }) => item),
      screenCaptions,
      gestures: gallery ? gestures : [],
      notes,
      voices,
    },
  };
}
