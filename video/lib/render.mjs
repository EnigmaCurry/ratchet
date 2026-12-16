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

// /stage/* is video/stage, /timeline.json is the timeline, the rest is web/.
async function serve(timeline) {
  const server = createServer(async (req, res) => {
    const path = decodeURIComponent(new URL(req.url, "http://x").pathname);
    if (path === "/timeline.json") {
      res.writeHead(200, { "Content-Type": TYPES[".json"] }).end(JSON.stringify(timeline));
      return;
    }
    const [root, rel] = path.startsWith("/stage/") ? [STAGE_ROOT, path.slice(7)] : [WEB_ROOT, path];
    let file = normalize(join(root, rel));
    if (file !== root && !file.startsWith(root + sep)) {
      res.writeHead(403).end();
      return;
    }
    try {
      if ((await stat(file)).isDirectory()) file = join(file, "index.html");
      res.writeHead(200, { "Content-Type": TYPES[extname(file)] || "application/octet-stream", "Cache-Control": "no-store" });
      res.end(await readFile(file));
    } catch {
      res.writeHead(404).end("not found");
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return server;
}

class Chrome {
  static async launch({ bin, gpu }) {
    const dir = await mkdtemp(join(tmpdir(), "avatar-video-"));
    const args = [
      "--headless=new",
      "--remote-debugging-port=0",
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
    let child;
    try {
      child = spawn(bin, args, { env: childEnv(), stdio: ["ignore", "ignore", "pipe"] });
      await once(child, "spawn");
    } catch (err) {
      throw new Error(`cannot start ${bin} (${err.code || err.message}); set CHROME to a Chromium or Chrome binary`);
    }
    let log = "";
    const port = await new Promise((resolvePort, reject) => {
      child.stderr.on("data", (d) => {
        log += d;
        const m = /DevTools listening on ws:\/\/[^:]+:(\d+)\//.exec(log);
        if (m) resolvePort(m[1]);
      });
      child.on("exit", () => reject(new Error("Chromium exited before it was ready:\n" + log.slice(-800))));
      setTimeout(() => reject(new Error("Chromium did not start within 30 seconds")), 30000);
    });
    const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
    const page = targets.find((t) => t.type === "page");
    const ws = new WebSocket(page.webSocketDebuggerUrl);
    await new Promise((ok, bad) => {
      ws.onopen = ok;
      ws.onerror = () => bad(new Error("cannot connect to Chromium's DevTools socket"));
    });
    return new Chrome(child, dir, ws);
  }

  constructor(child, dir, ws) {
    this.child = child;
    this.dir = dir;
    this.ws = ws;
    this.nextId = 0;
    this.waiting = new Map();
    this.problems = [];
    ws.onmessage = (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id) {
        const w = this.waiting.get(msg.id);
        this.waiting.delete(msg.id);
        if (msg.error) w.reject(new Error(`${w.method}: ${msg.error.message}`));
        else w.resolve(msg.result);
      } else if (msg.method === "Runtime.exceptionThrown") {
        const d = msg.params.exceptionDetails;
        this.problems.push(d.exception?.description || d.text);
      } else if (msg.method === "Runtime.consoleAPICalled" && msg.params.type === "error") {
        this.problems.push(msg.params.args.map((a) => a.value ?? a.description ?? "").join(" "));
      }
    };
  }

  send(method, params = {}) {
    const id = ++this.nextId;
    return new Promise((resolveSend, reject) => {
      this.waiting.set(id, { resolve: resolveSend, reject, method });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  async eval(expression) {
    const r = await this.send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
    if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
    return r.result.value;
  }

  async close() {
    try {
      this.ws.close();
    } catch {
      /* already closed */
    }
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
      "ffmpeg",
      ["-y", "-loglevel", "error", "-f", "image2pipe", "-framerate", String(fps), "-c:v", "png", "-i", "-", "-i", wav,
        "-c:v", "libx264", "-preset", "medium", "-crf", String(opts.crf), "-pix_fmt", "yuv420p",
        "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", "-shortest", opts.out],
      { env: childEnv(), stdio: ["pipe", "ignore", "pipe"] }
    );
    let ffErr = "";
    ffmpeg.stderr.on("data", (d) => (ffErr += d));
    const done = new Promise((ok, bad) => {
      ffmpeg.on("error", (err) => bad(new Error(`cannot run ffmpeg: ${err.message}`)));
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
