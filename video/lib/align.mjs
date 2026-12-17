// Word timing for karaoke captions.
//
// Neither speech server says when each word is spoken. So each clip is sent to
// Ratchet's transcription sidecar, which returns the words it heard with times,
// and those are matched to the words of the script. Words the recogniser
// misheard are placed between their correctly heard neighbours. With no sidecar
// (or a poor match) timing is estimated from where the clip is loud.

import { createHash } from "node:crypto";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { SAMPLE_RATE, wavBytes } from "./tts.mjs";
import { resolveBase } from "./tunnel.mjs";

const norm = (w) => w.toLowerCase().normalize("NFKD").replace(/[^a-z0-9]/g, "");
const weight = (w) => Math.max(1, norm(w).length) + (/[.!?…]$/.test(w) ? 4 : /[,;:—–]$/.test(w) ? 2 : 0);

// Estimate: spread the words over the voiced part of the clip by their length.
export function estimateWords(words, pcm) {
  const frame = SAMPLE_RATE / 50; // 20 ms
  const cum = [0];
  let hang = 0;
  let seen = false;
  for (let i = 0; i + frame <= pcm.length; i += frame) {
    let e = 0;
    for (let j = i; j < i + frame; j++) e += (pcm[j] / 32768) ** 2;
    const voiced = Math.sqrt(e / frame) > 0.012;
    if (voiced) {
      seen = true;
      hang = 3;
    } else if (hang > 0) hang--;
    cum.push(cum[cum.length - 1] + (!seen ? 0 : voiced || hang > 0 ? 1 : 0.12));
  }
  const total = cum[cum.length - 1] || 1;
  // When the voiced time reaches a fraction of its total: the last moment it
  // still equals it (a word's start) or the first moment it does (its end).
  const timeAt = (frac, last) => {
    const want = frac * total;
    let lo = 0;
    let hi = cum.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (last ? cum[mid] <= want : cum[mid] < want) lo = mid + 1;
      else hi = mid;
    }
    return (last ? Math.max(0, lo - 1) : lo) / 50;
  };
  const weights = words.map(weight);
  const sum = weights.reduce((a, b) => a + b, 0) || 1;
  let acc = 0;
  return words.map((text, i) => {
    const start = timeAt(acc / sum, true);
    acc += weights[i];
    return { text, start, end: Math.max(start, timeAt(acc / sum)) };
  });
}

// Match script words to heard words (longest common subsequence), then fill in.
export function matchWords(words, heard, duration) {
  const a = words.map(norm);
  const b = heard.map((h) => norm(h.text));
  const n = a.length;
  const m = b.length;
  const dp = Array.from({ length: n + 1 }, () => new Uint16Array(m + 1));
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      dp[i][j] = a[i] && a[i] === b[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1]);
    }
  }
  const pair = new Array(n).fill(-1);
  for (let i = 0, j = 0; i < n && j < m; ) {
    if (a[i] && a[i] === b[j]) pair[i++] = j++;
    else if (dp[i + 1][j] >= dp[i][j + 1]) i++;
    else j++;
  }
  const matched = pair.filter((j) => j >= 0).length;
  const out = words.map((text, i) => (pair[i] >= 0 ? { text, start: heard[pair[i]].start, end: heard[pair[i]].end } : { text }));

  for (let i = 0; i < n; ) {
    if (pair[i] >= 0) {
      i++;
      continue;
    }
    let k = i;
    while (k < n && pair[k] < 0) k++;
    // Unmatched run i..k-1, between heard words jPrev and jNext.
    const jPrev = i > 0 ? pair[i - 1] : -1;
    const jNext = k < n ? pair[k] : m;
    let t0 = jPrev >= 0 ? heard[jPrev].end : 0;
    let t1 = jNext < m ? heard[jNext].start : duration;
    if (jNext - jPrev > 1) {
      // The recogniser heard something else here: use the time it took.
      t0 = Math.max(t0, heard[jPrev + 1].start);
      t1 = Math.min(t1, heard[jNext - 1].end);
    }
    if (t1 < t0) t1 = t0;
    const weights = words.slice(i, k).map(weight);
    const sum = weights.reduce((x, y) => x + y, 0);
    let acc = 0;
    for (let x = i; x < k; x++) {
      out[x].start = t0 + ((t1 - t0) * acc) / sum;
      acc += weights[x - i];
      out[x].end = t0 + ((t1 - t0) * acc) / sum;
    }
    i = k;
  }
  let prev = 0;
  for (const w of out) {
    w.start = Math.max(prev, Math.min(w.start, duration));
    w.end = Math.max(w.start, Math.min(w.end, duration));
    prev = w.start;
  }
  return { words: out, matched };
}

export class Aligner {
  constructor({ env, cacheDir, enabled = true }) {
    this.url = enabled ? env.STT_URL || "" : "";
    this.key = env.STT_API_KEY || "";
    this.cacheDir = join(cacheDir, "align");
    this.aligned = 0;
    this.estimated = 0;
    this.warned = false;
  }

  // What the transcription server heard in a clip: from the cache, else by
  // asking it. null when it is not cached and there is no server to ask.
  async hear(pcm) {
    const wav = wavBytes(pcm);
    const file = join(this.cacheDir, createHash("sha256").update(wav).digest("hex").slice(0, 32) + ".json");
    try {
      return JSON.parse(await readFile(file, "utf8"));
    } catch {
      /* not cached */
    }
    if (!this.url) return null;
    const base = await resolveBase(this.url, "8091", "/v1");
    const form = new FormData();
    form.set("file", new Blob([wav], { type: "audio/wav" }), "clip.wav");
    form.set("response_format", "verbose_json");
    form.set("language", "en");
    form.set("transcript_mode", "verbatim");
    const res = await fetch(base + "/audio/transcriptions", {
      method: "POST",
      body: form,
      headers: this.key ? { Authorization: `Bearer ${this.key}` } : {},
    });
    if (!res.ok) throw new Error(`transcription server returned ${res.status}: ${(await res.text()).slice(0, 200)}`);
    const heard = ((await res.json()).words || [])
      .filter((w) => Array.isArray(w.timestamp) && w.timestamp[0] != null)
      .map((w) => ({ text: String(w.text || "").trim(), start: w.timestamp[0], end: w.timestamp[1] ?? w.timestamp[0] }));
    await mkdir(this.cacheDir, { recursive: true });
    await writeFile(file, JSON.stringify(heard));
    return heard;
  }

  // words: the script's words for this clip. Returns [{text, start, end}] in seconds.
  async align(words, pcm) {
    const duration = pcm.length / SAMPLE_RATE;
    {
      try {
        const heard = await this.hear(pcm);
        const { words: out, matched } = heard ? matchWords(words, heard, duration) : { matched: -1 };
        if (matched >= Math.ceil(words.length * 0.5)) {
          this.aligned++;
          return out;
        }
      } catch (err) {
        if (!this.warned) console.warn(`  word timing: ${err.cause?.message || err.message}; estimating instead`);
        this.warned = true;
        this.url = "";
      }
    }
    this.estimated++;
    return estimateWords(words, pcm);
  }
}
