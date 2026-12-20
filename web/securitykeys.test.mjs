// node --test web/securitykeys.test.mjs — Security modal helpers (web/securitykeys.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import { securityKeySummary, isWebAuthnRetryableError, offerWebAuthnClickRetry } from "./securitykeys.js";

class FakeButton {
  constructor() {
    this.disabled = false;
    this.handlers = [];
  }
  addEventListener(type, fn) {
    if (type === "click") this.handlers.push(fn);
  }
  click() {
    const ev = { preventDefault() {}, stopPropagation() {} };
    for (const fn of this.handlers) fn(ev);
  }
}

class FakeHost {
  constructor() {
    this.isConnected = true;
    this.ownerDocument = { documentElement: {} };
    this.renders = 0;
    this.innerHTML = "";
  }
  set innerHTML(v) {
    this._html = v;
    if (v) {
      this.renders++;
      this.go = new FakeButton();
      this.cancel = new FakeButton();
    } else {
      this.go = this.cancel = null;
    }
  }
  get innerHTML() {
    return this._html;
  }
  querySelector(sel) {
    if (sel.includes('"go"')) return this.go;
    if (sel.includes('"cancel"')) return this.cancel;
    return null;
  }
}

function fakeObserverClass() {
  const observers = [];
  class FakeMO {
    constructor(cb) {
      this.cb = cb;
      this.connected = false;
      observers.push(this);
    }
    observe() {
      this.connected = true;
    }
    disconnect() {
      this.connected = false;
    }
  }
  return { FakeMO, observers, fire: () => observers.forEach((o) => o.connected && o.cb([])) };
}

const tick = () => new Promise((r) => setImmediate(r));
const domErr = (name) => Object.assign(new Error(name), { name });

test("securityKeySummary counts only Vault-wrapped keys as Vault keys", () => {
  assert.deepEqual(
    [securityKeySummary({ has_unlock_factors: true, webauthn_count: 2, vault_key_count: 2 }).menu],
    ["2 Vault keys"]
  );
  const mixed = securityKeySummary({ has_unlock_factors: true, webauthn_count: 3, vault_key_count: 1 });
  assert.equal(mixed.menu, "1 Vault key · 2 sign-in-only passkeys");
  assert.equal(mixed.status, "1 Vault key, 2 sign-in-only passkeys");
  assert.equal(mixed.loginOnly, 2);
  const one = securityKeySummary({ has_unlock_factors: true, webauthn_count: 2, vault_key_count: 1 });
  assert.equal(one.menu, "1 Vault key · 1 sign-in-only passkey");
});

test("securityKeySummary without a usable Vault", () => {
  assert.equal(securityKeySummary(null).menu, "Vault not configured");
  assert.equal(securityKeySummary({ webauthn_count: 0 }).status, "not configured");
  const loginOnly = securityKeySummary({ has_unlock_factors: false, webauthn_count: 1, vault_key_count: 0 });
  assert.equal(loginOnly.menu, "Vault not configured · 1 sign-in-only passkey");
  assert.equal(loginOnly.status, "not configured (1 sign-in-only passkey)");
  // Vault kept alive by encrypted Pods with only login-only keys left.
  const orphan = securityKeySummary({ has_unlock_factors: false, vault_initialized: true, webauthn_count: 2, vault_key_count: 0 });
  assert.equal(orphan.menu, "Vault not configured · 2 sign-in-only passkeys");
});

test("securityKeySummary falls back when the server has no vault_key_count", () => {
  assert.equal(securityKeySummary({ has_unlock_factors: true, webauthn_count: 2 }).menu, "2 Vault keys");
  assert.equal(securityKeySummary({ has_unlock_factors: false, webauthn_count: 2 }).menu, "Vault not configured · 2 sign-in-only passkeys");
  // Out-of-range counts are clamped.
  assert.equal(securityKeySummary({ has_unlock_factors: true, webauthn_count: 1, vault_key_count: 5 }).menu, "1 Vault key");
});

test("isWebAuthnRetryableError", () => {
  assert.equal(isWebAuthnRetryableError(domErr("NotAllowedError")), true);
  assert.equal(isWebAuthnRetryableError(domErr("AbortError")), true);
  assert.equal(isWebAuthnRetryableError(domErr("InvalidStateError")), false);
  assert.equal(isWebAuthnRetryableError(null), false);
});

