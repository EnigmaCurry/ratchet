// Dialogs that stay open while others save the same record: web/settings-form.js, and the
// parts of app.js that use it. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import * as settingsForm from "./settings-form.js";
import { syncBashWritesNote } from "./bash-approval.js";

const { BOT_FIELDS, POD_FIELDS, takeRecord, settingsJSON, changedSettings, noteShown, touched, followRecord, followSkills, leaveOutUnchanged, showStaleSave, disabledSkills, mergeConfig, wireNameToSlug, noteEvent, noteGone, withEvents, latestAnswer } = settingsForm;
const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const fn = (name) => new RegExp(`^(?:async )?function ${name}\\([\\s\\S]*?^}`, "m").exec(app)[0];
const section = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));

// A form, as far as the dialogs look at it.
const text = (name, value, tagName = "INPUT") => ({ name, type: tagName === "INPUT" ? "text" : "textarea", tagName, value, defaultValue: value, events: [], dataset: {}, on: {}, addEventListener(type, f) { this.on[type] = f; }, dispatchEvent(e) { this.events.push(e.type); }, closest: () => null });
const box = (name, checked, value = "on") => ({ ...text(name, value), type: "checkbox", checked, defaultChecked: checked });
const select = (name, value) => ({ ...text(name, value, "SELECT"), type: "select-one", innerHTML: `options for ${value}`, defaultValue: undefined });
const formOf = (...els) => ({
  isConnected: true, dataset: { botId: "b1", podId: "p1" }, els, addEventListener() {},
  querySelectorAll: (sel) => (sel === 'input[name="skill"]' ? els.filter((el) => el.name === "skill") : sel === "input, select, textarea" ? els : []),
  querySelector: (sel) => els.find((el) => sel === `[name="${el.name}"]` || (el.id && sel === `#${el.id}`)) || null,
  get(name) { return els.find((el) => el.name === name); },
  title: { textContent: "" }, closest() { return { querySelector: () => this.title }; },
});

test("a record is taken whole, but for its live state", () => {
  const bot = { id: "b1", state: "thinking", tasks: [1], latest_reply_seq: 4, avatar_config: "{}", bash_writes_note: "asks", env: { A: "1" }, system_prompt: "old" };
  takeRecord(bot, { id: "b1", created_at: "x", state: "sleeping", tasks: [], env: {}, system_prompt: "new", not_known_yet: 1 }, BOT_FIELDS);
  assert.deepEqual(bot, { id: "b1", created_at: "x", state: "thinking", tasks: [1], latest_reply_seq: 4, env: {}, system_prompt: "new", not_known_yet: 1 });
});

test("a part of a record changes only what it has", () => {
  const pod = { id: "p1", egress_policy: { mode: "strict" }, env: { A: "1" }, bots: [1] };
  takeRecord(pod, { id: "p1", display_name: "New", bots: [], env: undefined }, POD_FIELDS);
  assert.deepEqual(pod, { id: "p1", display_name: "New", egress_policy: { mode: "strict" }, env: { A: "1" }, bots: [1] });
});

test("live state is no change of the settings", () => {
  const bot = { name: "a", state: "sleeping", latest_reply_seq: 1 };
  assert.equal(settingsJSON(bot, BOT_FIELDS), settingsJSON({ latest_reply_seq: 9, state: "thinking", name: "a" }, BOT_FIELDS));
  assert.notEqual(settingsJSON(bot, BOT_FIELDS), settingsJSON({ ...bot, env: { A: "1" } }, BOT_FIELDS));
  assert.deepEqual(changedSettings({ a: [1], b: { x: 1 }, c: 2 }, { a: [1], b: { x: 2 }, c: 2 }), { b: { x: 1 } });
});

test("untouched fields follow the record, a touched one and the one with the caret do not", () => {
  const form = formOf(text("name", "a"), text("description", "old"), text("env", "", "TEXTAREA"), box("speech", false), select("model", "m1"));
  noteShown(form);
  form.get("description").value = "mine";
  const now = () => formOf(text("name", "b"), text("description", "theirs"), text("env", "A=1", "TEXTAREA"), box("speech", true), select("model", "m2"));
  assert.equal(followRecord(form, now(), { active: form.get("env") }), true, "something waits");
  assert.deepEqual(form.els.map((el) => (el.type === "checkbox" ? el.checked : el.value)), ["b", "mine", "", true, "m2"]);
  assert.equal(form.get("model").innerHTML, "options for m2");
  assert.deepEqual(form.get("speech").events, ["change"]);
  assert.deepEqual(touched(form), [form.get("description")]);
  // The caret leaves the field.
  followRecord(form, now());
  assert.equal(form.get("env").value, "A=1");
  assert.equal(form.get("description").value, "mine");
});

