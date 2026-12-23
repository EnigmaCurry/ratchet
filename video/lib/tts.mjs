// Speech synthesis for avatar videos: Caramel and Phonon, the two servers
// Ratchet itself speaks through. Every clip comes back as 48 kHz mono Int16
// and is cached on disk, so rendering a script again costs no synthesis.

import { createHash } from "node:crypto";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { resolveBase } from "./tunnel.mjs";

export const SAMPLE_RATE = 48000;
export const CARAMEL_PAUSES = [200, 500, 900]; // the only <p:N> tags Caramel understands

export const isCaramel = (voice) => /^caramel-/i.test(voice);

function resample(pcm, from) {
  if (from === SAMPLE_RATE) return pcm;
  const n = Math.floor((pcm.length * SAMPLE_RATE) / from);
  const out = new Int16Array(n);
  for (let i = 0; i < n; i++) {
    const x = (i * from) / SAMPLE_RATE;
    const j = Math.floor(x);
    const a = pcm[j] || 0;
    const b = pcm[Math.min(j + 1, pcm.length - 1)] || 0;
    out[i] = a + (b - a) * (x - j);
  }
  return out;
}

async function post(url, body, key) {
  let res;
  try {
    res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...(key ? { Authorization: `Bearer ${key}` } : {}) },
      body: JSON.stringify(body),
    });
  } catch (err) {
    throw new Error(`cannot reach the speech server at ${url}: ${err.cause?.message || err.message}`);
  }
  if (!res.ok) throw new Error(`speech server returned ${res.status}: ${(await res.text()).slice(0, 300)}`);
  const buf = Buffer.from(await res.arrayBuffer());
  const rate = Number(res.headers.get("x-sample-rate")) || 0;
  return { pcm: new Int16Array(buf.buffer, buf.byteOffset, buf.length >> 1).slice(), rate };
}

// In a Ratchet Pod whose settings allow speech, Ratchet keeps a relay to its
// own text-to-speech on the Pod's loopback and writes its address here
// (internal/server/pod_speech.go). It takes any voice the server has, and a
// tone for the Caramel ones, but no seed.
export const RELAY_INFO_PATH = "/workspace/.ratchet/speech.json";

export async function relayBase(path) {
  try {
    path ||= RELAY_INFO_PATH;
    return String(JSON.parse(await readFile(path, "utf8")).url || "").replace(/\/+$/, "");
  } catch {
    return "";
  }
}

// The voices on offer, from Ratchet's relay or a server that lists them the same way.
export async function listVoices(env) {
  const base = env.PHONON_URL || env.RATCHET_TTS_BASE_URL;
  const root = base ? await resolveBase(base, "8892", "/v1") : await relayBase(env.RATCHET_SPEECH_INFO);
  if (!root) throw new Error("no speech server to ask: set PHONON_URL, or in a Ratchet Pod switch on 'Allow speech from this Pod'");
  // Ratchet's relay lists them at /voices; a Phonon server at /audio/voices.
  let res;
  let path = "/voices";
  try {
    res = await fetch(root + path);
    if (res.status === 404) res = await fetch(root + (path = "/audio/voices"));
  } catch (err) {
    throw new Error(`cannot reach the speech server at ${root}: ${err.cause?.message || err.message}`);
  }
  if (!res.ok) throw new Error(`${root}${path} returned ${res.status}: ${(await res.text()).slice(0, 200)}`);
  const data = await res.json();
  return { voices: data.voices || [], defaultVoice: data.default_voice || "" };
}

export class Speech {
  constructor({ env, cacheDir }) {
    this.env = env;
    this.cacheDir = join(cacheDir, "tts");
    this.made = 0;
    this.cached = 0;
  }

