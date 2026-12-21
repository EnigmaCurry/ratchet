// node --test web/podslug.test.mjs — Pod slug charset (web/podslug.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as S from "./podslug.js";

test("accepted forms, blank and surrounding whitespace", () => {
  for (const s of ["", "   ", "a", "0", "pod-1", "infra", "web_app", "a-", " trimmed ", "x".repeat(63)]) {
    assert.equal(S.podSlugProblem(s), "", JSON.stringify(s));
  }
  assert.equal(S.podSlugProblem(undefined), "");
});

test("refused forms get a clear message", () => {
  for (const s of ["-pod", "_pod", "Pod", "pod.one", "pod one", "pod\nx", "pod\tx", "pod\u0000", "pod\u001b[0m", "pod/x", "pód", "x".repeat(64)]) {
    const msg = S.podSlugProblem(s);
    assert.match(msg, /^Pod slug must be 1-63 lowercase letters/, JSON.stringify(s));
  }
});

test("the input pattern matches the same set as the checker", () => {
  const re = new RegExp(`^(?:${S.POD_SLUG_INPUT_PATTERN})$`, "v");
  for (const s of ["a", "pod-1", "web_app", "x".repeat(63), "-pod", "Pod", "pod.one", "x".repeat(64)]) {
    assert.equal(re.test(s), S.podSlugProblem(s) === "", s);
  }
});