test("click retry: NotAllowedError keeps the control for repeated retries", async () => {
  const host = new FakeHost();
  const results = [Promise.reject(domErr("NotAllowedError")), Promise.reject(domErr("AbortError")), Promise.resolve("asserted")];
  results.slice(0, 2).forEach((p) => p.catch(() => {}));
  let calls = 0;
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => results[calls++], { MutationObserver: fakeObserverClass().FakeMO });
  assert.equal(host.renders, 1);

  host.go.click();
  await tick();
  assert.equal(calls, 1);
  assert.equal(host.renders, 2, "control re-rendered after NotAllowedError");
  assert.match(host.innerHTML, /try again/);

  host.go.click();
  await tick();
  assert.equal(calls, 2);
  assert.equal(host.renders, 3, "control re-rendered after AbortError");

  host.go.click();
  assert.equal(await p, "asserted");
  assert.equal(calls, 3);
  assert.equal(host.innerHTML, "");
});

test("click retry: a double click while a retry is in flight runs once", async () => {
  const host = new FakeHost();
  let calls = 0;
  let release;
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => {
    calls++;
    return new Promise((r) => (release = r));
  });
  const go = host.go;
  go.click();
  go.click();
  assert.equal(calls, 1);
  assert.equal(go.disabled, true);
  release("ok");
  assert.equal(await p, "ok");
});

test("click retry: other errors reject, synchronous throws included", async () => {
  const host = new FakeHost();
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => Promise.reject(domErr("InvalidStateError")));
  host.go.click();
  await assert.rejects(p, { name: "InvalidStateError" });
  assert.equal(host.innerHTML, "");

  const host2 = new FakeHost();
  const p2 = offerWebAuthnClickRetry(host2, "msg", "Verify", () => {
    throw domErr("SecurityError");
  });
  host2.go.click();
  await assert.rejects(p2, { name: "SecurityError" });
});

test("click retry: cancel resolves null", async () => {
  const host = new FakeHost();
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => "never");
  host.cancel.click();
  assert.equal(await p, null);
});

test("click retry: closing the modal (host detached) resolves null and stops observing", async () => {
  const host = new FakeHost();
  const mo = fakeObserverClass();
  let settledWith = "pending";
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => "never", { MutationObserver: mo.FakeMO });
  p.then((v) => (settledWith = v));
  mo.fire(); // unrelated DOM change while still attached
  await tick();
  assert.equal(settledWith, "pending");
  host.isConnected = false; // closeModal() cleared #modal-root
  mo.fire();
  assert.equal(await p, null);
  assert.equal(mo.observers[0].connected, false);
});

test("click retry: a retry that settles after the modal closed is ignored", async () => {
  const host = new FakeHost();
  const mo = fakeObserverClass();
  let release;
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", () => new Promise((_, rej) => (release = rej)), { MutationObserver: mo.FakeMO });
  host.go.click();
  host.isConnected = false;
  mo.fire();
  assert.equal(await p, null);
  release(domErr("NotAllowedError"));
  await tick();
  assert.equal(host.innerHTML, "", "no control re-rendered into a closed modal");
});

test("click retry: no host resolves null", async () => {
  assert.equal(await offerWebAuthnClickRetry(null, "m", "r", () => "x"), null);
});

test("click retry: closing the modal aborts the pending WebAuthn prompt", async () => {
  const host = new FakeHost();
  const mo = fakeObserverClass();
  let signal;
  let rejectGet;
  const p = offerWebAuthnClickRetry(
    host,
    "msg",
    "Verify",
    (sig) => {
      signal = sig;
      return new Promise((_, rej) => {
        rejectGet = rej;
        sig.addEventListener("abort", () => rej(domErr("AbortError")));
      });
    },
    { MutationObserver: mo.FakeMO }
  );
  host.go.click();
  assert.ok(signal instanceof AbortSignal, "run() gets an AbortSignal");
  assert.equal(signal.aborted, false);
  host.isConnected = false;
  mo.fire();
  assert.equal(await p, null);
  assert.equal(signal.aborted, true, "the prompt was aborted when the modal closed");
  await tick();
  assert.equal(host.innerHTML, "");
  void rejectGet;
});

test("click retry: Cancel aborts an in-flight prompt; success and failed attempts do not abort", async () => {
  const host = new FakeHost();
  let signal;
  const p = offerWebAuthnClickRetry(host, "msg", "Verify", (sig) => {
    signal = sig;
    return new Promise(() => {});
  });
  host.go.click();
  host.cancel.click();
  assert.equal(await p, null);
  assert.equal(signal.aborted, true);

  const host2 = new FakeHost();
  const signals = [];
  const results = [Promise.reject(domErr("NotAllowedError")), Promise.resolve("ok")];
  results[0].catch(() => {});
  let n = 0;
  const p2 = offerWebAuthnClickRetry(host2, "msg", "Verify", (sig) => {
    signals.push(sig);
    return results[n++];
  });
  host2.go.click();
  await tick();
  host2.go.click();
  assert.equal(await p2, "ok");
  assert.equal(signals.length, 2);
  assert.notEqual(signals[0], signals[1], "each attempt gets its own signal");
  assert.equal(signals[0].aborted, false);
  assert.equal(signals[1].aborted, false);
});
