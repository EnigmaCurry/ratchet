// A settings dialog that stays open while others change the same record.
//
// The page keeps a record (a bot, a Pod) and a dialog shows it. Two rules keep one tab from
// undoing what another one saved: a save sends only what was changed in this dialog, and a
// field that was not changed here follows the record. Covered by web/settings-form.test.mjs.

// How a page takes a whole record from the server, a bot or a Pod. Every field is taken as
// it comes, but for:
//   live     never taken: other events, or other parts of the page, keep them
//   kept     left out by the server when it does not know them, so the old value stays
//   emptied  left out by the server when they are empty, so the old value goes
// internal/ui/settings_form_test.go fails when a field that the server can leave out is in
// none of them.
export const BOT_FIELDS = {
  live: ["state", "current_activity", "state_seq", "tasks"],
  kept: ["latest_reply_seq"],
  emptied: ["vision_model", "avatar_config", "bash_writes_note", "active_checkpoint_id"],
};
export const POD_FIELDS = {
  live: ["bots", "vm_status", "locked", "privileged_active", "privileged_restart_required", "pending_approval_count", "pending_boot_approval_count", "boot_files_asked"],
  kept: ["owner_user_id", "member_role", "services_summary", "sandbox_image_status", "quota_cpu_cap", "quota_memory_cap_mb"],
  emptied: ["extra_packages", "egress_policy", "bash_approval_policy", "bash_writes_note"],
};

// takeRecord puts what the server sent into record. A part of a record, which has no
// created_at, changes only the fields that it has.
export function takeRecord(record, sent, fields) {
  for (const [key, value] of Object.entries(sent)) {
    if (value !== undefined && !fields.live.includes(key)) record[key] = value;
  }
  if ("created_at" in sent) for (const key of fields.emptied) if (!(key in sent)) delete record[key];
  return record;
}

// The records of the events that came while an answer of the server was awaited, by id, for
// each such wait. Without one nothing is kept: a Pod can be locked by then.
const waits = new Set();

// noteEvent is told of each event with a whole record. A part of one says nothing here.
export function noteEvent(record) {
  if (record && record.id && "created_at" in record) for (const events of waits) events.set(record.id, record);
}

// noteGone is told of each record that was deleted.
export function noteGone(id) {
  if (!id) return;
  for (const events of waits) {
    events.delete(id);
    events.gone.add(id);
  }
}

// withEvents returns the answer of ask() and the last event of each record that came
// meanwhile, with the ids of those deleted meanwhile as events.gone. The answer can be older
// than those: they come another way.
export async function withEvents(ask) {
  const events = Object.assign(new Map(), { gone: new Set() });
  waits.add(events);
  try {
    return { answer: await ask(), events };
  } finally {
    waits.delete(events);
  }
}

// latestAnswer returns the record id as ask() has it, a save or a fetch, or as it is by now
// if someone else saved it meanwhile. Of an event that is not the same as the answer nobody
// can tell whether it is older, so fetch() asks once more. An event that comes during a
// fetch wins: if it was the older one, the event of the newer one is still to come.
export async function latestAnswer(id, fields, ask, fetch = null) {
  const { answer, events } = await withEvents(ask);
  const event = events.get(id);
  if (!event || !answer || settingsJSON(event, fields) === settingsJSON(answer, fields)) return answer;
  if (!fetch) return event;
  try {
    return await latestAnswer(id, fields, fetch);
  } catch {
    return event; // the save itself went well
  }
}

// settingsJSON is a record without what is no setting, to see whether one changed.
export function settingsJSON(record, fields) {
  const skip = [...fields.live, ...fields.kept, "active_schedule_count", "sort_order"];
  return JSON.stringify(Object.entries(record || {}).filter(([key]) => !skip.includes(key)).sort(([a], [b]) => (a < b ? -1 : 1)));
}

// changedSettings is what of now is not as in saved.
export function changedSettings(now, saved) {
  return Object.fromEntries(Object.entries(now).filter(([key, value]) => JSON.stringify(value) !== JSON.stringify(saved[key])));
}

const isBox = (el) => el.type === "checkbox" || el.type === "radio";
export const controlValue = (el) => (isBox(el) ? el.checked : el.value);
const controls = (root) => [...root.querySelectorAll("input, select, textarea")].filter((el) => !["file", "button", "submit"].includes(el.type));
const controlKey = (el) => (el.dataset && el.dataset.ratColor ? `color ${el.dataset.ratColor}` : el.name || el.id);

// noteShown notes what the controls show as what the record says. touched are those that
// show something else since: the user, or a button, changed them.
export function noteShown(root) {
  for (const el of controls(root)) el._shown = controlValue(el);
}
const isTouched = (el) => el._shown !== undefined && el._shown !== controlValue(el);
export const touched = (root) => controls(root).filter(isTouched);
export const untouched = (root) => controls(root).filter((el) => !isTouched(el));

const hasCaret = (el) => el.tagName === "TEXTAREA" || (el.tagName === "INPUT" && !isBox(el) && el.type !== "color");

function show(el, fresh) {
  if (isBox(el)) {
    el.checked = el.defaultChecked = fresh.checked;
    return;
  }
  if (el.tagName === "SELECT") el.innerHTML = fresh.innerHTML;
  else el.defaultValue = fresh.defaultValue;
  el.value = fresh.value;
}