test("a list with the focus follows: it has no caret", () => {
  const form = formOf(select("model", "m1"));
  noteShown(form);
  assert.equal(followRecord(form, formOf(select("model", "m2")), { active: form.get("model") }), false);
  assert.equal(form.get("model").value, "m2");
});

test("each skill follows for itself", () => {
  const form = formOf(box("skill", true, "a"), box("skill", true, "b"), box("skill", false, "c"));
  noteShown(form);
  form.els[1].checked = false;
  followSkills(form, ["c"], ["a", "b"]);
  assert.deepEqual(form.els.map((el) => el.checked), [false, false, true]);
  assert.deepEqual(touched(form), [form.els[1]]);
});

test("a save leaves out what nobody changed", () => {
  const form = formOf(text("name", "a"), box("on", true), text("auto_lock_hours", "12"), select("effort", "low"));
  assert.deepEqual(leaveOutUnchanged({ name: "a", on: true, lock: 1, effort: "low", other: 1 }, form, { lock: "auto_lock_hours" }), { effort: "low", other: 1 }, "a list that was not noted counts as changed");
  noteShown(form);
  form.get("on").checked = false;
  assert.deepEqual(leaveOutUnchanged({ name: "a", on: false, lock: 1, effort: "low" }, form, { lock: "auto_lock_hours" }), { on: false });
});

test("a skill that the dialog does not list stays disabled", () => {
  const form = formOf(box("skill", true, "a"), box("skill", false, "b"), box("skill", false, "by the Pod"));
  noteShown(form);
  assert.deepEqual(disabledSkills(form, ["b", "gone"]), ["b", "gone"]);
  form.els[0].checked = false;
  form.els[1].checked = true;
  assert.deepEqual(disabledSkills(form, ["b", "gone"]), ["gone", "a"]);
  assert.deepEqual(disabledSkills(form, ["a", "gone"]), ["a", "gone"]);
});

test("the options of an avatar that were not set here stay as they are stored", () => {
  const known = { ratchetTheme: "amber", ratchetColors: { a: 1 } };
  const stored = { ratchetTheme: "lime", ratchetColors: { a: 2 }, shader: "s" };
  // Another head alone: the options of that head are new, those of the old one stay.
  assert.deepEqual(mergeConfig({ stored, known, shown: known, now: { ...known, preset: "agent" }, chosen: false }), { ...stored, preset: "agent" });
  // The values that a head starts with do not replace those that someone set meanwhile.
  assert.deepEqual(mergeConfig({ stored: { preset: "guard" }, known: {}, shown: {}, now: { preset: "agent", shape: "oval" }, chosen: false }), { preset: "guard", shape: "oval" });
  // One option, set here, and one taken away.
  assert.deepEqual(mergeConfig({ stored, known, shown: { ...known, headShape: "crt" }, now: { ratchetTheme: "red", headShape: "crt" }, chosen: true }), { ratchetTheme: "red", shader: "s" });
});

// names is a slug and a display name, and types a slug by its keys.
function names(slug, display) {
  const form = formOf(text("name", slug), text("display_name", display));
  noteShown(form);
  const [s, d] = form.els;
  wireNameToSlug(s, d, (t) => t.toLowerCase());
  return { s, d, type(value) { s.value = value; s.on.input(); } };
}

test("a display name goes along with the slug only while it is the same", () => {
  const same = names("tester", "Tester");
  same.type("tester-");
  same.type("tester-c");
  assert.equal(same.d.value, "tester-c");
  const other = names("tester", "My tester");
  other.type("tester-c");
  assert.equal(other.d.value, "My tester");
  const typed = names("tester", "tester");
  typed.d.value = "tester";
  typed.d.on.input();
  typed.type("tester-c");
  assert.equal(typed.d.value, "tester", "what the user typed stays");
  // It has followed another window since the dialog was opened.
  const followed = names("tester", "tester");
  followed.d.value = followed.d._shown = "By tab 1";
  followed.type("tester-c");
  assert.equal(followed.d.value, "By tab 1");
});

