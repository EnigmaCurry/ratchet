// Draws a timeline to video: serves the stage to headless Chromium, steps it
// one frame at a time over the DevTools protocol, and pipes each screenshot to
// ffmpeg. Photographing a frame is slow whatever is in it, so the film is cut
// into parts at clean changes of shot and several browsers draw at once.

import { spawn } from "node:child_process";
import { once } from "node:events";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm, stat, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { availableParallelism, tmpdir } from "node:os";
import { dirname, extname, join, normalize, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { SAMPLE_RATE, wavBytes } from "./tts.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const STAGE_ROOT = resolve(here, "../stage");
const WEB_ROOT = resolve(here, "../../web");
const TYPES = { ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".json": "application/json" };

// A stray LD_LIBRARY_PATH (common on NixOS) makes ffmpeg and Chromium load
// mismatched libraries.
const childEnv = () => {
  const env = { ...process.env };
  delete env.LD_LIBRARY_PATH;
  return env;
};

// Serves what the stage page needs: /stage/* is video/stage, /timeline.json is
// the timeline, and anything else is a file of web/ (avatar.js and what it
// imports). Returns false for a path it does not have.
export async function serveStage(req, res, getTimeline) {
  const path = decodeURIComponent(new URL(req.url, "http://x").pathname);
  if (path === "/timeline.json") {
    res.writeHead(200, { "Content-Type": TYPES[".json"], "Cache-Control": "no-store" }).end(JSON.stringify(getTimeline()));
    return true;
  }
  const [root, rel] = path.startsWith("/stage/") ? [STAGE_ROOT, path.slice(7)] : [WEB_ROOT, path];
  let file = normalize(join(root, rel));
  if (file !== root && !file.startsWith(root + sep)) return false;
  try {
    if ((await stat(file)).isDirectory()) file = join(file, "index.html");
    const body = await readFile(file);
    res.writeHead(200, { "Content-Type": TYPES[extname(file)] || "application/octet-stream", "Cache-Control": "no-store" });
    res.end(body);
    return true;
  } catch {
    return false;
  }
}

async function serve(timeline) {
  const server = createServer(async (req, res) => {
    if (!(await serveStage(req, res, () => timeline))) res.writeHead(404).end("not found");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return server;
}

const NO_SANDBOX = ["--no-sandbox", "--disable-dev-shm-usage"];

// Inside a Ratchet Pod, /workspace/.ratchet is the control plane's own
// directory.
const inRatchetPod = () => existsSync("/workspace/.ratchet");

// A headless Chromium driven over the DevTools protocol on a pipe (file
// descriptors 3 and 4, messages ending in a zero byte): no port, no WebSocket.
class Chrome {
  // In a container Chromium often cannot build its own sandbox. How it fails
  // depends on the engine: Docker says "No usable sandbox", while rootless
  // podman (no unprivileged user namespaces inside) aborts in the zygote host
  // ("zygote_host_impl_linux.cc ... Check failed"). The only pages loaded are
  // this tool's own, from this machine.
  //
  // In a Ratchet Pod it starts with --no-sandbox at once, rather than trying
  // the sandbox and matching whatever error comes back. The Pod is already
  // the isolation boundary, and Ratchet starts its own browsers there the
  // same way (internal/sandbox/cdp.go, shader.go). It also does not depend on
  // the wording of a Chromium FATAL message, which changes between versions
  // and engines. Elsewhere it tries the sandbox first and falls back on
  // either known failure.
  static async launch(opts) {
    if (inRatchetPod()) return Chrome.start(opts, NO_SANDBOX);
    try {
      return await Chrome.start(opts, []);
    } catch (err) {
      // Deliberately broad: rootless podman's FATAL names only the file
      // (zygote_host_impl_linux.cc, "Check failed: . : No such file or
      // directory"), so any zygote-host failure gets one retry without the
      // sandbox, for this tool's own local pages.
      if (!/No usable sandbox|zygote_host/.test(err.message)) throw err;
      return Chrome.start(opts, NO_SANDBOX);
    }
  }

  static async start({ bin, gpu }, extra) {
    const dir = await mkdtemp(join(tmpdir(), "avatar-video-"));
    const args = [
      ...extra,
      "--headless=new",
      "--remote-debugging-pipe",
      `--user-data-dir=${dir}`,
      "--no-first-run",
      "--no-default-browser-check",
      "--hide-scrollbars",
      "--mute-audio",
      "--force-color-profile=srgb",
      "--disable-background-timer-throttling",
      "--disable-renderer-backgrounding",
      "--disable-backgrounding-occluded-windows",
      "--ignore-gpu-blocklist",
      ...(gpu ? [] : ["--use-angle=swiftshader", "--enable-unsafe-swiftshader"]),
      "about:blank",
    ];
    // The name given, or the first of the usual ones that exists. The last is
    // the browser in Ratchet's own sandbox image.
    const names = bin ? [bin] : ["chromium", "chromium-browser", "google-chrome", "ratchet-chromium"];
    let child = null;
    for (const name of names) {
      const c = spawn(name, args, { env: childEnv(), stdio: ["ignore", "ignore", "pipe", "pipe", "pipe"] });
      const ok = await new Promise((res) => {
        c.once("spawn", () => res(true));
        c.once("error", () => res(false));
      });
      if (ok) {
        child = c;
        break;
      }
    }
    if (!child) {
      await rm(dir, { recursive: true, force: true }).catch(() => {});
      throw new Error(`cannot start a browser (tried ${names.join(", ")}); set CHROME to a Chromium or Chrome binary`);
    }
    const chrome = new Chrome(child, dir);
    try {
      const { targetInfos } = await chrome.send("Target.getTargets");
      const page = targetInfos.find((t) => t.type === "page") || (await chrome.send("Target.createTarget", { url: "about:blank" }));
      chrome.session = (await chrome.send("Target.attachToTarget", { targetId: page.targetId, flatten: true })).sessionId;
    } catch (err) {
      await chrome.close();
      throw err;
    }
    return chrome;
  }

  constructor(child, dir) {
    this.child = child;
    this.dir = dir;
    this.session = undefined;
    this.nextId = 0;
    this.waiting = new Map();
    this.problems = [];
    let log = "";
    this.dead = ""; // why the browser stopped, once it has
    child.stderr.on("data", (d) => (log = (log + d).slice(-4000)));
    child.stdio[3].on("error", () => {});
    // "close", not "exit": exit can fire before stderr has drained, which
    // would lose the FATAL line that launch() matches on.
    child.on("close", () => {
      const fatal = log.split("\n").find((l) => /FATAL|No usable sandbox/.test(l));
      this.dead = "the browser exited: " + (fatal || log.trim().split("\n").pop() || "no message").slice(0, 300);
      for (const w of this.waiting.values()) w.reject(new Error(this.dead));
      this.waiting.clear();
    });
    let pending = [];
    child.stdio[4].on("data", (chunk) => {
      let start = 0;
      for (let end; (end = chunk.indexOf(0, start)) >= 0; start = end + 1) {
        pending.push(chunk.subarray(start, end));
        this.receive(JSON.parse(Buffer.concat(pending).toString()));
        pending = [];
      }
      if (start < chunk.length) pending.push(chunk.subarray(start));
    });
  }

  receive(msg) {
    if (msg.id) {
      const w = this.waiting.get(msg.id);
      this.waiting.delete(msg.id);
      if (!w) return;
      if (msg.error) w.reject(new Error(`${w.method}: ${msg.error.message}`));
      else w.resolve(msg.result);
    } else if (msg.method === "Runtime.exceptionThrown") {
      const d = msg.params.exceptionDetails;
      this.problems.push(d.exception?.description || d.text);
    } else if (msg.method === "Runtime.consoleAPICalled" && msg.params.type === "error") {
      this.problems.push(msg.params.args.map((a) => a.value ?? a.description ?? "").join(" "));
    }
  }

  send(method, params = {}) {
    const id = ++this.nextId;
    return new Promise((resolveSend, reject) => {
      if (this.dead) return reject(new Error(this.dead));
      this.waiting.set(id, { resolve: resolveSend, reject, method });
      this.child.stdio[3].write(JSON.stringify({ id, method, params, sessionId: this.session }) + "\0");
    });
  }

  async eval(expression) {
    const r = await this.send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
    if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
    return r.result.value;
  }

  async close() {
    this.child.kill();
    await rm(this.dir, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 }).catch(() => {});
  }
}

// Where a film may be cut into parts that are drawn separately: at a change
// of shot that leaves nobody from the old picture in the new one, so that no
// character's motion is seen to restart. Parts shorter than minSeconds are
// joined to the one before. The plan depends only on the timeline and the
// range, never on how many parts are drawn at once, so the film comes out the
// same however it is made. Returns [{ from, to }] in frames.
export function planParts(timeline, first, last, minSeconds = 3) {
  const fps = timeline.fps;
  // A split from a timeline that does not say who is in it is never a clean cut.
  const shown = (shot) => shot.show || (shot.mode === "split" ? null : [shot.focus]);
  const cuts = [];
  for (let k = 1; k < timeline.shots.length; k++) {
    const before = shown(timeline.shots[k - 1]);
    const after = shown(timeline.shots[k]);
    if (!before || !after || after.some((id) => before.includes(id))) continue;
    const frame = Math.ceil(timeline.shots[k].t * fps);
    if (frame > first && frame < last) cuts.push(frame);
  }
  const parts = [];
  let from = first;
  for (const cut of [...new Set(cuts)].sort((x, y) => x - y)) {
    if (cut - from < minSeconds * fps || last - cut < minSeconds * fps) continue;
    parts.push({ from, to: cut });
    from = cut;
  }
  parts.push({ from, to: last });
  return parts;
}

// opts: { out, from, to (seconds), still (seconds), scale, chrome, gpu, crf, jobs, onProgress }
// jobs: how many browsers draw at once (default: a third of the processors, at most 10).
export async function render(timeline, pcm, opts) {
  const fps = timeline.fps;
  const first = Math.max(0, Math.floor((opts.from ?? 0) * fps));
  const last = Math.min(timeline.frames, opts.to != null ? Math.ceil(opts.to * fps) : timeline.frames);
  const server = await serve(timeline);
  const work = await mkdtemp(join(tmpdir(), "avatar-video-parts-"));
  const browsers = [];
  const encoders = new Set();

  // A browser with the stage loaded afresh, and a way to photograph a frame.
  const open = async () => {
    const chrome = await Chrome.launch({ bin: opts.chrome, gpu: opts.gpu });
    browsers.push(chrome);
    await chrome.send("Runtime.enable");
    await chrome.send("Page.enable");
    await chrome.send("Emulation.setDeviceMetricsOverride", { width: 360, height: 640, deviceScaleFactor: opts.scale, mobile: false });
    const load = async () => {
      await chrome.send("Page.navigate", { url: "about:blank" });
      await chrome.send("Page.navigate", { url: `http://127.0.0.1:${server.address().port}/stage/?seed=${timeline.seed}` });
      for (let i = 0; ; i++) {
        if (await chrome.eval("!!window.stage").catch(() => false)) break;
        if (chrome.problems.length || i > 300) throw new Error("the stage did not load: " + (chrome.problems[0] || "timed out"));
        await new Promise((r) => setTimeout(r, 100));
      }
      // Let asynchronously built heads finish.
      await new Promise((r) => setTimeout(r, 400));
    };
    const step = (i) => chrome.eval(`window.stage.frame(${i})`);
    const shoot = async (i) => {
      await step(i);
      const shot = await chrome.send("Page.captureScreenshot", { format: "png", optimizeForSpeed: true });
      if (chrome.problems.length) throw new Error("the stage reported an error: " + chrome.problems[0]);
      return Buffer.from(shot.data, "base64");
    };
    // Run the second before a frame, so its pose is not a cold start.
    const warm = async (i) => {
      await shoot(Math.max(0, i - fps));
      for (let k = Math.max(0, i - fps) + 1; k < i; k++) await step(k);
    };
    return { load, shoot, warm };
  };

  const run = (args, stdio) => {
    const child = spawn(opts.ffmpeg || "ffmpeg", ["-y", "-loglevel", "error", ...args], { env: childEnv(), stdio });
    encoders.add(child);
    let err = "";
    child.stderr.on("data", (d) => (err += d));
    const done = new Promise((ok, bad) => {
      child.on("error", (e) => bad(new Error(`cannot run ffmpeg (${e.code || e.message}); install it, or set FFMPEG to the binary`)));
      child.on("exit", (code) => (encoders.delete(child), code === 0 ? ok() : bad(new Error("ffmpeg failed: " + err.trim().slice(-600)))));
    });
    done.catch(() => {});
    return { child, done };
  };

  try {
    if (opts.still != null) {
      const b = await open();
      await b.load();
      const target = Math.min(timeline.frames - 1, Math.round(opts.still * fps));
      await b.warm(target);
      await writeFile(opts.out, await b.shoot(target));
      return { frames: 1 };
    }

    const parts = planParts(timeline, first, last).map((p, n) => ({ ...p, file: join(work, `part-${String(n).padStart(4, "0")}.mp4`) }));
    const jobs = Math.max(1, Math.min(parts.length, opts.jobs || Math.min(10, Math.max(1, Math.floor(availableParallelism() / 3)))));
    const queue = [...parts];
    let made = 0;
    let failed = null;
    const worker = async () => {
      const b = await open();
      for (let part; !failed && (part = queue.shift()); ) {
        await b.load();
        await b.warm(part.from);
        const enc = run(
          ["-f", "image2pipe", "-framerate", String(fps), "-c:v", "png", "-i", "-",
            "-c:v", "libx264", "-preset", "medium", "-crf", String(opts.crf ?? 17), "-pix_fmt", "yuv420p", part.file],
          ["pipe", "ignore", "pipe"]
        );
        enc.child.stdin.on("error", () => {}); // the exit handler reports it
        for (let i = part.from; i < part.to && !failed; i++) {
          const png = await b.shoot(i);
          if (enc.child.exitCode != null) break;
          if (!enc.child.stdin.write(png)) await once(enc.child.stdin, "drain");
          opts.onProgress?.(++made, last - first);
        }
        enc.child.stdin.end();
        await enc.done;
      }
    };
    await Promise.all(Array.from({ length: jobs }, () => worker().catch((err) => ((failed ||= err), undefined))));
    if (failed) throw failed;

    // Join the parts, which share one encoding, and lay the sound under them.
    const wav = join(work, "audio.wav");
    await writeFile(wav, wavBytes(pcm.subarray(Math.round((first / fps) * SAMPLE_RATE), Math.round((last / fps) * SAMPLE_RATE))));
    const list = join(work, "parts.txt");
    await writeFile(list, parts.map((p) => `file '${p.file}'\n`).join(""));
    await run(
      ["-f", "concat", "-safe", "0", "-i", list, "-i", wav, "-map", "0:v", "-map", "1:a",
        "-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", "-shortest", opts.out],
      ["ignore", "ignore", "pipe"]
    ).done;
    return { frames: last - first, parts: parts.length, jobs };
  } finally {
    for (const child of encoders) child.kill();
    server.close();
    await Promise.all(browsers.map((b) => b.close()));
    await rm(work, { recursive: true, force: true });
  }
}
