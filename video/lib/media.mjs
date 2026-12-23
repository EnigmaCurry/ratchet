// What plays on the gallery's screen: videos and pictures. ffprobe measures
// them, ffmpeg decodes a video's sound for the mix and its pictures for the
// renderer, and a video's own dialogue is read from a subtitle file beside it
// or heard by the transcription server.

import { spawn } from "node:child_process";
import { readFile, stat } from "node:fs/promises";
import { extname, resolve } from "node:path";
import { SAMPLE_RATE } from "./tts.mjs";

const PICTURES = [".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".avif"];
export const MEDIA_TYPES = {
  ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif", ".svg": "image/svg+xml", ".avif": "image/avif",
  ".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".mkv": "video/x-matroska",
};
export const isPicture = (file) => PICTURES.includes(extname(file).toLowerCase());

// A stray LD_LIBRARY_PATH (common on NixOS) makes ffmpeg load mismatched libraries.
const childEnv = () => {
  const env = { ...process.env };
  delete env.LD_LIBRARY_PATH;
  return env;
};

// Run a program and collect what it prints. binary: the output is a Buffer.
function run(bin, args, { binary = false } = {}) {
  return new Promise((ok, bad) => {
    const child = spawn(bin, args, { env: childEnv(), stdio: ["ignore", "pipe", "pipe"] });
    const out = [];
    let err = "";
    child.stdout.on("data", (d) => out.push(d));
    child.stderr.on("data", (d) => (err = (err + d).slice(-2000)));
    child.on("error", (e) => bad(new Error(`cannot run ${bin} (${e.code || e.message}); install ffmpeg, or set FFMPEG to the binary`)));
    child.on("close", (code) => {
      if (code !== 0) return bad(new Error(`${bin} failed: ${err.trim().split("\n").slice(-3).join(" ") || "exit " + code}`));
      const all = Buffer.concat(out);
      ok(binary ? all : all.toString());
    });
  });
}

// ffprobe lives beside ffmpeg under the same name with "probe" for "mpeg".
const probeBin = (ffmpeg) => (ffmpeg || "ffmpeg").replace(/ffmpeg(?=[^/\\]*$)/, "ffprobe");

// { duration (seconds), audio (has a sound track), width, height } of a video.
export async function probe(file, ffmpeg) {
  const info = JSON.parse(await run(probeBin(ffmpeg), ["-v", "error", "-print_format", "json", "-show_format", "-show_streams", file]));
  const video = (info.streams || []).find((s) => s.codec_type === "video");
  if (!video) throw new Error(`${file} has no pictures in it`);
  const duration = Number(info.format?.duration) || Number(video.duration) || 0;
  if (!(duration > 0)) throw new Error(`cannot tell how long ${file} is`);
  return { duration, audio: (info.streams || []).some((s) => s.codec_type === "audio"), width: video.width, height: video.height };
}

// A stretch of a video's sound as Int16Array, mono, at the film's sample rate.
export async function decodeAudio(file, from, seconds, ffmpeg) {
  const buf = await run(
    ffmpeg || "ffmpeg",
    ["-v", "error", "-ss", String(from), "-t", String(seconds), "-i", file, "-vn", "-ac", "1", "-ar", String(SAMPLE_RATE), "-f", "s16le", "-"],
    { binary: true }
  );
  return new Int16Array(buf.buffer, buf.byteOffset, buf.length >> 1).slice();
}

// A stretch of a video as numbered JPEG files in dir, one per film frame,
// each big enough to cover a box of width by height pixels.
export async function extractFrames(file, dir, { from, seconds, fps, width, height }, ffmpeg) {
  await run(ffmpeg || "ffmpeg", [
    "-v", "error", "-ss", String(from), "-t", String(seconds), "-i", file, "-an",
    "-vf", `fps=${fps},scale=${width}:${height}:force_original_aspect_ratio=increase:force_divisible_by=2`,
    "-q:v", "3", "-start_number", "0", resolve(dir, "%06d.jpg"),
  ]);
}

// Subtitles as [{ start, end, text }], from the text of an .srt or .vtt file.
export function parseSubtitles(text) {
  const cues = [];
  const stamp = (s) => {
    const m = /^(?:(\d+):)?(\d+):(\d+)[.,](\d+)$/.exec(s);
    return m ? Number(m[1] || 0) * 3600 + Number(m[2]) * 60 + Number(m[3]) + Number("0." + m[4]) : null;
  };
  for (const block of text.replace(/^﻿/, "").split(/\r?\n\s*\r?\n/)) {
    const rows = block.split(/\r?\n/).map((r) => r.trim()).filter(Boolean);
    const i = rows.findIndex((r) => r.includes("-->"));
    if (i < 0) continue;
    const [a, b] = rows[i].split("-->").map((p) => p.trim().split(/\s+/)[0]);
    const start = stamp(a);
    const end = stamp(b);
    const said = rows.slice(i + 1).join(" ").replace(/<[^>]*>|\{\\[^}]*\}/g, "").replace(/\s+/g, " ").trim();
    if (start != null && end != null && end > start && said) cues.push({ start, end, text: said });
  }
  return cues.sort((x, y) => x.start - y.start);
}

