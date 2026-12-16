// node --test video/
import assert from "node:assert/strict";
import { test } from "node:test";
import { estimateWords, matchWords } from "./align.mjs";
import { cleanTurn } from "./converse.mjs";
import { applyRules, loadRules, normalizeRules } from "./pronounce.mjs";
import { ScriptError, editLine, parseScript } from "./script.mjs";
import { Takes } from "./takes.mjs";

test("a caramel.py script parses with the built-in cast", () => {
  const s = parseScript("# hi\nMAN (serious): We need to talk.\nWOMAN: Oh? [excited] Really? [pause 500]\n  More.\n");
  assert.deepEqual(s.castOrder, ["MAN", "WOMAN"]);
  assert.equal(s.cast.WOMAN.voice, "caramel-2-female");
  assert.deepEqual(
    s.lines[1].items.map((i) => i.text || i.tone || i.ms),
    ["normal", "Oh?", "excited", "Really?", 500, "More."]
  );
});

test("cast, cuts and shots", () => {
  const s = parseScript('@cast A head=crt voice=v name="Big A" config={"theme":"green"}\n@cast B voice=w\nA: One [cut B] two [shot split] three.\n');
  assert.equal(s.cast.A.name, "Big A");
  assert.equal(s.cast.A.config, '{"theme":"green"}');
  assert.equal(s.cast.B.head, "ratchet");
  assert.deepEqual(s.lines[0].items.filter((i) => i.type === "cut" || i.type === "shot"), [
    { type: "cut", target: "B" },
    { type: "shot", mode: "split" },
  ]);
});

test("mistakes name their line", () => {
  assert.throws(() => parseScript("MAN: Hi [sing]"), /line 1: unknown tag/);
  assert.throws(() => parseScript("MAN (angry): Hi"), /line 1: unknown tone/);
  assert.throws(() => parseScript("MAN: Hi [cut BOB]"), /line 1: .*no character/);
  assert.throws(() => parseScript("BOB: Hi"), /no character called BOB/);
  assert.throws(() => parseScript("# nothing"), ScriptError);
});

test("misheard words are placed between their neighbours", () => {
  const heard = [
    { text: "Look", start: 0, end: 0.3 },
    { text: "you", start: 0.3, end: 0.5 },
    { text: "in.", start: 0.5, end: 0.7 },
    { text: "I", start: 1.2, end: 1.3 },
    { text: "am", start: 1.3, end: 1.5 },
  ];
  const { words, matched } = matchWords(["Hello", "Qwen.", "I", "am"], heard, 2);
  assert.equal(matched, 2);
  assert.equal(words[0].start, 0);
  assert.ok(words[1].start > 0 && words[1].end <= 0.7 + 1e-9);
  assert.equal(words[2].start, 1.2);
  for (let i = 1; i < words.length; i++) assert.ok(words[i].start >= words[i - 1].start);
});

test("the estimate keeps words inside the clip and in order", () => {
  const pcm = new Int16Array(48000);
  for (let i = 12000; i < 36000; i++) pcm[i] = 8000 * Math.sin(i / 20);
  const words = estimateWords(["one", "two", "three"], pcm);
  assert.ok(words[0].start >= 0.2 && words[2].end <= 1);
  assert.ok(words[0].start < words[1].start && words[1].start < words[2].start);
});

test("a model's reply is cleaned into a line the parser accepts", () => {
  const t = cleanTurn("<think>plan</think>**Qwen:** (Thinking) Well, *maybe*. (happy) Yes! <p:480> [laughs] [pause 9000] [[stage: x]] Done.", ["QWEN", "Qwen"]);
  assert.equal(t.tone, "thinking");
  assert.equal(t.body, "Well, maybe. [happy] Yes! [pause 500] [pause 3000] Done.");
  parseScript(`WOMAN (${t.tone}): ${t.body}`);
});

test("a setup file has a cast and no lines", () => {
  const src = '@topic Tabs.\n@set turns=3\n@cast A voice=v brain=claude stance="Be firm."\n@cast B voice=w brain=openai url=http://x/v1\n';
  assert.throws(() => parseScript(src), /no spoken lines/);
  const s = parseScript(src, { allowEmpty: true });
  assert.equal(s.topic, "Tabs.");
  assert.equal(s.settings.turns, 3);
  assert.equal(s.cast.A.stance, "Be firm.");
  assert.equal(s.cast.B.url, "http://x/v1");
});

test("takes: default seeds are stable, re-rolls are remembered, repeats get their own key", () => {
  const t = new Takes("/nowhere/x.takes.json");
  t.begin();
  const a = t.key("v", "normal", "Hello.");
  const b = t.key("v", "normal", "Hello.");
  assert.notEqual(a, b);
  t.begin();
  assert.equal(t.key("v", "normal", "Hello."), a);
  const first = t.get(a, 7);
  assert.deepEqual(t.get(a, 7), first);
  assert.notEqual(t.get(a, 8).seed, first.seed);
  t.set(a, 7, { seed: 123 });
  t.set(a, 7, { locked: true });
  assert.deepEqual(t.get(a, 7), { seed: 123, locked: true, takes: [first.seed, 123] });
});

