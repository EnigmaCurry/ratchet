// node --test web/hidden-attribute.test.mjs — an element with the hidden
// attribute is not displayed, whatever display its own CSS rules set.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const read = (name) => readFileSync(join(here, name), "utf8");
const css = read("styles.css").replace(/\/\*[\s\S]*?\*\//g, "");

test("styles.css hides [hidden] elements over every other display rule", () => {
  assert.match(css, /(^|\})\s*\[hidden\]\s*\{\s*display:\s*none\s*!important;\s*\}/);
  // Only another !important could win over it.
  const important = [...css.matchAll(/display:\s*([\w-]+)\s*!important/g)].map((m) => m[1]);
  assert.deepEqual(important.filter((v) => v !== "none"), []);
});

test("no inline display is !important", () => {
  for (const name of ["app.js", "avatar.js", "index.html"]) {
    const src = read(name);
    assert.doesNotMatch(src, /display:\s*[\w-]+\s*!important/, name);
    assert.doesNotMatch(src, /setProperty\(\s*["']display["']/, name);
  }
});
