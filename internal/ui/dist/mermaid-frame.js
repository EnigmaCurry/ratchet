// Ratchet: Mermaid, kept out of the page.
//
// Loaded by app.js as an ES module (import ... from "/mermaid-frame.js"). While
// it draws, Mermaid puts text of the diagram into its document as HTML, in more
// than one place and before it cleans anything (a participant of a sequence
// diagram with $$ in its name, an <img onerror> in it, runs script). So it runs
// in a frame of its own: sandboxed without allow-same-origin, it has another
// origin than the page and reaches neither the page nor the session, and its
// policy lets it load nothing and run no script written in markup. The page
// gets a string back, which it must not trust, and shows it as an image
// (svgImageHTML in safe-svg.js).

const RENDER_TIMEOUT_MS = 20000;

// Runs in the frame. It gets the library's text, not its address: a sandboxed
// frame sends no session cookie, so the server would not give it the file.
function frameMain(nonce) {
  addEventListener(
    "message",
    (e) => {
      const port = e.ports[0];
      const lib = document.createElement("script");
      lib.nonce = nonce;
      lib.textContent = e.data.lib;
      document.head.append(lib);
      window.mermaid.initialize(e.data.config);
      port.onmessage = async ({ data }) => {
        const id = "mmd" + data.id;
        try {
          const { svg } = await window.mermaid.render(id, data.source);
          const box = document.createElement("div");
          box.innerHTML = svg;
          // Well-formed XML, as an image needs it.
          port.postMessage({ id: data.id, svg: new XMLSerializer().serializeToString(box.querySelector("svg")) });
        } catch {
          port.postMessage({ id: data.id, svg: "" });
          for (const el of document.querySelectorAll(`#${id}, #d${id}`)) el.remove();
        }
      };
      port.postMessage({ ready: true });
    },
    { once: true }
  );
}

export function mermaidFrameHTML(nonce) {
  const policy = `default-src 'none'; script-src 'nonce-${nonce}'; style-src 'unsafe-inline'; img-src data:`;
  return `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${policy}"></head><body><script nonce="${nonce}">(${frameMain})("${nonce}")</script></body></html>`;
}

// mermaidRenderer returns { render(source) }: a promise of the diagram as an
// SVG string, "" when it cannot be drawn. It rejects when Mermaid itself does
// not load or does not answer; the next diagram then gets a new frame.
export function mermaidRenderer({ loadLibrary, config, timeoutMs = RENDER_TIMEOUT_MS }) {
  let frame = null; // { el, ready, port, waiting }
  let library = null;
  let seq = 0;

  function drop(f, err) {
    if (frame === f) frame = null;
    f.el.remove();
    if (f.port) f.port.close();
    f.fail(err);
    for (const w of f.waiting.values()) w.reject(err);
    f.waiting.clear();
  }

  function open() {
    const f = { el: document.createElement("iframe"), port: null, waiting: new Map(), fail: () => {} };
    f.el.setAttribute("sandbox", "allow-scripts");
    f.el.setAttribute("aria-hidden", "true");
    f.el.tabIndex = -1;
    f.el.title = "Diagram renderer";
    // Laid out (Mermaid measures its text), but never seen or clicked.
    f.el.style.cssText = "position:fixed;left:-10000px;top:0;width:1280px;height:800px;border:0;visibility:hidden;pointer-events:none";
    f.el.srcdoc = mermaidFrameHTML([...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, "0")).join(""));
    f.ready = new Promise((resolve, reject) => {
      f.fail = reject;
      f.el.addEventListener(
        "load",
        async () => {
          try {
            library ||= loadLibrary();
            const lib = await library;
            const { port1, port2 } = new MessageChannel();
            f.port = port1;
            port1.onmessage = ({ data }) => {
              if (data && data.ready) return resolve();
              const w = data && f.waiting.get(data.id);
              if (w) w.resolve(typeof data.svg === "string" && data.svg.startsWith("<svg") ? data.svg : "");
            };
            f.el.contentWindow.postMessage({ lib, config }, "*", [port2]);
          } catch (err) {
            library = null;
            drop(f, err);
          }
        },
        { once: true }
      );
    });
    f.ready.catch(() => {});
    document.body.append(f.el);
    return f;
  }

  return {
    async render(source) {
      const f = (frame ||= open());
      const id = ++seq;
      let timer;
      try {
        return await new Promise((resolve, reject) => {
          f.waiting.set(id, { resolve, reject });
          timer = setTimeout(() => drop(f, new Error("Mermaid did not answer")), timeoutMs);
          f.ready.then(() => f.port.postMessage({ id, source }), reject);
        });
      } finally {
        clearTimeout(timer);
        f.waiting.delete(id);
      }
    },
  };
}