// tab is a browser tab with the dialog of bot b1 open. It shows what the tab knew of it.
function tab(known) {
  const kv = (t) => Object.fromEntries(t.split("\n").filter(Boolean).map((l) => l.split("=")));
  const render = (b) => formOf(text("name", b.name), ...("temperature" in b ? [text("temperature", b.temperature > 0 ? String(b.temperature) : "")] : []), Object.assign(text("display_name", b.display_name || ""), { id: "bot-display-name-input" }), ...(b.skills || []).map((n) => box("skill", !(b.disabled_skills || []).includes(n), n)), Object.assign(text("rat_theme", JSON.parse(b.avatar_config || "{}").ratchetTheme || ""), { id: "bot-rat-theme" }), text("description", b.description), text("system_prompt", b.system_prompt, "TEXTAREA"), Object.assign(text("env", Object.entries(b.env).map((e) => e.join("=")).join("\n"), "TEXTAREA"), { id: "bot-env" }));
  const p = {
    ...settingsForm, syncBashWritesNote: (_el, b) => { p.note = b.bash_writes_note || ""; }, note: "", sent: [], bot: known, structuredClone, setTimeout: (f) => { p.later = f; return 1; }, clearTimeout() {}, Event,
    status: { style: {} }, document: { activeElement: null, querySelector: (sel) => (sel === "#bot-autosave-status" ? p.status : null), createElement: () => ({ set innerHTML(form) { this.content = form; } }) },
    findBot: () => p.bot, findPodForBot: () => ({ id: "p1" }), isPodLocked: () => false, openBotModal: render, esc: String, kvToObj: kv, toast: (m) => { p.toasted = m; },
    parseAvatarConfigObject: (t) => JSON.parse(t || "{}"),
    collectBotBody: (f) => ({ ...("temperature" in f._botRecord ? { temperature: parseFloat(f.get("temperature").value) || 0 } : {}), disabled_skills: disabledSkills(f, f._botRecord.disabled_skills), avatar_config: JSON.stringify({ ...JSON.parse(f._botRecord.avatar_config || "{}"), ratchetTheme: f.get("rat_theme").value }), display_name: f.get("display_name").value, name: f.get("name").value, description: f.get("description").value, system_prompt: f.get("system_prompt").value, env: kv(f.get("env").value) }),
    api: async (_url, { body } = {}) => {
      if (!body) return { ...structuredClone(p.bot), created_at: "x", ...structuredClone(p.server || {}) };
      p.sent.push(JSON.parse(JSON.stringify(body)));
      if (p.echo) { // the event of this save, before its answer
        takeRecord(p.bot, { ...structuredClone(p.bot), created_at: "x", ...body }, BOT_FIELDS);
        p.follow();
        p.echo();
      }
      if (p.fail) throw p.fail;
      return { ...structuredClone(p.bot), created_at: "x", ...structuredClone(p.server || {}), ...body };
    },
  };
  vm.runInNewContext(`${section("const BOT_AUTOSAVE_TYPING_MS", "// Called before the modal's contents")}\n${fn("sameEnv")}
${fn("showDialogName")}
Object.assign(globalThis, { wire: wireBotAutosave, save: () => runBotAutosave(botAutosave), follow: followOpenBotDialog, settle: settleBotForm });`, p);
  p.form = render(known);
  p.wire(p.form, known);
  wireNameToSlug(p.form.get("name"), p.form.get("display_name"), String);
  p.slug = (value) => { p.form.get("name").value = value; p.form.get("name").on.input(); };
  return p;
}
const EMPTY = { id: "b1", pod_id: "p1", name: "b", description: "", system_prompt: "", env: {} };

test("a tab that knows an old bot changes only what was changed in it (#246)", async () => {
  const p = tab({ ...EMPTY });
  p.server = { env: { TOKEN: "x" }, system_prompt: "Be kind.", bash_writes_note: "asks" }; // saved by another tab
  p.form.get("description").value = "hello";
  await p.save();
  assert.deepEqual(p.sent, [{ description: "hello" }]);
  // The answer has the rest, which the dialog now shows.
  assert.equal(p.form.get("env").value, "TOKEN=x");
  assert.equal(p.form.get("system_prompt").value, "Be kind.");
  assert.equal(p.note, "asks");
  await p.save();
  assert.equal(p.sent.length, 1, "what followed is not sent");
  p.server = { bash_writes_note: undefined };
  delete p.bot.bash_writes_note;
  p.form.get("env").value = "";
  await p.save();
  assert.deepEqual(p.sent[1], { env: {} }, "emptied here on purpose");
  assert.equal(p.note, "");
});

test("an update from elsewhere waits for the field with the caret, and is not undone by it", async () => {
  const p = tab({ ...EMPTY, description: "old" });
  p.document.activeElement = p.form.get("description");
  takeRecord(p.bot, { ...EMPTY, created_at: "x", description: "theirs", system_prompt: "theirs" }, BOT_FIELDS);
  p.follow();
  assert.equal(p.form.get("description").value, "old");
  assert.equal(p.form.get("system_prompt").value, "theirs");
  await p.save();
  assert.deepEqual(p.sent, [], "a field that only waits is not sent");
  p.document.activeElement = null;
  p.follow();
  assert.equal(p.form.get("description").value, "theirs");
});

test("a field that was typed in stays, is sent, and wins", async () => {
  const p = tab({ ...EMPTY });
  p.form.get("description").value = "mine";
  takeRecord(p.bot, { ...EMPTY, created_at: "x", name: "renamed", description: "theirs" }, BOT_FIELDS);
  p.follow();
  assert.equal(p.form.get("description").value, "mine");
  await p.save();
  assert.deepEqual(p.sent, [{ description: "mine" }]);
});