// followRecord gives each untouched control of form the value of its twin in fresh, the same
// form made from the record as it is now. The control with the caret stays as it is, and the
// result says whether one was left as it is. same(el, twin) says that two values mean the same.
export function followRecord(form, fresh, { active = null, same = () => false } = {}) {
  const twins = new Map(controls(fresh).map((el) => [controlKey(el), el]));
  const own = touched(form).map((el) => [el, controlValue(el)]);
  const clean = untouched(form);
  let left = own.length > 0; // they follow once they are saved, or as they were again
  const follow = [];
  for (const el of clean) {
    const twin = el.name === "skill" ? null : twins.get(controlKey(el));
    if (!twin || controlValue(twin) === controlValue(el) || same(el, twin)) continue;
    if (el === active && hasCaret(el)) left = true;
    else follow.push([el, twin]);
  }
  for (const [el, twin] of follow) show(el, twin);
  // The rest of the dialog goes by these events. Their handlers can set other fields.
  for (const [el] of follow) el.dispatchEvent(new Event("change"));
  for (const [el, twin] of follow) show(el, twin);
  for (const [el, value] of own) if (isBox(el)) el.checked = value; else el.value = value;
  for (const el of clean) el._shown = controlValue(el);
  return left;
}

// followSkills sets the box of each skill that is disabled in only one of the two lists, if
// the user has not touched it.
export function followSkills(root, before, after) {
  const was = new Set(before || []);
  const is = new Set(after || []);
  for (const el of root.querySelectorAll('input[name="skill"]')) {
    if (was.has(el.value) === is.has(el.value) || isTouched(el)) continue;
    el.checked = !is.has(el.value);
    el._shown = el.checked;
  }
}

// disabledSkills is stored, the disabled skills of a record, with what the user changed in
// the boxes. A skill that the dialog does not list stays as it is.
export function disabledSkills(root, stored) {
  const changed = new Map([...root.querySelectorAll('input[name="skill"]')].filter(isTouched).map((el) => [el.value, el.checked]));
  const kept = (stored || []).filter((name) => changed.get(name) !== true);
  return [...kept, ...[...changed].filter(([name, on]) => !on && !kept.includes(name)).map(([name]) => name)];
}

// mergeConfig puts into stored, a config as the server has it now, what differs between now
// and shown: the config that the form makes, and the one it made of the values it opened
// with. known is the config that the form opened with. Unless chosen, the user set none of
// the values, and one that someone else changed since stays.
export function mergeConfig({ stored, known, shown, now, chosen }) {
  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
  const out = { ...stored };
  for (const key of new Set([...Object.keys(shown), ...Object.keys(now)])) {
    if (same(now[key], shown[key]) || (!chosen && !same(stored[key], known[key]))) continue;
    if (now[key] === undefined) delete out[key];
    else out[key] = now[key];
  }
  return out;
}

// A display name that was the same as the slug goes along while the slug is typed. That is
// decided at each key, by the names that the dialog shows by then. dropFollowedName takes it
// back, for a display name that someone else has set meanwhile.
export function wireNameToSlug(slug, display, slugify) {
  let own = false;
  display.addEventListener("input", () => {
    own = true;
    display._followed = undefined;
  });
  slug.addEventListener("input", () => {
    const name = display.value;
    const was = slug._shown;
    if (own || !(isFollowedName(display) || (!isTouched(display) && (name === was || slugify(name) === was)))) return;
    display.value = display._followed = slug.value;
  });
}
export const isFollowedName = (display) => Boolean(display) && display._followed !== undefined && display.value === display._followed;
export function dropFollowedName(display) {
  display.value = display._shown;
  display._followed = undefined;
}

// isChanged says whether the user changed a control of a form as it was made or last
// followed the record.
export function isChanged(el) {
  if (el._shown !== undefined) return isTouched(el);
  if (el.tagName === "SELECT") return true;
  return isBox(el) ? el.checked !== el.defaultChecked : el.value !== el.defaultValue;
}

// leaveOutUnchanged takes from body the settings whose control nobody changed: the server
// keeps those, which someone else can have changed meanwhile. names has the control of a
// setting that is called otherwise.
export function leaveOutUnchanged(body, form, names = {}) {
  for (const key of Object.keys(body)) {
    const el = form.querySelector(`[name="${names[key] || key}"]`);
    if (el && !isChanged(el)) delete body[key];
  }
  return body;
}

// showStaleSave says at the top of a form, until it is closed or saved, that a save was
// refused because someone else had changed the settings. text "" removes that.
export function showStaleSave(form, text) {
  let box = form.querySelector("[data-stale-save]");
  if (!text) {
    if (box) box.remove();
    return;
  }
  if (!box) {
    box = form.ownerDocument.createElement("div");
    box.className = "vault-warn-inline";
    box.dataset.staleSave = "1";
    box.setAttribute("role", "alert");
    box.style.marginBottom = "12px";
    form.prepend(box);
  }
  const line = form.ownerDocument.createElement("span");
  line.style.cssText = "min-width:0;overflow-wrap:anywhere";
  line.textContent = `⚠ ${text}`;
  box.replaceChildren(line);
  if (box.scrollIntoView) box.scrollIntoView({ block: "nearest" });
}
