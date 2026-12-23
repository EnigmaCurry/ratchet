// The studio: a local web page for auditioning a script's speech clips before
// the video is rendered. It serves a live preview (the same stage the renderer
// films, played in real time with the audio), lets each clip be re-rolled or
// locked, and runs the final render.
//
// It listens on loopback only and has no login: reach it directly, through an
// SSH forward, or through Ratchet's Pod Preview.

import { randomInt } from "node:crypto";
import { createReadStream } from "node:fs";
import { mkdir, readFile, rename, stat, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { basename, dirname, extname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { Aligner } from "./align.mjs";
import { ACCOUNT_RULES_PATH, loadRules, saveRules } from "./pronounce.mjs";
import { render, serveStage } from "./render.mjs";
import { TONES, editLine, parseScript } from "./script.mjs";
import { Takes } from "./takes.mjs";
import { buildTimeline } from "./timeline.mjs";
import { SAMPLE_RATE, Speech, speechLevel, wavBytes } from "./tts.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const STUDIO_ROOT = resolve(here, "../studio");

export async function startStudio({ scriptPath, env, cacheDir, rulesPath, port, fps, align, out, renderOpts }) {
  scriptPath = resolve(scriptPath);
  out = resolve(out || join(here, "../out", basename(scriptPath, extname(scriptPath)) + ".mp4"));
  const speech = new Speech({ env, cacheDir });
  // Takes quieter than this are marked as whispers, and a re-roll tries to avoid them.
  const quietDb = Number.isFinite(Number(env.QUIET_DB)) && env.QUIET_DB ? Number(env.QUIET_DB) : -25;
  const aligner = new Aligner({ env, cacheDir, enabled: align });
  const takes = await Takes.load(scriptPath);

  const st = {
    version: 0, // goes up whenever the timeline changes
    timeline: null,
    pcm: null,
    scriptSeed: 1,
    source: "", // the script file's text at the last build
    rules: { rules: [], own: [], account: null }, // the pronunciation rules, as last read
    stamp: "", // the script's and that file's modification times at the last build
    building: { line: 0, of: 0 },
    error: "", // the last build's failure, e.g. a mistake in the script
    busy: new Map(), // clip key -> "rolling"
    clipErrors: new Map(),
    render: { state: "idle", done: 0, total: 0, error: "", version: 0, seconds: 0 },
  };

  // One thing at a time: speech requests and rebuilds queue up here.
  let queue = Promise.resolve();
  const enqueue = (job) => (queue = queue.then(job).catch((err) => (st.error = err.message)));

  const mtimes = async () => (await Promise.all([scriptPath, rulesPath, ACCOUNT_RULES_PATH].map((p) => stat(p).then((i) => i.mtimeMs, () => 0)))).join(":");

  async function rebuild() {
    st.stamp = await mtimes();
    st.source = await readFile(scriptPath, "utf8");
    const script = parseScript(st.source);
    st.rules = await loadRules(rulesPath);
    st.scriptSeed = script.settings.seed ?? 1;
    st.building = { line: 0, of: script.lines.length };
    const built = await buildTimeline(script, {
      speech,
      aligner,
      takes,
      rules: st.rules.rules,
      scriptDir: dirname(scriptPath),
      ffmpeg: env.FFMPEG,
      fps: fps ?? script.settings.fps ?? 30,
      onProgress: (line, of) => (st.building = { line, of }),
    });
    st.timeline = built.timeline;
    st.pcm = built.pcm;
    st.error = "";
    st.building = { line: 0, of: 0 };
    st.version++;
  }
  const clip = (key) => st.timeline?.clips.find((c) => c.key === key);

  const actions = {
    // A new reading of one clip. It becomes the chosen take; the old ones stay.
    roll({ key }) {
      const c = clip(key);
      if (!c) throw new Error("no such clip");
      if (c.locked) throw new Error("that clip is locked; unlock it to re-roll");
      if (st.busy.has(key)) return;
      st.busy.set(key, "rolling");
      st.clipErrors.delete(key);
      enqueue(async () => {
        try {
          // A take that comes out as a whisper is not worth hearing: try again,
          // a few times, and settle for the loudest.
          let seed = 0;
          let best = -Infinity;
          for (let tries = 0; tries < 4 && best < quietDb; tries++) {
            const s = randomInt(1, 2 ** 31 - 1);
            const level = speechLevel(await speech.synth(c.text, c.voice, c.tone, s));
            if (level > best) [seed, best] = [s, level];
          }
          takes.set(key, st.scriptSeed, { seed, locked: false });
          await takes.save();
          await rebuild();
        } catch (err) {
          st.clipErrors.set(key, err.message);
        } finally {
          st.busy.delete(key);
        }
      });
    },
    rollUnlocked() {
      for (const c of st.timeline?.clips || []) if (!c.locked) actions.roll({ key: c.key });
    },
    lock({ key, locked }) {
      if (!clip(key)) throw new Error("no such clip");
      enqueue(async () => {
        takes.set(key, st.scriptSeed, { locked: !!locked });
        await takes.save();
        await rebuild();
      });
    },
    lockAll({ locked }) {
      enqueue(async () => {
        for (const c of st.timeline?.clips || []) takes.set(c.key, st.scriptSeed, { locked: !!locked });
        await takes.save();
        await rebuild();
      });
    },
    // Change what a clip says, or the style it is said in, by rewriting its
    // line of the script file. The changed clip is a new clip, with new takes.
    edit({ key, text, tone }) {
      const c = clip(key);
      if (!c) throw new Error("no such clip");
      if (st.busy.has(key)) throw new Error("that clip is being re-rolled");
      const was = st.source;
      const source = editLine(was, c.line, c.range, { text, tone });
      if (source === was) return;
      enqueue(async () => {
        if ((await readFile(scriptPath, "utf8")) !== was) {
          await rebuild();
          throw new Error("the script file changed on disk; the edit was not saved, try it again");
        }
        await writeFile(scriptPath + ".tmp", source);
        await rename(scriptPath + ".tmp", scriptPath);
        await rebuild();
      });
    },
    // Go back (or forward) to another take of a clip.
    take({ key, seed }) {
      const c = clip(key);
      if (!c || !c.takes.includes(seed)) throw new Error("no such take");
      if (c.locked) throw new Error("that clip is locked");
      enqueue(async () => {
        takes.set(key, st.scriptSeed, { seed });
        await takes.save();
        await rebuild();
      });
    },
    // Replace the tool's own pronunciation rules. Clips whose spoken text changes are new
    // clips: they are synthesised afresh, and any lock on the old reading goes.
    pronunciations({ rules }) {
      if (!Array.isArray(rules)) throw new Error("rules must be a list");
      enqueue(async () => {
        await saveRules(rulesPath, rules);
        await rebuild();
      });
    },
    // Read the script file again, after it was edited.
    reload() {
      enqueue(rebuild);
    },
    render() {
      if (st.render.state === "running") return;
      if (!st.timeline) throw new Error("nothing to render yet");
      const { timeline, pcm, version } = st;
      const t0 = Date.now();
      st.render = { state: "running", done: 0, total: timeline.frames, error: "", version, seconds: 0 };
      mkdir(dirname(out), { recursive: true })
        .then(() => render(timeline, pcm, { ...renderOpts, out, onProgress: (done, total) => Object.assign(st.render, { done, total }) }))
        .then(() => Object.assign(st.render, { state: "done", seconds: Math.round((Date.now() - t0) / 1000) }))
        .catch((err) => Object.assign(st.render, { state: "error", error: err.message }));
    },
  };

  function state() {
    const tl = st.timeline;
    return {
      version: st.version,
      script: basename(scriptPath),
      title: tl?.title || "",
      duration: tl?.duration || 0,
      fps: tl?.fps || 0,
      seed: st.scriptSeed,
      building: st.building.of ? st.building : null,
      working: st.busy.size,
      error: st.error,
      notes: tl?.notes || [],
      aligned: !!aligner.url,
      tones: TONES,
      quietDb,
      pronunciations: st.rules.own, // editable here
      accountPronunciations: st.rules.account, // from the Ratchet account; null outside a Pod
      cast: (tl?.cast || []).map((c) => ({ id: c.id, name: c.name, color: c.color })),
      clips: (tl?.clips || []).map((c) => ({
        key: c.key, line: c.line, speaker: c.speaker, tone: c.tone, words: c.words, spoken: c.respelled ? c.text : "", source: c.source, level: c.level, quiet: c.level < quietDb, start: c.start, end: c.end,
        seed: c.seed, takes: c.takes, locked: c.locked, busy: st.busy.get(c.key) || "", error: st.clipErrors.get(c.key) || "",
      })),
      render: { ...st.render, out, stale: st.render.state === "done" && st.render.version !== st.version },
    };
  }

  async function sendFile(req, res, file, type) {
    let info;
    try {
      info = await stat(file);
    } catch {
      return res.writeHead(404).end("not found");
    }
    const m = /^bytes=(\d*)-(\d*)$/.exec(req.headers.range || "");
    const head = { "Content-Type": type, "Accept-Ranges": "bytes", "Cache-Control": "no-store" };
    if (m && (m[1] || m[2])) {
      const start = m[1] ? Number(m[1]) : Math.max(0, info.size - Number(m[2]));
      const end = m[1] && m[2] ? Math.min(Number(m[2]), info.size - 1) : info.size - 1;
      if (start > end) return res.writeHead(416, { "Content-Range": `bytes */${info.size}` }).end();
      res.writeHead(206, { ...head, "Content-Range": `bytes ${start}-${end}/${info.size}`, "Content-Length": end - start + 1 });
      return createReadStream(file, { start, end }).pipe(res);
    }
    res.writeHead(200, { ...head, "Content-Length": info.size });
    createReadStream(file).pipe(res);
  }

  const json = (res, code, body) => res.writeHead(code, { "Content-Type": "application/json", "Cache-Control": "no-store" }).end(JSON.stringify(body));

  const server = createServer(async (req, res) => {
    try {
      const url = new URL(req.url, "http://x");
      const path = url.pathname;
      if (req.method === "POST" && path.startsWith("/api/")) {
        // A JSON body cannot be sent by a plain cross-site form, so another
        // page in the same browser cannot press these buttons.
        if (!/^application\/json\b/.test(req.headers["content-type"] || "")) return json(res, 415, { error: "send JSON" });
        let body = "";
        for await (const chunk of req) {
          body += chunk;
          if (body.length > 65536) return json(res, 413, { error: "too large" });
        }
        const action = actions[path.slice(5)];
        if (!action) return json(res, 404, { error: "no such action" });
        try {
          action(body ? JSON.parse(body) : {});
          return json(res, 200, state());
        } catch (err) {
          return json(res, 400, { error: err.message });
        }
      }
      if (req.method !== "GET" && req.method !== "HEAD") return res.writeHead(405).end();
      if (path === "/api/state") return json(res, 200, state());
      if (path === "/api/audio.wav") {
        if (!st.pcm) return res.writeHead(404).end();
        const wav = wavBytes(st.pcm);
        // Ranges let the browser seek; the whole file is small enough to slice.
        const m = /^bytes=(\d+)-(\d*)$/.exec(req.headers.range || "");
        const start = m ? Number(m[1]) : 0;
        const end = m && m[2] ? Math.min(Number(m[2]), wav.length - 1) : wav.length - 1;
        res.writeHead(m ? 206 : 200, {
          "Content-Type": "audio/wav", "Accept-Ranges": "bytes", "Cache-Control": "no-store", "Content-Length": end - start + 1,
          ...(m ? { "Content-Range": `bytes ${start}-${end}/${wav.length}` } : {}),
        });
        return res.end(wav.subarray(start, end + 1));
      }
      if (path === "/api/video.mp4") return sendFile(req, res, out, "video/mp4");
      if (path === "/" || path === "/index.html") return sendFile(req, res, join(STUDIO_ROOT, "index.html"), "text/html; charset=utf-8");
      if (path === "/studio.js") return sendFile(req, res, join(STUDIO_ROOT, "studio.js"), "text/javascript; charset=utf-8");
      if (await serveStage(req, res, () => ({ ...st.timeline }))) return;
      res.writeHead(404).end("not found");
    } catch (err) {
      if (!res.headersSent) res.writeHead(500);
      res.end(String(err.message));
    }
  });
  await new Promise((ok, bad) => {
    server.once("error", (err) => bad(new Error(err.code === "EADDRINUSE" ? `port ${port} is in use; choose another with --port` : err.message)));
    server.listen(port, "127.0.0.1", ok);
  });
  // Pick up edits to the script or the pronunciation file made outside the page.
  setInterval(async () => {
    if (st.stamp && !st.building.of && (await mtimes()) !== st.stamp) enqueue(async () => ((await mtimes()) !== st.stamp ? rebuild() : null));
  }, 2000).unref();
  enqueue(rebuild); // the first pass: every clip is synthesised (or read from the cache)
  return { server, url: `http://127.0.0.1:${server.address().port}/`, sampleRate: SAMPLE_RATE };
}
