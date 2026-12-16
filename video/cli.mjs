#!/usr/bin/env node
// Avatar videos: a script of Ratchet's avatars talking, rendered to MP4 with
// karaoke captions. See video/README.md.
//
//   node video/cli.mjs render SCRIPT [-o out.mp4]
//   node video/cli.mjs still SCRIPT --at 12.5 [-o frame.png]
//   node video/cli.mjs check SCRIPT
//   node video/cli.mjs converse SETUP [-o script.txt] [--render]
//   node video/cli.mjs studio SCRIPT [--port 3000]

import { readFileSync } from "node:fs";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { basename, dirname, extname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";
import { Aligner } from "./lib/align.mjs";
import { converse } from "./lib/converse.mjs";
import { loadRules } from "./lib/pronounce.mjs";
import { render } from "./lib/render.mjs";
import { ScriptError, parseScript } from "./lib/script.mjs";
import { startStudio } from "./lib/studio.mjs";
import { buildTimeline } from "./lib/timeline.mjs";
import { Takes } from "./lib/takes.mjs";
import { Speech, listVoices } from "./lib/tts.mjs";
import { closeTunnels } from "./lib/tunnel.mjs";

const here = dirname(fileURLToPath(import.meta.url));

const USAGE = `Usage:
  cli.mjs render SCRIPT [-o FILE.mp4] [options]   render the whole script
  cli.mjs still SCRIPT --at SECONDS [-o FILE.png]  one frame, to check the look
  cli.mjs check SCRIPT                             parse only, and list the lines
  cli.mjs converse SETUP [-o SCRIPT.txt]           let the cast's language models write the script
  cli.mjs studio SCRIPT [--port N]                 audition the speech clips in a browser, then render
  cli.mjs voices                                   list the voices the speech server offers

Options for studio:
  --port N            port on 127.0.0.1 (default 3000)

Options for converse:
  --turns N           turns each (default 6, or the setup's @set turns)
  --render            film the script as soon as it is written

Options for render and still:
  -o, --output FILE   where to write (default: video/out/<script name>.mp4)
  --fps N             frames a second (default 30, or the script's @set fps)
  --from S, --to S    render only this part, in seconds
  --width N           picture width: 360, 720 or 1080 (default 1080; the picture is 9:16)
  --no-align          estimate word timing instead of asking the transcription server
  --seed N            seed for blinks, glances and (on Caramel) the voice
  --crf N             x264 quality, lower is better (default 17)
  --gpu               let Chromium use the GPU instead of software rendering

In a Ratchet Pod whose settings allow speech, voices with no server set here
are spoken through Ratchet (see video/README.md).

Environment (or video/.env): CARAMEL_URL, CARAMEL_API_KEY, PHONON_URL, STT_URL,
STT_API_KEY, CHROME, FFMPEG, LLM_URL, LLM_MODEL, LLM_API_KEY. Addresses may be http(s):// or ssh://host:port.`;

// video/.env holds addresses for this machine; real environment variables win.
function loadEnv() {
  const env = {};
  try {
    for (const line of readFileSync(join(here, ".env"), "utf8").split("\n")) {
      const m = /^\s*([A-Z_][A-Z0-9_]*)\s*=\s*(.*?)\s*$/.exec(line);
      if (m) env[m[1]] = m[2].replace(/^(["'])(.*)\1$/, "$2");
    }
  } catch {
    /* no file */
  }
  return { ...env, ...process.env };
}

function fail(msg) {
  console.error("error: " + msg);
  process.exitCode = 1;
}

async function main() {
  let parsed;
  try {
    parsed = parseArgs({
      allowPositionals: true,
      options: {
        output: { type: "string", short: "o" },
        fps: { type: "string" },
        from: { type: "string" },
        to: { type: "string" },
        at: { type: "string" },
        width: { type: "string", default: "1080" },
        "no-align": { type: "boolean" },
        seed: { type: "string" },
        crf: { type: "string", default: "17" },
        gpu: { type: "boolean" },
        turns: { type: "string" },
        port: { type: "string", default: "3000" },
        render: { type: "boolean" },
        help: { type: "boolean", short: "h" },
      },
    });
  } catch (err) {
    return fail(err.message + "\n\n" + USAGE);
  }
  const { values: opt, positionals } = parsed;
  let [cmd, file] = positionals;
  if (opt.help || !cmd) return console.log(USAGE);
  if (cmd === "voices") {
    try {
      const { voices, defaultVoice } = await listVoices(loadEnv());
      for (const v of voices) console.log(v + (v === defaultVoice ? "  (default)" : ""));
    } catch (err) {
      fail(err.message);
    } finally {
      await closeTunnels();
    }
    return;
  }
  if (!["render", "still", "check", "converse", "studio"].includes(cmd) || !file) return fail("expected render, still, check, converse or studio, and a file\n\n" + USAGE);
  const num = (name, { min = 0, whole = false } = {}) => {
    if (opt[name] == null) return undefined;
    const v = Number(opt[name]);
    if (!Number.isFinite(v) || v < min || (whole && !Number.isInteger(v))) throw new ScriptError(`--${name} must be a ${whole ? "whole " : ""}number of at least ${min}`);
    return v;
  };

  let script;
  let keepOpen = false; // the studio keeps its tunnels for as long as it runs
  try {
    if (cmd === "converse") {
      const header = await readFile(file, "utf8");
      const setup = parseScript(header, { allowEmpty: true });
      if (setup.lines.length) throw new ScriptError("a setup file holds only @ lines and comments; this one already has spoken lines");
      const turns = num("turns", { min: 1, whole: true }) ?? setup.settings.turns ?? 6;
      const stamp = new Date().toISOString().replace(/[-:]/g, "").replace("T", "-").slice(0, 15);
      const out = resolve(opt.output || join(here, "out", `${basename(file, extname(file)).replace(/\.setup$/, "")}-${stamp}.txt`));
      await mkdir(dirname(out), { recursive: true });
      console.log(`writing ${out}\n`);
      await converse(setup, header, { out, turns, env: loadEnv() });
      console.log(`wrote ${out}`);
      if (!opt.render) return;
      cmd = "render";
      file = out;
      opt.output = undefined;
    }
    script = parseScript(await readFile(file, "utf8"));
    if (num("seed", { whole: true }) != null) script.settings.seed = num("seed");
    const scale = { 360: 1, 720: 2, 1080: 3 }[opt.width];
    if (!scale) throw new ScriptError("--width must be 360, 720 or 1080");
    const fps = num("fps", { min: 1, whole: true }) ?? script.settings.fps ?? 30;
    const range = { from: num("from"), to: num("to"), still: num("at"), crf: num("crf") };
    if (cmd === "still" && range.still == null) throw new ScriptError("still needs --at SECONDS");

    if (cmd === "check") {
      for (const c of script.castOrder.map((id) => script.cast[id])) console.log(`${c.id}: ${c.name}, head ${c.head}, voice ${c.voice}`);
      for (const line of script.lines) {
        const text = line.items.map((it) => (it.type === "word" ? it.text : it.type === "tone" ? `[${it.tone}]` : it.type === "pause" ? `[pause ${it.ms}]` : it.type === "cut" ? `[cut ${it.target}]` : `[shot ${it.mode}]`)).join(" ");
        console.log(`${String(line.num).padStart(4)}  ${line.speaker}: ${text}`);
      }
      return;
    }

    const env = loadEnv();
    const cacheDir = join(here, ".cache");
    const rulesPath = join(here, "pronunciations.json");
    if (cmd === "studio") {
      const { url } = await startStudio({
        scriptPath: file,
        env,
        cacheDir,
        rulesPath,
        port: num("port", { whole: true }),
        fps: num("fps", { min: 1, whole: true }),
        align: !opt["no-align"],
        out: opt.output,
        renderOpts: { scale, crf: range.crf, chrome: env.CHROME, ffmpeg: env.FFMPEG, gpu: !!opt.gpu },
      });
      console.log(`studio: ${url}\n(in a Ratchet Pod: open Preview and enter port ${new URL(url).port}; Ctrl+C stops it)`);
      keepOpen = true;
      return;
    }
    const speech = new Speech({ env, cacheDir });
    const takes = await Takes.load(resolve(file));
    const aligner = new Aligner({ env, cacheDir, enabled: !opt["no-align"] });
    if (!aligner.url && !opt["no-align"]) console.warn("STT_URL is not set: word timing will be estimated");

    const t0 = Date.now();
    const { timeline, pcm } = await buildTimeline(script, {
      speech,
      aligner,
      fps,
      takes,
      rules: (await loadRules(rulesPath)).rules,
      onProgress: (n, of) => process.stderr.write(`\rspeech: line ${n} of ${of}   `),
    });
    process.stderr.write("\n");
    console.log(
      `speech: ${timeline.duration.toFixed(1)} s, ${speech.made} clips made, ${speech.cached} from cache; ` +
        `word timing: ${aligner.aligned} clips aligned, ${aligner.estimated} estimated`
    );

    const out = resolve(opt.output || join(here, "out", basename(file, extname(file)) + (cmd === "still" ? ".png" : ".mp4")));
    await mkdir(dirname(out), { recursive: true });
    if (cmd === "render") await writeFile(out.replace(/\.[^.]+$/, "") + ".timeline.json", JSON.stringify({ ...timeline, audio: undefined }, null, 1));
    const result = await render(timeline, pcm, {
      out,
      ...range,
      still: cmd === "still" ? range.still : undefined,
      scale,
      chrome: env.CHROME,
      ffmpeg: env.FFMPEG,
      gpu: !!opt.gpu,
      onProgress: (n, of) => {
        if (n % 10 === 0 || n === of) process.stderr.write(`\rframes: ${n} of ${of}   `);
      },
    });
    if (cmd === "render") process.stderr.write("\n");
    console.log(`wrote ${out}` + (cmd === "render" ? ` (${result.frames} frames, ${((Date.now() - t0) / 1000).toFixed(0)} s)` : ""));
  } catch (err) {
    if (err instanceof ScriptError || !process.env.DEBUG) return fail(err.message);
    throw err;
  } finally {
    if (!keepOpen) closeTunnels();
  }
}

for (const sig of ["SIGINT", "SIGTERM"]) {
  process.on(sig, () => {
    closeTunnels();
    process.exit(130);
  });
}
await main();