  // Returns Int16Array, 48 kHz mono. The seed picks the reading: on Caramel the
  // same seed gives the same audio. Phonon is not sent it, but a new seed still
  // asks again rather than answering from the cache.
  async synth(text, voice, tone, seed = null) {
    const request = { text, voice, tone: isCaramel(voice) ? tone : "", seed };
    const key = createHash("sha256").update(JSON.stringify(request)).digest("hex").slice(0, 32);
    const file = join(this.cacheDir, key + ".pcm");
    try {
      const buf = await readFile(file);
      this.cached++;
      return new Int16Array(buf.buffer, buf.byteOffset, buf.length >> 1).slice();
    } catch {
      /* not cached */
    }
    let pcm;
    const direct = isCaramel(voice) ? this.env.CARAMEL_URL || this.env.RATCHET_CARAMEL_BASE_URL : this.env.PHONON_URL || this.env.RATCHET_TTS_BASE_URL;
    const relay = direct ? "" : await relayBase(this.env.RATCHET_SPEECH_INFO);
    if (relay) {
      // Through Ratchet. It has no seed to give: a new take is simply asked for again.
      const r = await post(relay + "/audio/speech", { input: text, voice, tone, response_format: "pcm" });
      pcm = resample(r.pcm, r.rate || 24000);
    } else if (isCaramel(voice)) {
      const base = this.env.CARAMEL_URL || this.env.RATCHET_CARAMEL_BASE_URL;
      const apiKey = this.env.CARAMEL_API_KEY || this.env.RATCHET_CARAMEL_API_KEY;
      if (!base) throw new Error("CARAMEL_URL is not set (the Caramel server address, e.g. http://host:port), and this is not a Ratchet Pod that allows speech");
      if (!apiKey) throw new Error("CARAMEL_API_KEY is not set");
      const body = { input: text, voice, tone, response_format: "pcm" };
      if (seed != null) body.seed = seed;
      const root = (await resolveBase(base, "63983", "")).replace(/\/v1$/, "");
      pcm = (await post(root + "/v1/audio/speech", body, apiKey)).pcm;
    } else {
      const base = this.env.PHONON_URL || this.env.RATCHET_TTS_BASE_URL;
      if (!base) throw new Error(`no speech server for voice '${voice}': set PHONON_URL, or in a Ratchet Pod switch on 'Allow speech from this Pod' in the Pod's settings`);
      const root = await resolveBase(base, "8892", "/v1");
      const r = await post(root + "/audio/speech", { model: "tts-1", input: text, voice, response_format: "pcm" }, this.env.PHONON_API_KEY);
      pcm = resample(r.pcm, r.rate || 24000);
    }
    await mkdir(this.cacheDir, { recursive: true });
    await writeFile(file, Buffer.from(pcm.buffer, pcm.byteOffset, pcm.byteLength));
    this.made++;
    return pcm;
  }
}

export function wavBytes(pcm) {
  const head = Buffer.alloc(44);
  const size = pcm.length * 2;
  head.write("RIFF", 0);
  head.writeUInt32LE(36 + size, 4);
  head.write("WAVEfmt ", 8);
  head.writeUInt32LE(16, 16);
  head.writeUInt16LE(1, 20);
  head.writeUInt16LE(1, 22);
  head.writeUInt32LE(SAMPLE_RATE, 24);
  head.writeUInt32LE(SAMPLE_RATE * 2, 28);
  head.writeUInt16LE(2, 32);
  head.writeUInt16LE(16, 34);
  head.write("data", 36);
  head.writeUInt32LE(size, 40);
  return Buffer.concat([head, Buffer.from(pcm.buffer, pcm.byteOffset, size)]);
}

// How loud the speech in a take is, in dB below full scale: the level of its
// loudest third, in 50 ms slices, so that pauses do not count. The Caramel
// voices sometimes drop to a whisper for a whole take; those read 5 dB or
// more under a normal one.
export function speechLevel(pcm) {
  const size = SAMPLE_RATE / 20;
  const slices = [];
  for (let i = 0; i + size <= pcm.length; i += size) {
    let sum = 0;
    for (let j = i; j < i + size; j++) sum += (pcm[j] / 32768) ** 2;
    slices.push(Math.sqrt(sum / size));
  }
  if (!slices.length) return -100;
  slices.sort((a, b) => b - a);
  const top = slices.slice(0, Math.max(1, Math.floor(slices.length / 3)));
  return Math.round(200 * Math.log10(top.reduce((a, b) => a + b, 0) / top.length || 1e-5)) / 10;
}
