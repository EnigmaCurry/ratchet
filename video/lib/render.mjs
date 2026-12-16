// Draws a timeline to video: serves the stage to a headless Chromium, steps it
// one frame at a time over the DevTools protocol, and pipes each screenshot to
// ffmpeg together with the audio track.

import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, readFile, rm, stat, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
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

// A headless Chromium driven over the DevTools protocol on a pipe (file
// descriptors 3 and 4, messages ending in a zero byte): no port, no WebSocket.
class Chrome {
  static async launch(opts) {
    try {
      return await Chrome.start(opts, []);
    } catch (err) {
      // In a container Chromium cannot build its own sandbox (Ratchet's Pods
      // are one such place, and Ratchet starts its browser there the same
      // way). The only pages loaded are this tool's own, from this machine.
      if (!/No usable sandbox/.test(err.message)) throw err;
      return Chrome.start(opts, ["--no-sandbox", "--disable-dev-shm-usage"]);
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
    child.on("exit", () => {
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

// opts: { out, from, to (seconds), still (seconds), scale, chrome, gpu, crf, onProgress }
export async function render(timeline, pcm, opts) {
  const fps = timeline.fps;
  const first = Math.max(0, Math.floor((opts.from ?? 0) * fps));
  const last = Math.min(timeline.frames, opts.to != null ? Math.ceil(opts.to * fps) : timeline.frames);
  const server = await serve(timeline);
  const chrome = await Chrome.launch({ bin: opts.chrome, gpu: opts.gpu });
  let ffmpeg = null;
  let wav = null;
  try {
    await chrome.send("Runtime.enable");
    await chrome.send("Page.enable");
    await chrome.send("Emulation.setDeviceMetricsOverride", { width: 360, height: 640, deviceScaleFactor: opts.scale, mobile: false });
    await chrome.send("Page.navigate", { url: `http://127.0.0.1:${server.address().port}/stage/?seed=${timeline.seed}` });
    for (let i = 0; ; i++) {
      if (await chrome.eval("!!window.stage").catch(() => false)) break;
      if (chrome.problems.length || i > 300) throw new Error("the stage did not load: " + (chrome.problems[0] || "timed out"));
      await new Promise((r) => setTimeout(r, 100));
    }
    const shoot = async (i) => {
      await chrome.eval(`window.stage.frame(${i})`);
      const shot = await chrome.send("Page.captureScreenshot", { format: "png", optimizeForSpeed: true });
      return Buffer.from(shot.data, "base64");
    };
    // Let asynchronously built heads finish, and settle the avatars' easing.
    await new Promise((r) => setTimeout(r, 400));
    await shoot(first);

    if (opts.still != null) {
      const target = Math.min(timeline.frames - 1, Math.round(opts.still * fps));
      // Run the second before it, so the pose is not a cold start.
      for (let i = Math.max(0, target - fps); i < target; i++) await chrome.eval(`window.stage.frame(${i})`);
      await writeFile(opts.out, await shoot(target));
      return { frames: 1 };
    }

    wav = join(chrome.dir, "audio.wav");
    await writeFile(wav, wavBytes(pcm.subarray(Math.round((first / fps) * SAMPLE_RATE), Math.round((last / fps) * SAMPLE_RATE))));
    ffmpeg = spawn(
      opts.ffmpeg || "ffmpeg",
      ["-y", "-loglevel", "error", "-f", "image2pipe", "-framerate", String(fps), "-c:v", "png", "-i", "-", "-i", wav,
        "-c:v", "libx264", "-preset", "medium", "-crf", String(opts.crf), "-pix_fmt", "yuv420p",
        "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", "-shortest", opts.out],
      { env: childEnv(), stdio: ["pipe", "ignore", "pipe"] }
    );
    let ffErr = "";
    ffmpeg.stderr.on("data", (d) => (ffErr += d));
    const done = new Promise((ok, bad) => {
      ffmpeg.on("error", (err) => bad(new Error(`cannot run ffmpeg (${err.code || err.message}); install it, or set FFMPEG to the binary`)));
      ffmpeg.on("exit", (code) => (code === 0 ? ok() : bad(new Error("ffmpeg failed: " + ffErr.trim().slice(-600)))));
    });
    done.catch(() => {});
    ffmpeg.stdin.on("error", () => {}); // the exit handler reports it
    for (let i = first; i < last; i++) {
      const png = await shoot(i);
      if (chrome.problems.length) throw new Error("the stage reported an error: " + chrome.problems[0]);
      if (ffmpeg.exitCode != null) break;
      if (!ffmpeg.stdin.write(png)) await once(ffmpeg.stdin, "drain");
      opts.onProgress?.(i - first + 1, last - first);
    }
    ffmpeg.stdin.end();
    await done;
    return { frames: last - first };
  } finally {
    if (ffmpeg && ffmpeg.exitCode == null) ffmpeg.kill();
    server.close();
    await chrome.close();
  }
}