test("a save that failed is sent again with the next one", async () => {
  const p = tab({ ...EMPTY });
  p.form.get("description").value = "mine";
  p.fail = new Error("offline");
  await p.save();
  assert.equal(p.toasted, "offline");
  p.fail = null;
  p.form.get("name").value = "c";
  await p.save();
  assert.deepEqual(p.sent[1], { name: "c", description: "mine" });
});

test("what the dialog loads into a field is not sent, what the user changed meanwhile is", async () => {
  const p = tab({ ...EMPTY });
  p.form.get("description").value = "mine";
  p.settle(p.form, () => { p.form.get("system_prompt").value = "filled in"; });
  await p.save();
  assert.deepEqual(p.sent, [{ description: "mine" }]);
});

test("a new slug leaves a display name that another tab set, with events and without", async () => {
  const known = { ...EMPTY, name: "tester", display_name: "tester" };
  const live = tab({ ...known });
  takeRecord(live.bot, { ...known, created_at: "x", display_name: "By tab 1" }, BOT_FIELDS);
  live.follow();
  assert.equal(live.form.title.textContent, "Bot · By tab 1");
  live.slug("tester-c");
  await live.save();
  assert.deepEqual(live.sent, [{ name: "tester-c" }]);
  // The event comes while the slug is typed.
  const typing = tab({ ...known });
  typing.slug("tester-c");
  takeRecord(typing.bot, { ...known, created_at: "x", display_name: "By tab 1" }, BOT_FIELDS);
  typing.follow();
  assert.equal(typing.form.get("display_name").value, "By tab 1");
  await typing.save();
  assert.deepEqual(typing.sent, [{ name: "tester-c" }]);
  // No event came.
  const cut = tab({ ...known });
  cut.server = { display_name: "By tab 1" };
  cut.slug("tester-c");
  await cut.save();
  assert.deepEqual(cut.sent, [{ name: "tester-c" }]);
  assert.equal(cut.form.get("display_name").value, "By tab 1");
  // Nobody set another: it goes along.
  const alone = tab({ ...known });
  alone.slug("tester-c");
  await alone.save();
  assert.deepEqual(alone.sent, [{ display_name: "tester-c", name: "tester-c" }]);
  await alone.save();
  assert.equal(alone.sent.length, 1);
});

test("a skill or an avatar option saved without events changes only itself", async () => {
  const p = tab({ ...EMPTY, skills: ["s1", "s2"], disabled_skills: ["unlisted"], avatar_config: '{"ratchetTheme":"amber"}' });
  p.server = { disabled_skills: ["unlisted", "s2", "unlisted 2"], avatar_config: '{"ratchetTheme":"amber","chestIcon":"bolt"}' };
  p.form.els.find((el) => el.value === "s1").checked = false;
  p.form.get("rat_theme").value = "red";
  await p.save();
  assert.deepEqual(p.sent, [{ disabled_skills: ["unlisted", "s2", "unlisted 2", "s1"], avatar_config: '{"ratchetTheme":"red","chestIcon":"bolt"}' }]);
  assert.equal(p.form.els.find((el) => el.value === "s2").checked, false, "the box follows");
  await p.save();
  assert.equal(p.sent.length, 1, "it is not sent again");
});

test("nor is it sent again from a dialog that was closed", async () => {
  const p = tab({ ...EMPTY, skills: ["s1"], disabled_skills: ["unlisted"] });
  p.server = { disabled_skills: ["unlisted", "more"] };
  p.form.els.find((el) => el.value === "s1").checked = false;
  p.form.isConnected = false;
  await p.save();
  await p.save();
  assert.deepEqual(p.sent, [{ disabled_skills: ["unlisted", "more", "s1"] }]);
});

