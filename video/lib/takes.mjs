// Takes: which reading of each speech clip the video uses.
//
// The speech model is uneven: the same words come out well with one seed and
// badly with another. Every clip therefore has a seed. By default it follows
// from the script's seed and the clip's words; the studio can re-roll it (a new
// random seed) and lock the one that sounds right. The choices are kept beside
// the script, in <script>.takes.json, and `render` honours them.

import { createHash } from "node:crypto";
import { readFile, rename, writeFile } from "node:fs/promises";

export const takesPath = (scriptPath) => scriptPath.replace(/\.[^./\\]+$/, "") + ".takes.json";

export class Takes {
  static async load(scriptPath) {
    const t = new Takes(takesPath(scriptPath));
    try {
      const data = JSON.parse(await readFile(t.path, "utf8"));
      if (data && typeof data.clips === "object") t.clips = data.clips;
    } catch (err) {
      if (err.code !== "ENOENT") throw new Error(`cannot read ${t.path}: ${err.message}`);
    }
    return t;
  }

  constructor(path) {
    this.path = path;
    this.clips = {}; // key -> { seed, locked, takes: [seed, ...] }
    this.seen = new Map();
  }

  // Call before each pass over the script: keys count repeats in order.
  begin() {
    this.seen = new Map();
  }

  // A clip's key survives edits elsewhere in the script: it is its voice, tone
  // and words, plus a count when the same clip occurs again.
  key(voice, tone, text) {
    const base = createHash("sha256").update(JSON.stringify([voice, tone, text])).digest("hex").slice(0, 12);
    const n = this.seen.get(base) || 0;
    this.seen.set(base, n + 1);
    return n ? `${base}-${n}` : base;
  }

  get(key, scriptSeed) {
    const c = this.clips[key];
    if (c) return { seed: c.seed, locked: !!c.locked, takes: c.takes?.length ? c.takes : [c.seed] };
    const seed = createHash("sha256").update(`${scriptSeed}:${key}`).digest().readUInt32LE(0) >>> 1;
    return { seed, locked: false, takes: [seed] };
  }

  set(key, scriptSeed, change) {
    const cur = this.get(key, scriptSeed);
    const next = { ...cur, ...change };
    if (!next.takes.includes(next.seed)) next.takes = [...next.takes, next.seed];
    this.clips[key] = next;
  }

  async save() {
    const tmp = this.path + ".tmp";
    await writeFile(tmp, JSON.stringify({ version: 1, clips: this.clips }, null, 1) + "\n");
    await rename(tmp, this.path);
  }
}
