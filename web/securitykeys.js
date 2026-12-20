// Security modal helpers for WebAuthn keys and passkeys (imported by app.js;
// covered by securitykeys.test.mjs). No imports, so node --test can load it.

const SK_ESC_MAP = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
function skEsc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => SK_ESC_MAP[c]);
}

function skPlural(n, one, many) {
  return `${n} ${n === 1 ? one : many}`;
}

// securityKeySummary describes the user's keys for the header (user menu line
// and status tooltip) from /api/me. Only keys holding a Vault slot count as
// Vault keys; login-only passkeys are listed separately, since they sign in but
// cannot unlock encrypted Pods.
export function securityKeySummary(me) {
  const total = Math.max(0, Number((me && me.webauthn_count) || 0));
  const vaultReady = Boolean(me && me.has_unlock_factors);
  // An older server without vault_key_count: every key was counted as a Vault key.
  const rawVault = me && me.vault_key_count != null ? Number(me.vault_key_count) : vaultReady ? total : 0;
  const vaultKeys = Math.min(total, Math.max(0, rawVault || 0));
  const loginOnly = total - vaultKeys;
  const loginText = loginOnly > 0 ? skPlural(loginOnly, "sign-in-only passkey", "sign-in-only passkeys") : "";
  if (vaultReady) {
    const vaultText = skPlural(vaultKeys, "Vault key", "Vault keys");
    return {
      vaultReady,
      vaultKeys,
      loginOnly,
      menu: loginText ? `${vaultText} · ${loginText}` : vaultText,
      status: loginText ? `${vaultText}, ${loginText}` : vaultText,
    };
  }
  return {
    vaultReady,
    vaultKeys,
    loginOnly,
    menu: loginText ? `Vault not configured · ${loginText}` : "Vault not configured",
    status: loginText ? `not configured (${loginText})` : "not configured",
  };
}

// isWebAuthnRetryableError: the WebAuthn prompt was refused for lack of a user
// gesture, cancelled or timed out; another click may succeed.
export function isWebAuthnRetryableError(err) {
  return Boolean(err) && (err.name === "NotAllowedError" || err.name === "AbortError");
}

// offerWebAuthnClickRetry renders an inline "retry / cancel" control in host
// and resolves with run()'s result once a retry succeeds. run() is invoked
// synchronously inside the click handler so WebAuthn gets a fresh user
// activation (Safari rejects navigator.credentials.get() with NotAllowedError
// once the original gesture has expired). As in login.html, a retry that is
// refused, cancelled or times out again keeps the control so the user can click
// once more; any other error rejects. Resolves null on Cancel, or when host is
// removed from the document (e.g. the Security modal was closed), so a caller
// awaiting it never hangs. run(signal) gets an AbortSignal to pass to
// navigator.credentials.get(); it is aborted when the control settles some
// other way (Cancel, or the modal closing), so the browser's WebAuthn prompt
// closes with it instead of staying open.
export function offerWebAuthnClickRetry(host, message, retryLabel, run, opts = {}) {
  return new Promise((resolve, reject) => {
    if (!host) {
      resolve(null);
      return;
    }
    let settled = false;
    let inflight = false;
    let observer = null;
    let attempt = null; // AbortController of the in-flight run()
    const AC = opts.AbortController || globalThis.AbortController;
    const settle = (fn, value) => {
      if (settled) return;
      settled = true;
      if (observer) observer.disconnect();
      if (attempt) {
        attempt.abort();
        attempt = null;
      }
      host.innerHTML = "";
      fn(value);
    };
    const render = (errorText) => {
      host.innerHTML = `
      <div class="webauthn-retry" style="display:flex; flex-direction:column; gap:8px">
        <div>${skEsc(message)}</div>${
          errorText ? `\n        <div class="webauthn-retry-error small" role="alert">${skEsc(errorText)}</div>` : ""
        }
        <div style="display:flex; gap:8px; flex-wrap:wrap">
          <button type="button" class="btn small primary" data-webauthn-retry="go">${skEsc(retryLabel)}</button>
          <button type="button" class="btn small ghost" data-webauthn-retry="cancel">Cancel</button>
        </div>
      </div>`;
      const go = host.querySelector('[data-webauthn-retry="go"]');
      const cancel = host.querySelector('[data-webauthn-retry="cancel"]');
      const retryFailed = (err) => {
        inflight = false;
        attempt = null;
        if (settled) return;
        if (isWebAuthnRetryableError(err)) {
          render("The prompt was cancelled or timed out. Click the button to try again.");
        } else {
          settle(reject, err);
        }
      };
      go.addEventListener("click", (ev) => {
        ev.preventDefault();
        ev.stopPropagation();
        if (settled || inflight) return;
        inflight = true;
        go.disabled = true;
        attempt = AC ? new AC() : null;
        let p;
        try {
          p = run(attempt ? attempt.signal : undefined); // must start inside this click handler
        } catch (err) {
          retryFailed(err);
          return;
        }
        Promise.resolve(p).then((value) => {
          inflight = false;
          attempt = null;
          settle(resolve, value);
        }, retryFailed);
      });
      cancel.addEventListener("click", (ev) => {
        ev.preventDefault();
        ev.stopPropagation();
        settle(resolve, null);
      });
    };
    render("");

    const MO = opts.MutationObserver || globalThis.MutationObserver;
    const root = host.ownerDocument && host.ownerDocument.documentElement;
    if (MO && root) {
      observer = new MO(() => {
        if (!host.isConnected) settle(resolve, null);
      });
      observer.observe(root, { childList: true, subtree: true });
    }
  });
}
