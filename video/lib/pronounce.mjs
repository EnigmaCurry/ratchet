// Pronunciation rules: words the speech model says wrongly, and how to spell
// them so that it says them right ("doctl" -> "Doe cuttle"). Only the text
// sent to the speech server changes; captions keep the written word.
//
// This is Ratchet's own rule format and matching (internal/tts/pronounce.go).
// The tool speaks to the speech server directly, so it applies the rules itself.

import { readFile, rename, writeFile } from "node:fs/promises";

// Ratchet's built-in guide, used when there is no Ratchet account to ask.
export const DEFAULT_RULES = [
  { term: "doctl", spoken: "Doe cuttle" },
  { term: "d.rymcg.tech", spoken: "D dot rye mik Jee dot tech" },
];

// Trim, drop empty rules, cap lengths and count, and keep the last of any
// repeated term (compared without case) in the first one's place.
export function normalizeRules(input) {
  const out = [];
  const seen = new Map();
  for (const r of Array.isArray(input) ? input : []) {
    const clean = (v, max) => Array.from(String(v ?? "").replace(/[\r\n\t]+/g, " ").trim()).slice(0, max).join("");
    const term = clean(r?.term ?? r?.Term, 160);
    const spoken = clean(r?.spoken ?? r?.Spoken, 320);
    if (!term || !spoken) continue;
    const key = term.toLowerCase();
    if (seen.has(key)) {
      out[seen.get(key)].spoken = spoken;
      continue;
    }
    seen.set(key, out.length);
    out.push({ term, spoken });
    if (out.length >= 250) break;
  }
  return out;
}

const isWord = (ch) => /[\p{L}\p{N}]/u.test(ch);

// One pass, left to right: at each place the longest matching term wins. A
// term never matches inside a longer word, replaced text is not looked at
// again, and <p:N> pause tags are left alone.
export function applyRules(text, rules) {
  const refs = rules
    .map((r) => ({ term: Array.from(r.term.trim()), spoken: r.spoken }))
    .filter((r) => r.term.length && r.spoken)
    .map((r) => ({ ...r, lower: r.term.join("").toLowerCase() }));
  if (!text || !refs.length) return text;
  refs.sort((a, b) => b.term.length - a.term.length); // stable: ties keep their order
  const chars = Array.from(text);
  let out = "";
  for (let i = 0; i < chars.length; ) {
    const pause = /^<p:\d+>/i.exec(chars.slice(i, i + 12).join(""));
    if (pause) {
      out += pause[0];
      i += pause[0].length;
      continue;
    }
    const hit = refs.find((r) => {
      const n = r.term.length;
      if (i + n > chars.length || chars.slice(i, i + n).join("").toLowerCase() !== r.lower) return false;
      if (isWord(r.term[0]) && i > 0 && isWord(chars[i - 1])) return false;
      return !(isWord(r.term[n - 1]) && i + n < chars.length && isWord(chars[i + n]));
    });
    if (hit) {
      out += hit.spoken;
      i += hit.term.length;
    } else {
      out += chars[i++];
    }
  }
  return out;
}

// Inside a Ratchet Pod, Ratchet keeps the Pod owner's pronunciation guide in
// this file (internal/server/pod_pronunciations.go) and rewrites it whenever
// the guide is saved in the account settings.
export const ACCOUNT_RULES_PATH = "/workspace/.ratchet/tts-pronunciations.json";

// A rules file: a JSON array of { "term", "spoken" }, or an object holding one
// as "rules". Missing: null.
async function readRules(path) {
  let raw;
  try {
    raw = await readFile(path, "utf8");
  } catch (err) {
    if (err.code === "ENOENT") return null;
    throw new Error(`cannot read ${path}: ${err.message}`);
  }
  try {
    const data = JSON.parse(raw);
    return normalizeRules(Array.isArray(data) ? data : data.rules);
  } catch (err) {
    throw new Error(`${path} is not valid JSON: ${err.message}`);
  }
}

// The rules in force. The base is the Ratchet account's guide when this runs
// in a Pod, otherwise Ratchet's built-in rules; the tool's own file (path) adds
// to it, and wins where both name a word.
//   account: the account's rules, or null outside a Pod
//   own:     the tool's own rules
//   rules:   both together
export async function loadRules(path, accountPath = ACCOUNT_RULES_PATH) {
  // A half-written account file is ignored for this pass rather than fatal.
  const account = await readRules(accountPath).catch(() => null);
  const own = (await readRules(path)) || [];
  const base = account || DEFAULT_RULES;
  return { rules: normalizeRules([...base, ...own]), own, account };
}

export async function saveRules(path, rules) {
  const clean = normalizeRules(rules);
  await writeFile(path + ".tmp", JSON.stringify(clean, null, 1) + "\n");
  await rename(path + ".tmp", path);
  return clean;
}