// Heard words gathered into lines short enough to read at a glance.
export function captionWords(words, maxChars = 38) {
  const cues = [];
  let cur = null;
  for (const w of words) {
    if (!w.text) continue;
    const prev = cur?.words[cur.words.length - 1];
    const full = cur && cur.text.length + w.text.length + 1 > maxChars;
    const sentence = prev && /[.!?…]["')]?$/.test(prev.text) && cur.text.length >= 12;
    if (!cur || full || sentence || w.start - prev.end > 0.7) {
      cur = { start: w.start, end: w.end, text: w.text, words: [w] };
      cues.push(cur);
    } else {
      cur.text += " " + w.text;
      cur.end = w.end;
      cur.words.push(w);
    }
  }
  // A line stays up a little after it is said, but never into the next one.
  return cues.map((c, i) => ({ start: c.start, end: Math.min(Math.max(c.end + 0.4, c.start + 0.9), cues[i + 1]?.start ?? Infinity), text: c.text }));
}

// What is said in a video's sound: the words the transcription server hears,
// asked for in stretches of about half a minute, each ending where it is quiet.
async function hearAll(pcm, aligner) {
  const words = [];
  const slice = SAMPLE_RATE / 20; // 50 ms
  for (let at = 0; at < pcm.length; ) {
    let end = Math.min(pcm.length, at + 30 * SAMPLE_RATE);
    if (end < pcm.length) {
      let quietest = Infinity;
      for (let i = at + 20 * SAMPLE_RATE; i + slice <= at + 30 * SAMPLE_RATE; i += slice) {
        let e = 0;
        for (let j = i; j < i + slice; j++) e += pcm[j] * pcm[j];
        if (e < quietest) [quietest, end] = [e, i + slice / 2];
      }
    }
    const heard = await aligner.hear(pcm.subarray(at, end));
    if (!heard) return null;
    for (const w of heard) words.push({ text: w.text, start: w.start + at / SAMPLE_RATE, end: w.end + at / SAMPLE_RATE });
    at = end;
  }
  return words;
}

// The dialogue of a video on the screen as [{ start, end, text }], in seconds
// from where the video starts playing. captions: "off", "auto" (a .srt or
// .vtt file beside the video, else what the transcription server hears in
// pcm, the sound that will be played) or a subtitle file.
export async function movieCaptions({ file, captions, from, seconds, pcm, aligner, scriptDir }) {
  if (captions === "off") return { cues: [] };
  const within = (cues) => cues.map((c) => ({ ...c, start: c.start - from, end: c.end - from })).filter((c) => c.end > 0 && c.start < seconds).map((c) => ({ ...c, start: Math.max(0, c.start), end: Math.min(seconds, c.end) }));
  const named = captions !== "auto";
  const candidates = named ? [resolve(scriptDir, captions)] : [".srt", ".vtt"].map((ext) => file.replace(/\.[^./\\]+$/, "") + ext);
  for (const path of candidates) {
    try {
      return { cues: within(parseSubtitles(await readFile(path, "utf8"))), source: path };
    } catch (err) {
      if (named) throw new Error(`cannot read the captions file ${path}: ${err.message}`);
    }
  }
  if (!pcm?.length) return { cues: [] };
  try {
    const words = await hearAll(pcm, aligner);
    if (!words) return { cues: [], note: "no transcription server (STT_URL) and no .srt file beside it, so its dialogue has no captions" };
    return { cues: captionWords(words).filter((c) => c.start < seconds), source: "heard" };
  } catch (err) {
    return { cues: [], note: `its dialogue could not be transcribed (${err.cause?.message || err.message})` };
  }
}

// The file a script names, which must exist. Paths are relative to the script.
export async function findMedia(src, scriptDir, num) {
  const file = resolve(scriptDir, src);
  try {
    if (!(await stat(file)).isFile()) throw new Error("not a file");
  } catch {
    throw new Error(`line ${num}: there is no file ${file}`);
  }
  if (!MEDIA_TYPES[extname(file).toLowerCase()]) throw new Error(`line ${num}: ${src} is not a kind of picture or video this tool knows (${Object.keys(MEDIA_TYPES).join(" ")})`);
  return file;
}
