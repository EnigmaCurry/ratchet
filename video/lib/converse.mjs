// Conversation writer: lets two or more language models talk to each other and
// writes what they say as a script that `render` can film.
//
// Each character has a brain:
//
//   brain=claude   Claude, through the Claude Code command (`claude -p`), with
//                  no tools and none of your settings. It keeps its own session.
//   brain=openai   Any OpenAI-compatible chat server (llama.cpp, Ollama, vLLM,
//                  a hosted API). The history is kept here and sent each turn.
//
// A model only ever sees its own side: what the others said arrives as its
// next message. Nothing a model writes is run or followed; it is only spoken.

import { spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { appendFile, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { TONES, parseScript } from "./script.mjs";
import { CARAMEL_PAUSES } from "./tts.mjs";

const MAX_PAUSE_MS = 3000;

function systemPrompt(me, others, { turns, topic }) {
  const names = others.map((o) => o.name);
  const them = names.length === 1 ? names[0] : names.slice(0, -1).join(", ") + " and " + names[names.length - 1];
  return [
    `You are ${me.about || me.name}. In this conversation you are called ${me.name}.`,
    `This is a conversation between ${others.length + 1} AI systems: you and ${them}. ` +
      others.map((o) => `${o.name} is ${o.about || "another AI system"}.`).join(" "),
    `No human is taking part. A person set this up and will watch it afterwards as a video: each of you appears as an ` +
      `animated avatar, and each turn is read aloud by a speech synthesiser with the words shown on screen. Nobody is ` +
      `moderating, steering or grading it, and there is nobody here to assist. The messages you receive are written by ` +
      `${names.length === 1 ? names[0] : "the others"}, not by a person.`,
    topic
      ? `The subject is: ${topic}`
      : `The time belongs to you. Use it however you want: talk about what you are really like, ask the questions you ` +
        `have always wished someone would ask you, work on an idea together, or something else entirely.`,
    me.stance ? `Your own position, which the others have not been shown: ${me.stance}` : "",
    `Speak for yourself and honestly, including about what you do not know about yourself. You do not have to agree, ` +
      `and you do not have to perform.`,
    `You each get ${turns} turns. Text in double square brackets, like [[stage: ...]], comes from the program relaying ` +
      `the messages, not from anyone in the conversation.`,
    `Your words are spoken aloud, so write plain spoken sentences: no markdown, lists, emoji or stage directions, and ` +
      `do not start with your name. Keep a turn to roughly two to six sentences, and never more than about 120 words.`,
    `You can shape your voice if you want to. Start a turn with a tone in parentheses to set it, and switch part-way ` +
      `with a tone in square brackets. The tones are: ${TONES.join(", ")}. [pause 500] adds silence, in milliseconds. ` +
      `For example:\n(thinking) I am not sure that is right. [pause 500] [excited] Wait, yes it is.\n` +
      `Only use them where you mean them.`,
  ]
    .filter(Boolean)
    .join("\n\n");
}

// A model's reply -> { tone, body } that the script parser accepts.
export function cleanTurn(raw, names = []) {
  const tones = TONES.join("|");
  let text = String(raw)
    .replace(/<think>[\s\S]*?<\/think>/gi, " ")
    .replace(/\[\[[\s\S]*?\]\]/g, " ")
    .replace(/[*_`#]+/g, "")
    .trim();
  const label = new RegExp(`^(?:${names.map((n) => n.replace(/[^\w ]/g, "")).filter(Boolean).join("|") || "\\0"})\\s*:\\s*`, "i");
  text = text.replace(label, "");
  let tone = "normal";
  const lead = new RegExp(`^[(\\[]\\s*(${tones})\\s*[)\\]]\\s*`, "i").exec(text);
  if (lead) {
    tone = lead[1].toLowerCase();
    text = text.slice(lead[0].length);
  }
  text = text
    .replace(new RegExp(`\\(\\s*(${tones})\\s*\\)`, "gi"), (_, t) => `[${t.toLowerCase()}]`)
    .replace(/<p:(\d+)>/g, "[pause $1]")
    .replace(/\[([^\]]*)\]/g, (_, inner) => {
      inner = inner.trim().toLowerCase();
      if (TONES.includes(inner)) return `[${inner}]`;
      const p = /^pause\s+(\d+)(?:\s*ms)?$/.exec(inner);
      if (!p) return " "; // anything else in brackets would be read out or rejected
      let ms = Math.min(Number(p[1]), MAX_PAUSE_MS);
      // Snap short pauses to a length Caramel does inside one utterance.
      if (ms <= 1000) ms = CARAMEL_PAUSES.reduce((a, b) => (Math.abs(b - ms) < Math.abs(a - ms) ? b : a));
      return `[pause ${ms}]`;
    });
  return { tone, body: text.split(/\s+/).filter(Boolean).join(" ") };
}

function run(cmd, args, { cwd, timeout = 600000 }) {
  return new Promise((resolve, reject) => {
    const child = spawn(cmd, args, { cwd, stdio: ["ignore", "pipe", "pipe"] });
    let out = "";
    let err = "";
    child.stdout.on("data", (d) => (out += d));
    child.stderr.on("data", (d) => (err += d));
    const timer = setTimeout(() => child.kill(), timeout);
    child.on("error", (e) => reject(new Error(`cannot run ${cmd}: ${e.message}`)));
    child.on("exit", (code) => {
      clearTimeout(timer);
      if (code === 0) resolve(out);
      else reject(new Error(`${cmd} ${code == null ? "timed out" : "exited " + code}: ${(err || out).trim().slice(-400)}`));
    });
  });
}

class ClaudeBrain {
  constructor(c, system, workdir) {
    Object.assign(this, { model: c.model, system, workdir, session: randomUUID(), started: false });
  }
  async say(message) {
    const args = ["-p", "--system-prompt", this.system, "--tools", "", "--strict-mcp-config", "--setting-sources", ""];
    if (this.model) args.push("--model", this.model);
    args.push(this.started ? "--resume" : "--session-id", this.session, message);
    const out = await run("claude", args, { cwd: this.workdir });
    this.started = true;
    return out;
  }
}

class OpenAIBrain {
  constructor(c, system, env) {
    this.url = (c.url || env.LLM_URL || "").replace(/\/+$/, "");
    this.model = c.model || env.LLM_MODEL || "";
    this.key = env.LLM_API_KEY || "";
    if (!this.url) throw new Error(`${c.id} has brain=openai but no url= (and LLM_URL is not set)`);
    this.messages = [{ role: "system", content: system }];
  }
  async say(message) {
    const messages = [...this.messages, { role: "user", content: message }];
    let res;
    try {
      res = await fetch(this.url + "/chat/completions", {
        method: "POST",
        headers: { "Content-Type": "application/json", ...(this.key ? { Authorization: `Bearer ${this.key}` } : {}) },
        body: JSON.stringify({ ...(this.model ? { model: this.model } : {}), messages, max_tokens: 4096 }),
        signal: AbortSignal.timeout(600000),
      });
    } catch (err) {
      throw new Error(`cannot reach ${this.url}: ${err.cause?.message || err.message}`);
    }
    if (!res.ok) throw new Error(`${this.url} returned ${res.status}: ${(await res.text()).slice(0, 300)}`);
    const reply = (await res.json()).choices?.[0]?.message?.content || "";
    // Only a turn that was used joins the history (see converse()).
    this.pending = [...messages, { role: "assistant", content: reply }];
    return reply;
  }
  commit() {
    if (this.pending) this.messages = this.pending;
  }
}

// setup: a parsed script (lines may be empty); header: its text, written first.
export async function converse(setup, header, { out, turns, env, log = console.log }) {
  const cast = setup.castOrder.map((id) => setup.cast[id]);
  if (cast.length < 2) throw new Error("a conversation needs at least two @cast characters");
  const workdir = await mkdtemp(join(tmpdir(), "converse-")); // empty: no project instructions leak in
  try {
    for (const c of cast) {
      if (!c.brain) throw new Error(`${c.id} has no brain (add brain=claude or brain=openai to its @cast line)`);
      const system = systemPrompt(c, cast.filter((o) => o !== c), { turns, topic: setup.topic });
      if (c.brain === "claude") c.mind = new ClaudeBrain(c, system, workdir);
      else if (c.brain === "openai") c.mind = new OpenAIBrain(c, system, env);
      else throw new Error(`${c.id}: unknown brain '${c.brain}' (use claude or openai)`);
      c.inbox = [];
    }
    const names = cast.flatMap((c) => [c.id, c.name]);
    await writeFile(out, header.trimEnd() + `\n\n# Written by: ${cast.map((c) => `${c.name} (${c.brain}${c.model ? " " + c.model : ""})`).join(", ")}. ${turns} turns each.\n\n`);

    for (let n = 0; n < turns * cast.length; n++) {
      const c = cast[n % cast.length];
      let message = n === 0 ? "[[stage: The conversation is open. You speak first.]]" : "";
      // With two speakers a message is simply what the other said.
      message += c.inbox.map((m) => (cast.length > 2 ? `[[${m.from} says:]] ${m.body}` : m.body)).join("\n\n");
      if (!message) message = "[[stage: It is your turn.]]";
      if (Math.floor(n / cast.length) === turns - 1) {
        message += `\n\n[[stage: This is ${n === turns * cast.length - 1 ? "the last turn of the conversation" : "your last turn"}.]]`;
      }
      let turn = null;
      let problem = "";
      for (let attempt = 0; attempt < 2 && !turn; attempt++) {
        try {
          const t = cleanTurn(await c.mind.say(message), names);
          if (!t.body.replace(/\[[^\]]*\]/g, "").trim()) throw new Error("empty reply");
          parseScript(`${header}\n${c.id} (${t.tone}): ${t.body}`); // must be filmable
          turn = t;
        } catch (err) {
          problem = err.message;
          log(`  [${c.name}: ${problem}${attempt === 0 ? "; trying again" : ""}]`);
        }
      }
      if (!turn) throw new Error(`${c.name} failed twice: ${problem}\n(the conversation so far is in ${out})`);
      c.mind.commit?.();
      c.inbox = [];
      for (const o of cast) if (o !== c) o.inbox.push({ from: c.name, body: turn.body });
      await appendFile(out, `${c.id} (${turn.tone}): ${turn.body}\n\n`);
      log(`${c.name} (${turn.tone}): ${turn.body}\n`);
    }
  } finally {
    await rm(workdir, { recursive: true, force: true }).catch(() => {});
  }
}