test("the heading and the name field of a Pod's dialog follow its name, also of a locked Pod", () => {
  const form = formOf(text("display_name", "Look"));
  noteShown(form);
  form.dataset.podId = "p1";
  form._podSeen = {};
  const pod = { id: "p1", slug: "look", display_name: "A & <b>" };
  const p = { ...settingsForm, document: { activeElement: null }, $: () => ({ querySelector: () => form }), state: { pods: [pod] }, isPodLocked: () => true };
  vm.runInNewContext(`${fn("showDialogName")}\n${fn("followOpenPodDialog")}\nglobalThis.follow = followOpenPodDialog;`, p);
  const name = form.get("display_name");
  p.follow();
  assert.equal(form.title.textContent, "Pod · A & <b>");
  assert.equal(name.value, "A & <b>");
  assert.deepEqual(touched(form), []);
  p.document.activeElement = name;
  pod.display_name = "B";
  p.follow();
  assert.equal(name.value, "A & <b>", "the caret is in it");
  p.document.activeElement = null;
  p.follow();
  assert.equal(name.value, "B");
  name.value = "mine";
  pod.display_name = "C";
  p.follow();
  assert.equal(name.value, "mine");
  assert.doesNotMatch(app, /openModal\([^\n]*`(?:Pod|Bot) · \$\{esc\(/, "openModal escapes the title itself");
});

test("the event of a save that comes before its answer is no change by someone else", async () => {
  const p = tab({ ...EMPTY, name: "tester", display_name: "tester" });
  p.echo = () => {};
  p.document.activeElement = p.form.get("display_name"); // Tab was pressed after the slug
  p.slug("abc");
  await p.save();
  assert.equal(p.form.get("display_name").value, "abc");
  assert.equal(p.form.title.textContent, "Bot · abc");
  await p.save(); // the dialog is closed
  assert.deepEqual(p.sent, [{ display_name: "abc", name: "abc" }]);
});

test("so with every other field, with the caret in it or not", async () => {
  for (const name of ["name", "display_name", "description", "system_prompt", "env", "rat_theme"]) for (const caret of [true, false]) {
    const p = tab({ ...EMPTY });
    p.echo = () => {};
    const el = p.form.get(name);
    if (caret) p.document.activeElement = el;
    el.value = name === "env" ? "B=1\nA=2" : "new";
    const { value } = el;
    await p.save();
    p.document.activeElement = null;
    p.follow();
    await p.save();
    assert.equal(p.sent.length, 1, name);
    assert.equal(el.value, value, name);
  }
});

test("what is changed back while a save is under way is sent after it", async () => {
  const p = tab({ ...EMPTY, description: "old", skills: ["s1"] });
  const skill = p.form.get("skill");
  p.form.get("description").value = "new";
  skill.checked = false;
  p.echo = () => { p.form.get("description").value = "old"; skill.checked = true; p.follow(); };
  await p.save();
  assert.equal(p.form.get("description").value, "old");
  assert.equal(skill.checked, true);
  p.echo = null;
  await p.save();
  assert.deepEqual(p.sent[1], { disabled_skills: [], description: "old" });
});

test("what others save while a save is under way is shown when it has ended, also when it failed", async () => {
  for (const fail of [null, new Error("offline")]) {
    const p = tab({ ...EMPTY });
    p.echo = () => { takeRecord(p.bot, { ...structuredClone(p.bot), system_prompt: "theirs" }, BOT_FIELDS); p.follow(); };
    p.fail = fail;
    p.form.get("description").value = "mine";
    await p.save();
    assert.equal(p.form.get("system_prompt").value, "theirs");
    assert.equal(p.form.get("description").value, "mine");
  }
});

// late answers a save of this tab only after another tab saved more, with the events of both
// in the order of saved (#252). It returns the requests.
function late(p, theirs, saved = ["mine", "theirs"]) {
  const asked = [];
  const stored = { ...structuredClone(p.bot), created_at: "x" };
  const store = (values) => { Object.assign(stored, values); return structuredClone(stored); };
  p.api = async (_url, { body } = {}) => {
    asked.push(body ? structuredClone(JSON.parse(JSON.stringify(body))) : "GET");
    if (!body) return structuredClone(stored);
    let answer;
    for (const who of saved) {
      const record = store(who === "mine" ? body : theirs);
      if (who === "mine") answer = record;
      noteEvent(record);
      takeRecord(p.bot, record, BOT_FIELDS);
      p.follow();
    }
    return answer;
  };
  return asked;
}

test("an answer that comes after a newer save of another tab does not hide that (#252)", async () => {
  const p = tab({ ...EMPTY });
  const asked = late(p, { env: { THEIRS: "1" } });
  p.form.get("description").value = "mine";
  await p.save();
  assert.equal(p.form.get("env").value, "THEIRS=1");
  assert.equal(p.form.get("description").value, "mine");
  assert.deepEqual(p.bot.env, { THEIRS: "1" });
  assert.deepEqual(asked, [{ description: "mine" }, "GET"]);
  p.form.get("env").value += "\nMINE=1";
  late(p, {}, ["mine"]);
  await p.save();
  assert.deepEqual(p.bot.env, { THEIRS: "1", MINE: "1" }, "nothing of theirs is lost");
});

test("a refused temperature is not called saved, and of 0 the page says what it means (#259)", async () => {
  const p = tab({ ...EMPTY, temperature: 0.4 });
  const t = p.form.get("temperature");
  t.value = "-1";
  p.fail = Object.assign(new Error("temperature must be from 0 to 2"), { status: 400 });
  await p.save();
  assert.equal(p.status.textContent, "Not saved: temperature must be from 0 to 2");
  assert.equal(t.value, "-1", "it stays to be corrected");
  p.fail = null;
  t.value = "0";
  await p.save();
  assert.deepEqual(p.sent.at(-1), { temperature: 0 });
  assert.equal(p.status.textContent, "Saved. Temperature 0 means the model's default");
  assert.equal(t.value, "");
  t.value = "0"; // nothing to save, but the same question
  p.status.textContent = "";
  await p.save();
  assert.match(p.status.textContent, /0 means the model's default/);
  for (const v of ["1", ""]) {
    t.value = v;
    await p.save();
    assert.equal(p.status.textContent, "Saved");
  }
  assert.match(app, /name="temperature" min="0" max="2" /);
});

test("the same field, saved by the other tab last, shows what is stored", async () => {
  const p = tab({ ...EMPTY });
  late(p, { description: "theirs" });
  p.form.get("description").value = "mine";
  await p.save();
  assert.equal(p.form.get("description").value, "theirs");
  await p.save();
  assert.equal(p.bot.description, "theirs", "nor is it sent back");
});

test("a save that came last is shown at once, without another question", async () => {
  for (const saved of [["mine"], ["theirs", "mine"]]) {
    const p = tab({ ...EMPTY });
    const asked = late(p, { env: { THEIRS: "1" } }, saved);
    p.form.get("description").value = "mine";
    await p.save();
    assert.deepEqual(asked, [{ description: "mine" }]);
    assert.equal(p.form.get("description").value, "mine");
    assert.equal(p.form.get("env").value, saved.length > 1 ? "THEIRS=1" : "");
  }
});

test("an answer is compared with the events that came while it was awaited", async () => {
  const at = (v, more) => ({ id: "p1", created_at: "x", env: { V: v }, ...more });
  const ask = (answer, ...events) => async () => { events.forEach(noteEvent); if (answer instanceof Error) throw answer; return answer; };
  const latest = async (...asks) => (await latestAnswer("p1", POD_FIELDS, ...asks)).env.V;
  noteEvent(at("before"));
  assert.equal(await latest(ask(at("1")), ask(at("not asked"))), "1");
  assert.equal(await latest(ask(at("1"), { id: "p1", env: {} }, at("other", { id: "p2" }))), "1", "a part of a record, another record");
  assert.equal(await latest(ask(at("1"), at("1", { quota_cpu_cap: 2 })), ask(at("not asked"))), "1");
  assert.equal(await latest(ask(at("1"), at("2")), ask(at("3"))), "3");
  assert.equal(await latest(ask(at("1"), at("2")), ask(at("3"), at("4"))), "4", "saved again meanwhile");
  assert.equal(await latest(ask(at("1"), at("2")), ask(new Error("offline"))), "2");
  await assert.rejects(latest(ask(new Error("refused"), at("2")), ask(at("3"))), /refused/);
  const { events } = await withEvents(ask(null, at("5")));
  noteEvent(at("after"));
  assert.equal(events.get("p1").env.V, "5", "nothing is kept once nobody waits");
});

test("a dialog and the list of Pods do not take an answer that is older than an event", async () => {
  const newer = { id: "b1", created_at: "x", env: { NEW: "1" } };
  const p = opener(async () => { noteEvent(newer); return { id: "b1", created_at: "x", env: {} }; });
  await p.open();
  assert.deepEqual(p.opened, [newer]);

  let shown;
  const page = {
    withEvents, takeRecord, BOT_FIELDS, POD_FIELDS, state: { pods: [] }, isPodLocked: (x) => Boolean(x.locked), nestedTasks: () => [], fetchMissingPodServices() { shown = structuredClone(page.state.pods); throw new Error("enough"); },
    api: async () => {
      noteEvent(newer);
      for (const id of ["p1", "p2"]) noteEvent({ id, created_at: "x", env: { NEW: "1" } });
      return [{ id: "p1", created_at: "x", env: {}, bots: [{ id: "b1", created_at: "x", env: {}, state: "thinking" }] }, { id: "p2", created_at: "x", env: {}, locked: true }];
    },
  };
  for (const name of ["forgetFilesOfGonePods", "forgetPreviewOfGonePods", "syncPodSettingsHints", "followVMStatus", "applyBotState", "purgeLockedPodClientState", "rearmParkedFilesTilePreviews", "toast"]) page[name] = () => {};
  vm.runInNewContext(`${fn("takeVMStatus")}\n${fn("takeListedBots")}\n${fn("refreshPods")}\nglobalThis.refresh = refreshPods;`, page);
  await page.refresh();
  assert.deepEqual(shown.map((x) => x.env), [{ NEW: "1" }, {}], "a locked Pod shows nothing");
  assert.deepEqual(shown[0].bots, [{ ...newer, state: "thinking" }]);
});

test("the bots fetched after an unlock are no older than the events that came meanwhile (#257)", async () => {
  const bot = (id, more) => ({ id, pod_id: "p1", created_at: "x", env: {}, ...more });
  const task = (id, more) => bot(id, { kind: "task", parent_bot_id: "b1", ...more });
  const pod = { id: "p1", locked: true, vm_status: { state: "locked", locked: true } };
  let answer;
  const page = {
    withEvents, takeRecord, BOT_FIELDS, state: { pods: [pod], closedPods: new Set(), threads: new Map(), tileRoot: null }, console,
    isPodLocked: (x) => Boolean(x.locked), nestedTasks: (b) => b.tasks || [], isTaskBot: (b) => b.kind === "task", findPodForBot: () => pod,
    taskMetadataFromRecord: (r) => ({ task_title: r.task_title || "" }), collectTileLeaves: () => [], getVisibleTileBotIds: () => [], selectedPod: () => null,
    api: async () => answer,
  };
  for (const name of ["resetUnlockedWorkspaceState", "persistClosedPods", "applyBotState", "reconcileUnread", "reconcileTileTreeWithPods", "renderSidebar", "renderHeader", "sendPresence", "syncWorkspacePane"]) page[name] = () => {};
  vm.runInNewContext(`${fn("takeTaskRecord")}\n${fn("takeListedBots")}\n${fn("upsertBotOrTaskInPods")}\n${fn("applyUnlockedPodState")}\nglobalThis.unlocked = applyUnlockedPodState;`, page);
  const unlock = async (...events) => {
    pod.locked = true;
    pod.env = { OF_EVENT: "1" };
    answer = { id: "p1", env: { FETCHED: "1" }, bots: [bot("b1", { display_name: "old", state: "thinking", tasks: [task("t1", { task_title: "old", task_status: "open" }), task("t2", {})] }), bot("b2", {})] };
    page.unlocked("p1", {});
    for (const e of events) (typeof e === "string" ? noteGone : noteEvent)(e);
    await new Promise((r) => setTimeout(r));
    return pod;
  };
  await unlock();
  assert.deepEqual([pod.env, pod.bots[0].display_name], [{ FETCHED: "1" }, "old"]);
  await unlock(bot("b1", { display_name: "new", state: "sleeping" }), task("t1", { task_title: "new", task_status: "closed" }), task("t2", {}), "t2", "b2", bot("b3", {}), task("t3", {}), bot("other", { pod_id: "p2" }),
    { id: "p1", created_at: "x", env: { OF_EVENT: "1" } });
  assert.deepEqual(pod.env, { OF_EVENT: "1" });
  assert.deepEqual(pod.bots.map((b) => b.id), ["b1", "b3"]);
  assert.deepEqual([pod.bots[0].display_name, pod.bots[0].state], ["new", "thinking"]);
  assert.deepEqual(pod.bots[0].tasks.map((t) => [t.id, t.task_title, t.task_status]), [["t1", "new", "closed"], ["t3", undefined, undefined]]);
  await unlock({ id: "p1", created_at: "x", locked: true });
  assert.deepEqual(pod.env, { FETCHED: "1" }, "an event of the locked Pod has none");
});

test("a saved skill of a Pod does not hide what another tab saved after it", async () => {
  const pod = { id: "p1", disabled_skills: [] };
  let stored = { id: "p1", created_at: "x", disabled_skills: [] };
  const p = {
    latestAnswer, POD_FIELDS, state: { pods: [pod] }, toast() {}, api: async (_url, opts) => {
      if (!opts) return stored;
      const answer = { ...stored, disabled_skills: [...opts.body.disabled_skills] };
      noteEvent(answer);
      noteEvent(stored = { ...answer, disabled_skills: [...answer.disabled_skills, "theirs"] });
      return answer;
    },
  };
  vm.runInNewContext(`${fn("togglePodSkill")}\nglobalThis.toggle = togglePodSkill;`, p);
  await p.toggle("p1", { value: "b", checked: false });
  assert.deepEqual(pod.disabled_skills, ["b", "theirs"]);
});

test("a cleared temperature or working directory is sent as the default, half a number is not (#251)", () => {
  const values = { temperature: "", default_cwd: "", context_window: "" };
  const temperature = { validity: { badInput: false } };
  const form = { dataset: { botId: "b1" }, _botRecord: { id: "b1", temperature: 0.4 }, querySelector: (sel) => (sel === '[name="temperature"]' ? temperature : null) };
  const p = { form, FormData: class { get(k) { return values[k] ?? null; } }, normalizeAvatarHead: String, parseAvatarConfigObject: () => ({}), PHOSPHOR_THEME_KEYS: {} };
  vm.runInNewContext(`${fn("collectBot")}\nglobalThis.collect = () => collectBot(form);`, p);
  const sent = () => { const b = JSON.parse(JSON.stringify(p.collect())); return [b.temperature, b.default_cwd]; };
  assert.deepEqual(sent(), [0, ""]);
  Object.assign(values, { temperature: "0.7", default_cwd: "/workspace/a" });
  assert.deepEqual(sent(), [0.7, "/workspace/a"]);
  values.temperature = "";
  temperature.validity.badInput = true; // "-"
  assert.deepEqual(sent(), [0.4, "/workspace/a"]);
  // An existing bot without one shows none.
  assert.match(app, /name="temperature" min="0" max="2" step="0\.1" value="\$\{isNew \? 0\.7 : b\.temperature > 0 \?/);
});

// opener is a page whose dialogs open on what api answers.
function opener(api) {
  const p = { toasts: [], opened: [], state: {}, root: { firstElementChild: null }, $: () => p.root, api, toast: (m) => p.toasts.push(m), takeRecord, latestAnswer, BOT_FIELDS, POD_FIELDS, bot: { id: "b1", env: {} }, findBot: () => p.bot, openBotModal: (b) => p.opened.push(structuredClone(b)) };
  vm.runInNewContext(`${fn("latestThen")}\n${fn("openBotSettings")}\nglobalThis.open = () => openBotSettings(bot, "p1");`, p);
  return p;
}

test("a dialog opens on what the server has", async () => {
  const p = opener(async (url) => {
    assert.equal(url, "/api/bots/b1");
    return { id: "b1", created_at: "x", env: { A: "1" }, system_prompt: "new" };
  });
  await p.open();
  assert.deepEqual(p.opened, [{ id: "b1", created_at: "x", env: { A: "1" }, system_prompt: "new" }]);
});

test("it does not open on old values, only a locked Pod's opens as it is", async () => {
  const p = opener(async () => { throw Object.assign(new Error("offline"), { status: 0 }); });
  await p.open();
  assert.equal(p.opened.length, 0);
  assert.match(p.toasts[0], /could not be loaded: offline/);
  const locked = opener(async () => { throw Object.assign(new Error("locked"), { status: 423 }); });
  await locked.open();
  assert.equal(locked.opened.length, 1);
});

test("it does not open over a dialog that was opened meanwhile, and once for two clicks", async () => {
  const p = opener(async () => { p.root.firstElementChild = {}; return p.bot; });
  await p.open();
  assert.equal(p.opened.length, 0);
  const twice = opener(async () => twice.bot);
  await Promise.all([twice.open(), twice.open()]);
  assert.equal(twice.opened.length, 1);
});

test("the settings of a bot or a Pod that exists are opened only that way", () => {
  const calls = [...app.matchAll(/^.*\bopen(?:Bot|Pod)Modal\((?!null).*$/gm)].map((m) => m[0]).filter((line) => !/^function |htmlOnly: true/.test(line));
  assert.equal(calls.length, 2, calls.join("\n"));
  for (const line of calls) assert.match(line, /^  return latestThen\(/);
  assert.match(fn("handleSSEEvent"), /"bot_updated", "pod_updated"\]\.includes\(ev\.type\)\) noteEvent\(ev\.payload\)/);
});

test("a click on a Pod's skill starts from the list of the server", async () => {
  let stored = ["a"];
  const sent = [];
  const p = {
    latestAnswer, POD_FIELDS, state: { pods: [{ id: "p1", disabled_skills: [] }] }, toast() {}, api: async (_url, opts) => {
      if (!opts) return { disabled_skills: [...stored] };
      sent.push(stored = [...opts.body.disabled_skills]);
      return {};
    },
  };
  vm.runInNewContext(`${fn("togglePodSkill")}\nglobalThis.toggle = togglePodSkill;`, p);
  await Promise.all([p.toggle("p1", { value: "b", checked: false }), p.toggle("p1", { value: "c", checked: false })]);
  assert.deepEqual(sent, [["a", "b"], ["a", "b", "c"]]);
});

test("a refused save is said in the form until it is taken away", () => {
  const made = () => ({ dataset: {}, style: {}, attrs: {}, setAttribute(k, v) { this.attrs[k] = v; }, replaceChildren(...c) { this.children = c; }, remove() { form.box = null; } });
  const form = { box: null, ownerDocument: { createElement: made }, querySelector: () => form.box, prepend(el) { form.box = el; } };
  showStaleSave(form, "one <b>");
  assert.equal(form.box.attrs.role, "alert");
  assert.equal(form.box.children[0].textContent, "⚠ one <b>");
  const first = form.box;
  showStaleSave(form, "two");
  assert.equal(form.box, first);
  showStaleSave(form, "");
  assert.equal(form.box, null);
});
