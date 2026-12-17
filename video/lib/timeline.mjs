// Turns a parsed script into everything the stage needs to draw any frame:
// one audio track, when each word is spoken, which shot is on screen, and the
// loudness figures that move each avatar's mouth.

import { applyRules, normalizeRules } from "./pronounce.mjs";
import { formatItems } from "./script.mjs";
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
    } else {
      marks.push(it);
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

// takes: a Takes (lib/takes.mjs) choosing each clip's seed, or nothing for the defaults.
// rules: pronunciation rules (lib/pronounce.mjs); the script's own @say lines come first.
export async function buildTimeline(script, { speech, aligner, fps, takes, rules = [], onProgress }) {
  const scriptSeed = script.settings.seed ?? 1;
  const say = normalizeRules([...rules, ...(script.say || [])]); // a later rule for the same word wins
  takes?.begin();
  const clipList = []; // what the studio shows: one entry per speech request
  const gap = Math.round(((script.settings.gap ?? 300) / 1000) * SAMPLE_RATE);
  const lead = Math.round(((script.settings.lead ?? 700) / 1000) * SAMPLE_RATE);
  const tail = Math.round(((script.settings.tail ?? 1000) / 1000) * SAMPLE_RATE);
  const clips = []; // { at, pcm }
  const utterances = [];
  const shots = [];
  let mode = "solo";
  let cursor = lead;

  const shotAt = (t, mark, speaker) => {
    if (mark.type === "shot") {
      mode = mark.mode;
      shots.push({ t, mode, focus: speaker });
    } else {
      mode = "solo";
      shots.push({ t, mode, focus: mark.target });
    }
  };

  for (const [n, line] of script.lines.entries()) {
    onProgress?.(n, script.lines.length);
    const voice = script.cast[line.speaker].voice;
    const { groups, trailing } = groupLine(line, voice);
    if (n > 0) cursor += gap;
    const lineStart = cursor;
    const words = [];
    const pending = []; // marks that fall before the line's first clip
    for (const g of groups) {
      if (g.silence != null) {
        cursor += Math.round((g.silence / 1000) * SAMPLE_RATE);
        continue;
      }
      // What is sent to the speech server; captions keep the written words.
      const written = g.parts.join(" ");
      const text = applyRules(written, say);
      const key = takes ? takes.key(voice, g.tone, text) : null;
      const take = takes ? takes.get(key, scriptSeed) : { seed: script.settings.seed ?? null, locked: false, takes: [] };
      const pcm = await speech.synth(text, voice, g.tone, take.seed);
      const timed = await aligner.align(g.words, pcm);
      const at = sec(cursor);
      clipList.push({ key, line: n, speaker: line.speaker, voice, tone: g.tone, text, words: g.words.join(" "), respelled: text !== written, level: speechLevel(pcm),
        range: [g.first, g.last], source: formatItems(line.items.slice(g.first, g.last + 1).filter((it) => it.type !== "tone")), start: at, end: at + sec(pcm.length), ...take });
      for (const m of g.marks) pending.push({ mark: m, t: at + timed[m.word].start });
      for (const w of timed) words.push({ text: w.text, start: at + w.start, end: at + w.end });
      clips.push({ at: cursor, pcm });
      cursor += pcm.length;
    }
    if (!words.length) continue;
    // The picture changes to the speaker a moment before the voice starts.
    const cutT = Math.max(0, sec(lineStart) - Math.min(0.12, sec(gap) / 2));
    shots.push({ t: shots.length ? cutT : 0, mode, focus: line.speaker });
    for (const p of pending) shotAt(Math.max(p.t - 0.05, cutT), p.mark, line.speaker);
    for (const m of trailing) shotAt(sec(cursor), m, line.speaker);
    utterances.push({
      speaker: line.speaker,
      start: sec(lineStart),
      end: sec(cursor),
      text: words.map((w) => w.text).join(" "),
      pages: paginate(words),
    });
  }
  onProgress?.(script.lines.length, script.lines.length);

  const total = cursor + tail;
  const pcm = new Int16Array(total);
  for (const c of clips) pcm.set(c.pcm, c.at);
  const frames = Math.ceil((total / SAMPLE_RATE) * fps);
  shots.sort((a, b) => a.t - b.t);
  // Who is in each picture. A split shows the one the shot is on and whoever
  // spoke last before it (at the very start, whoever speaks next), in cast
  // order, so that a pair trading lines does not swap places.
  for (const shot of shots) {
    const other = (list) => list.find((u) => u.speaker !== shot.focus)?.speaker;
    const partner = shot.mode === "split" ? other(utterances.filter((u) => u.start <= shot.t + 0.5).reverse()) ?? other(utterances) : null;
    shot.show = [shot.focus, ...(partner ? [partner] : [])].sort((x, y) => script.castOrder.indexOf(x) - script.castOrder.indexOf(y));
  }

  return {
    pcm,
    timeline: {
      title: script.title,
      fps,
      frames,
      duration: sec(total),
      seed: scriptSeed,
      clips: clipList,
      cast: script.castOrder.map((id) => script.cast[id]),
      utterances,
      shots,
      audio: analyse(pcm, frames, fps),
    },
  };
}