test("pronunciation rules: whole words, longest first, pauses untouched, no rescans", () => {
  const rules = normalizeRules([
    { term: "doctl", spoken: "Doe cuttle" },
    { term: "d.rymcg.tech", spoken: "D dot rye mik" },
    { term: "p", spoken: "pee" },
    { term: "Doe", spoken: "WRONG" },
    { term: "DOCTL", spoken: "doe cuttle" },
    { term: " ", spoken: "x" },
  ]);
  assert.equal(rules.length, 4);
  assert.equal(rules[0].spoken, "doe cuttle");
  assert.equal(applyRules("Run Doctl, <p:500> not mydoctl, on d.rymcg.tech.", rules), "Run doe cuttle, <p:500> not mydoctl, on D dot rye mik.");
  assert.deepEqual(parseScript("@say Qwen = Chwen\nMAN: Hi Qwen.").say, [{ term: "Qwen", spoken: "Chwen" }]);
});

test("pronunciation rules: the Ratchet account's guide is the base, the tool's own file wins", async () => {
  const { mkdtemp, writeFile } = await import("node:fs/promises");
  const dir = await mkdtemp((await import("node:path")).join((await import("node:os")).tmpdir(), "say-"));
  const none = await loadRules(dir + "/own.json", dir + "/account.json");
  assert.equal(none.account, null);
  assert.equal(none.rules[0].term, "doctl");
  await writeFile(dir + "/account.json", JSON.stringify({ rules: [{ term: "Qwen", spoken: "Chwen" }, { term: "nix", spoken: "nicks" }], is_custom: true }));
  await writeFile(dir + "/own.json", JSON.stringify([{ term: "qwen", spoken: "Kwen" }]));
  const both = await loadRules(dir + "/own.json", dir + "/account.json");
  assert.deepEqual(both.rules, [{ term: "Qwen", spoken: "Kwen" }, { term: "nix", spoken: "nicks" }]);
  assert.equal(both.own.length, 1);
  assert.equal(both.account.length, 2);
});

test("editLine rewrites one clip's words and style and leaves the rest of the line alone", () => {
  const src = "# c\n@cast A voice=caramel-2-male\n@cast B voice=caramel-2-female\n\nA (happy): One two. [pause 300] [thinking] Three\n  four. [cut B] Five.\n\nB: Six.\n";
  const items = parseScript(src).lines[0].items; // tone, One, two., pause, tone, Three, four., cut, Five.
  assert.equal(items[5].text, "Three");
  // The first clip: new words, new style; the second keeps "thinking".
  let out = editLine(src, 0, [1, 2], { text: "Uno  dos.", tone: "serious" });
  assert.equal(out.split("\n")[4], "A (serious): Uno dos. [pause 300] [thinking] Three four. [cut B] Five.");
  assert.equal(out.split("\n").length, src.split("\n").length - 1);
  assert.equal(out.split("\n")[6], "B: Six.");
  // The second clip (Three .. Five., with its cut tag): the first stays happy.
  out = editLine(src, 0, [5, 8], { text: "Tres. [cut B] Cinco.", tone: "normal" });
  assert.equal(out.split("\n")[4], "A (happy): One two. [pause 300] [normal] Tres. [cut B] Cinco.");
  // Only part of a run of one style changes: the rest gets its style back.
  const one = "@cast A voice=x\nA (happy): One. [pause 300] Two.";
  assert.equal(editLine(one, 0, [1, 1], { text: "Uno.", tone: "shout" }).split("\n")[1], "A (shout): Uno. [happy] [pause 300] Two.");
  assert.throws(() => editLine(src, 0, [1, 2], { text: " ", tone: "happy" }), ScriptError);
  assert.throws(() => editLine(src, 0, [1, 2], { text: "x [bogus]", tone: "happy" }), ScriptError);
  assert.throws(() => editLine(src, 0, [1, 2], { text: "x", tone: "loud" }), ScriptError);
});

test("speech goes through Ratchet's relay when no server is set for the voice", async () => {
  const { createServer } = await import("node:http");
  const { mkdtemp, writeFile } = await import("node:fs/promises");
  const { Speech, listVoices } = await import("./tts.mjs");
  const asked = [];
  const server = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.url === "/v1/voices") return res.end(JSON.stringify({ default_voice: "Harper", voices: ["Harper", "Milo"] }));
      asked.push(JSON.parse(body));
      res.writeHead(200, { "Content-Type": "audio/pcm", "X-Sample-Rate": "24000" });
      res.end(Buffer.from(new Int16Array([100, 200, 300, 400]).buffer));
    });
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  try {
    const dir = await mkdtemp((await import("node:path")).join((await import("node:os")).tmpdir(), "relay-"));
    await writeFile(dir + "/speech.json", JSON.stringify({ url: `http://127.0.0.1:${server.address().port}/v1` }));
    const env = { RATCHET_SPEECH_INFO: dir + "/speech.json" };
    const speech = new Speech({ env, cacheDir: dir });
    assert.equal((await speech.synth("Hello.", "Milo", "normal", 5)).length, 8); // 24 kHz in, 48 kHz out
    await speech.synth("Hi.", "caramel-2-female", "happy", 5);
    assert.deepEqual(asked, [
      { input: "Hello.", voice: "Milo", tone: "normal", response_format: "pcm" },
      { input: "Hi.", voice: "caramel-2-female", tone: "happy", response_format: "pcm" },
    ]);
    assert.deepEqual(await listVoices(env), { voices: ["Harper", "Milo"], defaultVoice: "Harper" });
    // A server named for the voice is used instead of the relay.
    await assert.rejects(new Speech({ env: { ...env, PHONON_URL: "http://127.0.0.1:1/v1" }, cacheDir: dir + "/b" }).synth("Hello.", "Milo", "normal", 5), /cannot reach/);
  } finally {
    server.close();
  }
});
