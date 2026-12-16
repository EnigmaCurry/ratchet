// Ratchet demo mode: scripted, self-playing walkthroughs of the real UI.
//
// Loaded as a classic script before app.js. It does nothing unless the page
// URL carries a `demo` query parameter:
//
//   /?demo              demo library (pick a demo to play)
//   /?demo=<id>         play one demo
//
// Options (query parameters, all optional):
//   speed=<n>           playback speed multiplier (default 1)
//   clean=1             hide the demo control bar and captions (for recording)
//   captions=0          hide narration captions only
//   cursor=0            hide the animated cursor
//   voice=auto|real|synth|off
//                       auto (default): use this server's real TTS if it has
//                       one, else a synthetic murmur; real: server TTS only;
//                       synth: synthetic murmur; off: silent (captions still show)
//   autoplay=1          start without the Play gate (needs an autoplay-allowed
//                       browser for audio, e.g. --autoplay-policy=no-user-gesture-required)
//
// In demo mode the real UI runs unmodified against a virtual backend that
// lives in this page: every /api request and the /api/events stream are
// answered here, and nothing is sent to the server except, when voice is
// real, stateless text-to-speech requests. localStorage, sessionStorage and
// BroadcastChannel are swapped for private in-memory copies so a demo can
// never change the user's real preferences, selection, drafts or audio tab.
//
// Scenes live in demo-scenes.js and register themselves with
// RatchetDemo.register({...}). See that file for the scene API.
(function () {
  "use strict";
  const params = new URLSearchParams(location.search);
  if (!params.has("demo")) return;

  const demoId = (params.get("demo") || "").trim();
  const opt = {
    speed: Math.max(0.1, Math.min(10, parseFloat(params.get("speed") || "1") || 1)),
    clean: params.get("clean") === "1",
    captions: params.get("captions") !== "0" && params.get("clean") !== "1",
    cursor: params.get("cursor") !== "0",
    voice: (params.get("voice") || "auto").toLowerCase(),
    autoplay: params.get("autoplay") === "1",
  };

  // Keep the real network primitives for the few requests that may pass.
  const realFetch = window.fetch.bind(window);

  // -------------------------------------------------------------------------
  // Sandbox: storage, cross-tab channels, sockets, service worker
  // -------------------------------------------------------------------------
  class MemoryStorage {
    constructor(seed) {
      this._m = new Map(Object.entries(seed || {}));
    }
    get length() {
      return this._m.size;
    }
    key(i) {
      return Array.from(this._m.keys())[i] ?? null;
    }
    getItem(k) {
      k = String(k);
      return this._m.has(k) ? this._m.get(k) : null;
    }
    setItem(k, v) {
      this._m.set(String(k), String(v));
    }
    removeItem(k) {
      this._m.delete(String(k));
    }
    clear() {
      this._m.clear();
    }
  }
  const defineGlobal = (name, value) => {
    try {
      Object.defineProperty(window, name, { configurable: true, enumerable: true, get: () => value });
    } catch (e) {
      console.warn("[demo] could not sandbox", name, e);
    }
  };
  defineGlobal("localStorage", new MemoryStorage({ "ratchet.sidebar": "open" }));
  defineGlobal("sessionStorage", new MemoryStorage());
  // Real localStorage writes from other Ratchet tabs still fire `storage`
  // events on window even when window.localStorage is sandboxed. Without
  // blocking them here, a background real Ratchet tab's 2s primary-audio
  // heartbeat triggers demoteThisAudioTab() -> stopTtsPlayback() and kills
  // demo TTS.
  window.addEventListener(
    "storage",
    (e) => {
      e.stopImmediatePropagation();
    },
    true,
  );
  if (typeof window.BroadcastChannel === "function") {
    const RealBC = window.BroadcastChannel;
    // A private channel name per demo page: the demo tab is always its own
    // primary audio tab and never mutes or is muted by a real Ratchet tab.
    const salt = "ratchet-demo-" + Math.random().toString(36).slice(2);
    window.BroadcastChannel = function (name) {
      return new RealBC(salt + ":" + name);
    };
  }
  window.WebSocket = class DemoWebSocket {
    constructor() {
      this.readyState = 3;
      setTimeout(() => {
        if (this.onerror) this.onerror(new Event("error"));
        if (this.onclose) this.onclose(new CloseEvent("close", { code: 1006, reason: "demo mode" }));
      }, 50);
    }
    send() {}
    close() {}
    addEventListener() {}
    removeEventListener() {}
  };
  if (navigator.serviceWorker) {
    try {
      navigator.serviceWorker.register = () => Promise.resolve(null);
    } catch {
      /* read-only in some browsers; harmless */
    }
  }

  // -------------------------------------------------------------------------
  // Helpers
  // -------------------------------------------------------------------------
  const sleepRaw = (ms) => new Promise((r) => setTimeout(r, ms));
  const nowISO = () => new Date().toISOString();
  const slugify = (s) =>
    String(s || "")
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-|-$/g, "");
  const xmlText = (s) => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  const xmlAttr = (s) => xmlText(s).replace(/"/g, "&quot;").replace(/'/g, "&apos;");
  const esc = (s) =>
    String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
  const json = (status, body) =>
    new Response(body === undefined ? "" : JSON.stringify(body), {
      status,
      headers: { "Content-Type": "application/json" },
    });

  // -------------------------------------------------------------------------
  // Virtual world: pods, bots, threads, files
  // -------------------------------------------------------------------------
  const world = {
    me: null,
    pods: [], // PodWithDetails
    threads: new Map(), // botId -> Message[]
    speech: new Map(), // botId -> SpeechEvent[]
    files: new Map(), // podId -> Map(path -> content)
    dirs: new Map(), // podId -> Set(dirPath)
    seq: 1000,
    speechId: 1,
    procSeq: 1,
    stateSeq: 1,
  };

  function podView(p) {
    return p;
  }
  function findPod(ref) {
    return world.pods.find((p) => p.id === ref || p.slug === ref) || null;
  }
  function findBot(ref) {
    for (const p of world.pods) {
      const b = p.bots.find((x) => x.id === ref || x.name === ref);
      if (b) return { pod: p, bot: b };
      for (const parent of p.bots) {
        const t = (parent.tasks || []).find((x) => x.id === ref || x.name === ref);
        if (t) return { pod: p, bot: t };
      }
    }
    // pod/bot syntax
    if (typeof ref === "string" && ref.includes("/")) {
      const [ps, bn] = ref.split("/");
      const p = findPod(ps);
      const b = p && p.bots.find((x) => x.name === bn);
      if (b) return { pod: p, bot: b };
    }
    throw new Error(`[demo] unknown bot ${ref}`);
  }

  // Build a nested task bot row under its parent (Slice 5 task UI).
  function buildTask(td, parentBot, slug, seq) {
    const status = td.status === "closed" ? "closed" : "open";
    return {
      id: td.id || `demo-task-${slug}-${parentBot.name}-${seq}`,
      pod_id: parentBot.pod_id,
      name: `${parentBot.name}--t${seq}`,
      kind: "task",
      parent_bot_id: parentBot.id,
      task_title: td.title || "",
      task_title_manual: Boolean(td.title),
      task_description: td.description || "",
      task_status: status,
      task_seq: seq,
      task_closed_at: status === "closed" ? td.closed_at || nowISO() : null,
      task_result: td.result || "",
      model: parentBot.model,
      state: "sleeping",
      archived: false,
      active_schedule_count: 0,
      created_at: new Date(Date.now() - 86400000).toISOString(),
    };
  }

  // A task_event message persists its structured JSON payload directly (no
  // <event> envelope), matching the control plane.
  function taskEventMsg(payload, at) {
    return {
      role: "user",
      event_type: "task_event",
      sender: "task:" + ((payload && payload.task_id) || ""),
      content: JSON.stringify(payload || {}),
      created_at: at || nowISO(),
    };
  }

  function vmStatus(pod, state) {
    const t = nowISO();
    return {
      pod_id: pod.id,
      pod_slug: pod.slug,
      state: state || "reaped",
      container_name: `ratchet-pod-${pod.slug}`,
      image: "ratchet-sandbox:latest",
      active_turns: 0,
      user_procs: 0,
      cpu_percent: state === "active" ? 3.5 : 0,
      cpu_cores: 8,
      memory_bytes: state === "active" ? 180 * 1024 * 1024 : 0,
      memory_limit_bytes: 4096 * 1024 * 1024,
      memory_limit_mb: 4096,
      processes: [],
      sampled_at: t,
    };
  }

  function buildWorld(def) {
    const t0 = Date.now();
    world.me = {
      user: (def.user || "you@example.com"),
      searxng_enabled: true,
      stt_enabled: false,
      tts_enabled: opt.voice !== "off",
      tts_default_voice: "default",
      default_model: def.model || "local-model",
      llm_base_url: "http://llm.internal/v1",
      max_bot_hops: 12,
      default_auto_lock_seconds: 43200,
      has_unlock_factors: false,
      vault_initialized: false,
      webauthn_count: 0,
      image_gen_enabled: false,
    };
    world.pods = [];
    world.threads.clear();
    world.speech.clear();
    world.files.clear();
    world.dirs.clear();
    (def.pods || []).forEach((pd, pi) => {
      const slug = pd.slug || slugify(pd.name || `pod-${pi + 1}`);
      const pod = {
        id: `demo-pod-${slug}`,
        slug,
        display_name: pd.name || slug,
        created_by: world.me.user,
        sandbox_image: "ratchet-sandbox:latest",
        extra_packages: Array.isArray(pd.extra_packages) ? pd.extra_packages.slice() : [],
        egress_policy: pd.egress_policy ? JSON.parse(JSON.stringify(pd.egress_policy)) : undefined,
        env: {},
        disabled_skills: [],
        privileged: false,
        privileged_active: false,
        privileged_restart_required: false,
        allow_privileged_messages: false,
        allowed_privileged_pods: [],
        idle_reap_seconds: 300,
        cpu_limit: 0,
        memory_limit_mb: 4096,
        encrypted: false,
        ssh_enabled: false,
        auto_lock_seconds: 43200,
        locked: false,
        sort_order: pi,
        created_at: new Date(t0 - 86400000 * 3).toISOString(),
        bots: [],
      };
      pod.vm_status = vmStatus(pod, pd.vm || "reaped");
      (pd.bots || []).forEach((bd, bi) => {
        const name = bd.name || `bot-${bi + 1}`;
        const cfg = Object.assign({ ratchetTheme: "classic" }, bd.avatar || {});
        const bot = {
          id: `demo-bot-${slug}-${name}`,
          pod_id: pod.id,
          name,
          display_name: bd.display_name || name,
          description: bd.description || "",
          system_prompt: "",
          model: world.me.default_model,
          reasoning_effort: "medium",
          temperature: 0.7,
          tts_enabled: bd.tts !== false,
          tts_voice: bd.voice || "",
          avatar_head: bd.head || "ratchet",
          avatar_config: JSON.stringify(cfg),
          context_window: 65536,
          default_cwd: "/workspace",
          env: {},
          disabled_skills: [],
          state: "sleeping",
          sort_order: bi,
          archived: false,
          active_schedule_count: 0,
          created_at: new Date(t0 - 86400000 * 2).toISOString(),
        };
        bot.tasks = (bd.tasks || []).map((td, ti) => buildTask(td, bot, slug, ti + 1));
        pod.bots.push(bot);
      });
      const fm = new Map();
      const dm = new Set(["/workspace"]);
      for (const [path, content] of Object.entries(pd.files || {})) {
        const np = normPath(path);
        fm.set(np, String(content));
        const parts = np.split("/").filter(Boolean);
        for (let i = 2; i < parts.length; i++) {
          dm.add("/" + parts.slice(0, i).join("/"));
        }
      }
      world.files.set(pod.id, fm);
      world.dirs.set(pod.id, dm);
      world.pods.push(pod);
    });
    // Seed history so a thread looks lived-in before the demo starts.
    for (const [botRef, items] of Object.entries(def.history || {})) {
      const { pod, bot } = findBot(botRef);
      let t = t0 - items.length * 90000;
      for (const it of items) {
        t += 60000 + Math.random() * 30000;
        const at = new Date(t).toISOString();
        if (it.user != null) appendMessage(pod, bot, userMsg(pod, bot, "user_message", world.me.user, it.user, at), false);
        else if (it.task_event) appendMessage(pod, bot, taskEventMsg(it.task_event, at), false);
        else if (it.event) appendMessage(pod, bot, userMsg(pod, bot, it.event, it.from || it.event, it.content || "", at), false);
        else if (it.bot != null)
          appendMessage(pod, bot, { role: "assistant", event_type: "assistant_reply", content: it.bot, reasoning_content: it.think || "", created_at: at }, false);
      }
      const last = (world.threads.get(bot.id) || []).slice(-1)[0];
      if (last) bot.latest_reply_seq = last.seq;
    }
  }

  function normPath(p) {
    p = "/" + String(p || "").replace(/^\/+/, "");
    if (!p.startsWith("/workspace")) p = "/workspace" + (p === "/" ? "" : p);
    return p.replace(/\/+$/, "") || "/workspace";
  }

  function userMsg(pod, bot, eventType, from, content, at, extra = {}) {
    const attrs = [`type="${xmlAttr(eventType)}"`, `pod="${xmlAttr(pod.slug)}"`];
    if (from) attrs.push(`from="${xmlAttr(from)}"`);
    if (extra.fromPod) attrs.push(`from_pod="${xmlAttr(extra.fromPod)}"`);
    if (extra.hop) attrs.push(`hop="${xmlAttr(extra.hop + "/" + world.me.max_bot_hops)}"`);
    attrs.push(`time="${xmlAttr((at || nowISO()).replace(/\.\d+Z$/, "Z"))}"`);
    return {
      role: "user",
      event_type: eventType,
      sender: from || "",
      sender_pod_slug: extra.fromPod || "",
      hop_count: extra.hop || 0,
      content: `<event ${attrs.join(" ")}>${xmlText(content)}</event>`,
      created_at: at || nowISO(),
    };
  }

  function appendMessage(pod, bot, m, publishIt = true) {
    const msg = Object.assign(
      {
        seq: ++world.seq,
        bot_id: bot.id,
        pod_id: pod.id,
        role: "user",
        event_type: "user_message",
        sender: "",
        chain_id: "demo-chain",
        hop_count: 0,
        content: "",
        token_estimate: 0,
        created_at: nowISO(),
      },
      m,
    );
    msg.token_estimate = Math.ceil(String(msg.content).length / 4);
    if (!world.threads.has(bot.id)) world.threads.set(bot.id, []);
    world.threads.get(bot.id).push(msg);
    if (publishIt) publish({ type: "message_created", pod_id: pod.id, bot_id: bot.id, payload: msg });
    return msg;
  }

  function setBotState(pod, bot, state, activity = "") {
    bot.state = state;
    bot.current_activity = activity;
    bot.state_seq = ++world.stateSeq;
    publish({
      type: "bot_state",
      pod_id: pod.id,
      bot_id: bot.id,
      payload: { state, activity, current_activity: activity, seq: bot.state_seq },
    });
  }

  function setVM(pod, state, extra = {}) {
    pod.vm_status = Object.assign(vmStatus(pod, state), extra);
    publish({ type: "pod_vm_status", pod_id: pod.id, payload: pod.vm_status });
  }

  // -------------------------------------------------------------------------
  // Fake /api/events
  // -------------------------------------------------------------------------
  const sseClients = new Set();
  function publish(ev) {
    const data = JSON.stringify(ev);
    for (const es of sseClients) es._emit("message", data);
  }
  class DemoEventSource {
    constructor(url) {
      this.url = url;
      this.readyState = 0;
      this.onopen = null;
      this.onmessage = null;
      this.onerror = null;
      this._l = new Map();
      sseClients.add(this);
      setTimeout(() => {
        if (this.readyState === 2) return;
        this.readyState = 1;
        if (this.onopen) this.onopen(new Event("open"));
        this._emit("message", JSON.stringify({ type: "connected", payload: { client_id: "demo-client" } }));
      }, 30);
      this._ping = setInterval(() => this._emit("ping", "{}"), 10000);
    }
    _emit(type, data) {
      if (this.readyState !== 1) return;
      const ev = new MessageEvent(type, { data });
      if (type === "message" && this.onmessage) this.onmessage(ev);
      for (const fn of this._l.get(type) || []) fn(ev);
    }
    addEventListener(type, fn) {
      if (!this._l.has(type)) this._l.set(type, new Set());
      this._l.get(type).add(fn);
    }
    removeEventListener(type, fn) {
      const s = this._l.get(type);
      if (s) s.delete(fn);
    }
    close() {
      this.readyState = 2;
      clearInterval(this._ping);
      sseClients.delete(this);
    }
  }
  DemoEventSource.CONNECTING = 0;
  DemoEventSource.OPEN = 1;
  DemoEventSource.CLOSED = 2;
  window.EventSource = DemoEventSource;

  // -------------------------------------------------------------------------
  // Voice: real server TTS, or a synthetic murmur that still drives lip-sync
  // -------------------------------------------------------------------------
  let realTts = null; // null = unknown, true/false once probed
  let probePromise = null;
  async function probeRealTts() {
    if (opt.voice === "synth" || opt.voice === "off") return (realTts = false);
    if (realTts !== null) return realTts;
    if (probePromise) return probePromise;
    probePromise = (async () => {
      try {
        const r = await realFetch("/api/me", { cache: "no-store", credentials: "same-origin" });
        const me = r.ok ? await r.json() : null;
        realTts = Boolean(me && me.tts_enabled);
        console.info(`[demo] voice: ${realTts ? "server TTS" : "synthetic"} (/api/me ${r.status}, tts_enabled=${Boolean(me && me.tts_enabled)})`);
      } catch (e) {
        realTts = false;
        console.info("[demo] voice: synthetic (no server reachable)", e && e.message);
      } finally {
        probePromise = null;
      }
      return realTts;
    })();
    return probePromise;
  }

  function synthPcm(text) {
    // A soft, vowel-like murmur: harmonics of a gliding pitch, gated by a
    // syllable envelope. Quiet on purpose; captions carry the words.
    const trimmed = String(text || "").trim();
    if (!trimmed) return new Int16Array(0);
    const rate = 24000;
    const words = trimmed.split(/\s+/).filter(Boolean).length || 1;
    const secs = Math.min(20, 0.35 + words * 0.3);
    const n = Math.floor(secs * rate);
    const out = new Int16Array(n);
    let phase = 0;
    const syl = 4.2 + Math.random();
    for (let i = 0; i < n; i++) {
      const t = i / rate;
      const f0 = 118 + 14 * Math.sin(t * 1.7) + 8 * Math.sin(t * 5.3);
      phase += (2 * Math.PI * f0) / rate;
      const env = Math.max(0, Math.sin(Math.PI * ((t * syl) % 1))) ** 1.6;
      const fade = Math.min(1, t / 0.05, (secs - t) / 0.12);
      const s = 0.55 * Math.sin(phase) + 0.3 * Math.sin(2 * phase) + 0.18 * Math.sin(3 * phase + 0.4) + 0.08 * Math.sin(5 * phase);
      out[i] = Math.round(s * env * fade * 0.16 * 32767);
    }
    return out;
  }

  function pcmResponse(text) {
    const pcm = synthPcm(text);
    const bytes = new Uint8Array(pcm.buffer);
    const stream = new ReadableStream({
      start(c) {
        const chunk = 9600;
        for (let i = 0; i < bytes.length; i += chunk) c.enqueue(bytes.slice(i, i + chunk));
        c.close();
      },
    });
    return new Response(stream, {
      status: 200,
      headers: {
        "Content-Type": "audio/pcm; rate=24000; encoding=signed-integer; bits=16; channels=1",
        "X-TTS-Sample-Rate": "24000",
        "X-TTS-Summary": encodeURIComponent(text),
      },
    });
  }

  async function speakResponse(text, voice, init) {
    if (opt.voice === "off") return pcmResponse("");
    if (realTts === null) await probeRealTts();
    if (realTts) {
      try {
        const r = await realFetch("/api/tts/speak", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ text, voice: voice || undefined }),
          signal: init && init.signal,
        });
        console.info(`[demo] speak via server: ${r.status} ${r.headers.get("Content-Type") || ""} "${text.slice(0, 40)}"`);
        if (r.ok) return r;
        const errText = await r.text().catch(() => "");
        console.warn(`[demo] server TTS returned ${r.status}, falling back to synthetic voice:`, errText.slice(0, 200));
      } catch (e) {
        if (e && e.name === "AbortError") throw e;
        console.warn("[demo] server TTS request failed, using synthetic voice:", e && e.message);
      }
      if (opt.voice === "real") return json(503, { error: "TTS unavailable" });
    }
    console.info(`[demo] speak via synthetic voice: "${text.slice(0, 40)}"`);
    return pcmResponse(text);
  }

  // -------------------------------------------------------------------------
  // Virtual REST API
  // -------------------------------------------------------------------------
  const waiters = []; // {botId, resolve}
  const unknownLogged = new Set();

  async function route(method, path, query, body, init) {
    let m;
    const seg = path.split("/").filter(Boolean).map(decodeURIComponent); // ["api", ...]
    const s = seg.slice(1);
    const is = (...parts) => parts.length === s.length && parts.every((p, i) => p === "*" || p === s[i]);

    if (method === "GET" && is("me")) return json(200, world.me);
    if (method === "GET" && is("pods")) return json(200, world.pods.map(podView));
    if (method === "GET" && is("pods", "*")) {
      const p = findPod(s[1]);
      return p ? json(200, p) : json(404, { error: "pod not found" });
    }
    if (method === "PUT" && is("pods", "*")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      const b = body && typeof body === "object" ? body : {};
      if (b.egress_policy !== undefined && b.egress_policy !== null) {
        if (p.locked) return json(423, { error: "Pod workspace is locked" });
        const pol = b.egress_policy;
        const mode = String(pol.mode || "standard").trim().toLowerCase();
        if (!["standard", "strict", "offline"].includes(mode)) {
          return json(400, { error: `invalid egress firewall mode "${mode}"` });
        }
        const prevMode = String((p.egress_policy && p.egress_policy.mode) || "standard").toLowerCase();
        p.egress_policy = {
          mode,
          ...(mode === "strict" && typeof pol.allow_dns === "boolean" ? { allow_dns: pol.allow_dns } : {}),
          ...(Array.isArray(pol.allow_rules) && pol.allow_rules.length ? { allow_rules: pol.allow_rules } : {}),
          ...(Array.isArray(pol.deny_rules) && pol.deny_rules.length ? { deny_rules: pol.deny_rules } : {}),
        };
        const isRunning = Boolean(p.vm_status && (p.vm_status.state === "active" || p.vm_status.state === "idle_grace"));
        if (isRunning && (prevMode === "offline") !== (mode === "offline")) {
          setVM(p, "reaped");
        }
      }
      if (b.env !== undefined) {
        if (p.locked) return json(423, { error: "Pod workspace is locked" });
        p.env = b.env && typeof b.env === "object" ? { ...b.env } : {};
      }
      if (typeof b.display_name === "string" && b.display_name.trim()) p.display_name = b.display_name.trim();
      if (typeof b.sandbox_image === "string" && b.sandbox_image.trim()) p.sandbox_image = b.sandbox_image.trim();
      if (typeof b.idle_reap_seconds === "number" && b.idle_reap_seconds > 0) p.idle_reap_seconds = b.idle_reap_seconds;
      if (typeof b.cpu_limit === "number") p.cpu_limit = b.cpu_limit;
      if (typeof b.memory_limit_mb === "number") p.memory_limit_mb = b.memory_limit_mb;
      if (typeof b.ssh_enabled === "boolean") p.ssh_enabled = b.ssh_enabled;
      if (typeof b.allow_privileged_messages === "boolean") p.allow_privileged_messages = b.allow_privileged_messages;
      if (Array.isArray(b.allowed_privileged_pods)) p.allowed_privileged_pods = b.allowed_privileged_pods.slice();
      if (Array.isArray(b.disabled_skills)) p.disabled_skills = b.disabled_skills.slice();
      if (typeof b.auto_lock_seconds === "number" && p.encrypted) p.auto_lock_seconds = b.auto_lock_seconds;
      return json(200, p);
    }
    if (method === "GET" && is("pods", "*", "bots")) {
      const p = findPod(s[1]);
      return json(200, p ? p.bots : []);
    }
    if (method === "GET" && (is("pods", "*", "vm") || is("pods", "*", "container") || is("pods", "*", "top"))) {
      const p = findPod(s[1]);
      return p ? json(200, p.vm_status) : json(404, { error: "pod not found" });
    }
    if (method === "GET" && is("pods", "*", "workspace", "list")) {
      const p = findPod(s[1]);
      return json(200, listDir(p, query.get("path") || "/workspace"));
    }
    if (method === "GET" && is("pods", "*", "workspace", "view")) {
      const p = findPod(s[1]);
      return viewFile(p, query.get("path") || "");
    }
    if (method === "POST" && is("pods", "*", "workspace", "delete")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      if (p.locked) return json(423, { error: "Pod workspace is locked" });
      return deleteWorkspaceDemoPaths(p, body && body.paths);
    }
    if (method === "POST" && is("pods", "*", "workspace", "rename")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      if (p.locked) return json(423, { error: "Pod workspace is locked" });
      return renameWorkspaceDemoPath(p, body && body.path, body && body.new_name);
    }
    if (method === "POST" && is("pods", "*", "workspace", "move")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      if (p.locked) return json(423, { error: "Pod workspace is locked" });
      return moveWorkspaceDemoPaths(p, body && body.paths, body && body.dest_dir);
    }
    if (method === "GET" && is("pods", "*", "terminal", "status")) return json(200, { active: false });
    if (method === "GET" && is("pods", "*", "webhooks")) return json(200, []);
    if (method === "PUT" && is("pods", "*", "firewall")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      if (p.locked) return json(423, { error: "Pod workspace is locked" });
      const mode = String((body && body.mode) || "standard").trim().toLowerCase();
      if (!["standard", "strict", "offline"].includes(mode)) {
        return json(400, { error: `invalid egress firewall mode "${mode}"` });
      }
      const prevMode = String((p.egress_policy && p.egress_policy.mode) || "standard").toLowerCase();
      const nextPolicy = {
        mode,
        ...(mode === "strict" && body && typeof body.allow_dns === "boolean" ? { allow_dns: body.allow_dns } : {}),
        ...(body && Array.isArray(body.allow_rules) && body.allow_rules.length ? { allow_rules: body.allow_rules } : {}),
        ...(body && Array.isArray(body.deny_rules) && body.deny_rules.length ? { deny_rules: body.deny_rules } : {}),
      };
      p.egress_policy = nextPolicy;
      const isRunning = Boolean(p.vm_status && (p.vm_status.state === "active" || p.vm_status.state === "idle_grace"));
      let applied = "on_next_boot";
      if (isRunning) {
        if ((prevMode === "offline") !== (mode === "offline")) {
          applied = "restarted";
          setVM(p, "reaped");
        } else {
          applied = "live";
        }
      }
      return json(200, { egress_policy: nextPolicy, applied });
    }
    if (method === "POST" && is("pods", "*", "packages", "build")) {
      const p = findPod(s[1]);
      if (!p) return json(404, { error: "pod not found" });
      if (p.locked) return json(423, { error: "Pod workspace is locked" });
      const rawPkgs = body && Array.isArray(body.packages) ? body.packages : p.extra_packages || [];
      const pkgRe = /^[a-z0-9][a-z0-9+.-]{0,63}$/;
      const clean = [];
      for (const raw of rawPkgs) {
        const pkg = String(raw ?? "").trim();
        if (!pkg) continue;
        if (!pkgRe.test(pkg) || /[\r\n]/.test(String(raw ?? ""))) {
          return json(400, { error: `invalid apt package name "${pkg}"` });
        }
        if (!clean.includes(pkg)) clean.push(pkg);
      }
      if (clean.length > 64) return json(400, { error: "too many apt packages: maximum is 64" });
      const restart = !body || body.restart !== false;
      p.extra_packages = clean;
      const safeSlug =
        String(p.slug || "pod")
          .toLowerCase()
          .replace(/[^a-z0-9]+/g, "-")
          .replace(/^-+|-+$/g, "")
          .slice(0, 63)
          .replace(/-+$/g, "") || "pod";
      const tag = clean.length > 0 ? `ratchet-pod-img-${safeSlug}-demo0001:latest` : "";
      const events =
        clean.length > 0
          ? [
              { type: "log", line: `Step 1/5 : FROM ${p.sandbox_image || "ratchet-sandbox:latest"}` },
              { type: "log", line: `Step 4/5 : RUN apt-get update && apt-get install -y --no-install-recommends ${clean.join(" ")}` },
              { type: "log", line: "Step 5/5 : USER 1000:1000" },
              { type: "log", line: `Successfully tagged ${tag}` },
              { type: "done", image: tag, packages: clean, restarted: restart },
            ]
          : [
              { type: "log", line: `Cleared extra apt packages; reverted to base image ${p.sandbox_image || "ratchet-sandbox:latest"}` },
              { type: "done", image: "", packages: [], restarted: restart },
            ];
      if (restart) setVM(p, "reaped", { image: tag || p.sandbox_image || "ratchet-sandbox:latest" });
      const enc = new TextEncoder();
      const stream = new ReadableStream({
        async start(c) {
          for (const ev of events) {
            await sleepRaw(45);
            c.enqueue(enc.encode(JSON.stringify(ev) + "\n"));
          }
          c.close();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { "Content-Type": "application/x-ndjson", "Cache-Control": "no-store" },
      });
    }
    if (method === "GET" && is("bots", "*")) {
      try {
        return json(200, findBot(s[1]).bot);
      } catch {
        return json(404, { error: "bot not found" });
      }
    }
    if (method === "GET" && is("bots", "*", "messages")) {
      let r;
      try {
        r = findBot(s[1]);
      } catch {
        return json(404, { error: "bot not found" });
      }
      const before = parseInt(query.get("before_seq") || "0", 10) || 0;
      const all = world.threads.get(r.bot.id) || [];
      const msgs = before ? all.filter((x) => x.seq < before).slice(-100) : all.slice(-100);
      return json(200, {
        messages: msgs,
        checkpoints: [],
        paused_events: [],
        live: before ? undefined : { bot_id: r.bot.id, pod_id: r.pod.id, state: r.bot.state, current_activity: r.bot.current_activity || "", seq: 0, updated_at: nowISO() },
      });
    }
    if (method === "POST" && is("bots", "*", "messages")) {
      const { pod, bot } = findBot(s[1]);
      const content = String((body && body.content) || "").trim();
      if (!content) return json(400, { error: "content cannot be empty" });
      const msg = appendMessage(pod, bot, userMsg(pod, bot, "user_message", world.me.user, content));
      for (let i = waiters.length - 1; i >= 0; i--) {
        if (waiters[i].botId === bot.id) waiters.splice(i, 1)[0].resolve(msg);
      }
      return json(201, msg);
    }
    if (method === "GET" && is("bots", "*", "speech")) {
      let r;
      try {
        r = findBot(s[1]);
      } catch {
        return json(200, { events: [], has_more: false });
      }
      return json(200, { events: (world.speech.get(r.bot.id) || []).slice(-100), has_more: false });
    }
    if (method === "GET" && is("bots", "*", "schedules")) return json(200, []);
    if (method === "POST" && is("bots", "*", "stop")) {
      const { pod, bot } = findBot(s[1]);
      setBotState(pod, bot, "sleeping");
      return json(200, { ok: true });
    }
    if (method === "POST" && is("bots", "*", "resolve-tool-error")) {
      let r;
      try {
        r = findBot(s[1]);
      } catch {
        return json(404, { error: "bot not found" });
      }
      const cid = String((body && body.tool_call_id) || "").trim();
      if (!cid) return json(400, { error: "tool_call_id is required" });
      const msgs = world.threads.get(r.bot.id) || [];
      const target = [...msgs].reverse().find((x) => x.role === "tool" && x.tool_call_id === cid);
      if (!target) return json(404, { error: "tool call not found" });
      target.tool_error_resolved = true;
      target.tool_error_resolution =
        String((body && body.resolution) || "").trim().slice(0, 500) || "Marked resolved by user";
      publish({ type: "message_updated", pod_id: r.pod.id, bot_id: r.bot.id, payload: target });
      return json(200, target);
    }
    if (method === "POST" && is("bots", "*", "messages", "*", "speech")) {
      const { bot } = findBot(s[1]);
      const m = (world.threads.get(bot.id) || []).find((x) => String(x.seq) === s[3]);
      return speakResponse(m ? stripMarkup(m.content) : "", body && body.voice, init);
    }
    if (method === "POST" && is("tts", "speak")) return speakResponse(String((body && body.text) || ""), body && body.voice, init);
    if (method === "GET" && is("tts", "voices")) return json(200, { enabled: true, default_voice: "default", voices: ["default"] });
    if (method === "GET" && is("logs")) return json(200, []);
    if (method === "POST" && is("presence")) return json(204);
    if (method === "GET" && is("account", "tts-pronunciations")) return json(200, { rules: [] });
    if (method === "GET" && is("account", "notifications")) return json(200, {});
    if (method === "GET" && is("account", "image-settings")) return json(200, { user: world.me.user, image_model: "", enabled: false });
    if (method === "GET" && is("security", "status")) return json(200, { vault_initialized: false, credentials: [] });
    if (method === "GET" && (is("skills") || is("ssh", "keys") || is("ssh", "clients") || is("push", "devices"))) {
      return json(200, is("skills") ? { skills: [], sources: [] } : []);
    }

    const key = method + " " + path;
    if (!unknownLogged.has(key)) {
      unknownLogged.add(key);
      console.info("[demo] not simulated:", key);
    }
    return json(method === "GET" ? 404 : 409, { error: "Not available in demo mode" });
  }

  function stripMarkup(s) {
    return String(s || "")
      .replace(/<[^>]+>/g, " ")
      .replace(/[`*_#>]/g, "")
      .replace(/\s+/g, " ")
      .trim()
      .slice(0, 400);
  }

  function cleanDemoTargetPath(raw) {
    if (typeof raw !== "string" || !raw || raw.includes("\x00") || !raw.startsWith("/workspace/")) return null;
    const parts = [];
    for (const seg of raw.split("/")) {
      if (!seg || seg === ".") continue;
      if (seg === "..") parts.pop();
      else parts.push(seg);
    }
    const clean = "/" + parts.join("/");
    if (clean === "/workspace" || !clean.startsWith("/workspace/")) return null;
    if (clean === "/workspace/.ratchet" || clean.startsWith("/workspace/.ratchet/")) return null;
    return clean;
  }

  function cleanDemoDestDir(raw) {
    if (raw === "/workspace") return "/workspace";
    return cleanDemoTargetPath(raw);
  }

  function demoHasPath(fm, dm, target) {
    if (target === "/workspace" || dm.has(target)) return { exists: true, isDir: true };
    if (fm.has(target)) return { exists: true, isDir: false };
    for (const k of fm.keys()) {
      if (k.startsWith(target + "/")) return { exists: true, isDir: true };
    }
    for (const d of dm) {
      if (d.startsWith(target + "/")) return { exists: true, isDir: true };
    }
    return { exists: false, isDir: false };
  }

  function demoRelocatePath(fm, dm, src, dst, isDir) {
    if (!isDir) {
      if (fm.has(src)) {
        fm.set(dst, fm.get(src));
        fm.delete(src);
      }
      return;
    }
    dm.delete(src);
    dm.add(dst);
    const prefix = src + "/";
    for (const [k, v] of [...fm.entries()]) {
      if (k.startsWith(prefix)) {
        fm.delete(k);
        fm.set(dst + "/" + k.slice(prefix.length), v);
      }
    }
    for (const d of [...dm]) {
      if (d.startsWith(prefix)) {
        dm.delete(d);
        dm.add(dst + "/" + d.slice(prefix.length));
      }
    }
  }

  function deleteWorkspaceDemoPaths(pod, rawPaths) {
    if (!Array.isArray(rawPaths) || rawPaths.length === 0 || rawPaths.length > 500) {
      return json(400, { error: "invalid workspace paths" });
    }
    const fm = world.files.get(pod.id) || new Map();
    const dm = world.dirs.get(pod.id) || new Set(["/workspace"]);
    const unique = [];
    for (const rp of rawPaths) {
      const cp = cleanDemoTargetPath(rp);
      if (!cp) return json(400, { error: "invalid workspace path" });
      if (!unique.includes(cp)) unique.push(cp);
    }
    const dirSet = new Set(unique.filter((p) => demoHasPath(fm, dm, p).isDir));
    const targets = unique.filter((p) => ![...dirSet].some((d) => d !== p && p.startsWith(d + "/")));
    for (const t of targets) {
      if (!demoHasPath(fm, dm, t).exists) return json(404, { error: `workspace path not found: ${t}` });
    }
    for (const t of targets) {
      const { isDir } = demoHasPath(fm, dm, t);
      fm.delete(t);
      dm.delete(t);
      if (isDir) {
        const prefix = t + "/";
        for (const k of [...fm.keys()]) if (k.startsWith(prefix)) fm.delete(k);
        for (const d of [...dm]) if (d.startsWith(prefix)) dm.delete(d);
      }
    }
    publish({ type: "workspace_changed", pod_id: pod.id, payload: { pod_id: pod.id, paths: targets, reason: "delete" } });
    return json(200, { deleted: targets });
  }

  function renameWorkspaceDemoPath(pod, rawSrc, newName) {
    const cleanSrc = cleanDemoTargetPath(rawSrc);
    if (!cleanSrc) return json(400, { error: "invalid workspace path" });
    if (
      typeof newName !== "string" ||
      !newName.trim() ||
      newName === "." ||
      newName === ".." ||
      newName.includes("/") ||
      newName.includes("\\") ||
      /[\x00-\x1f\x7f]/.test(newName) ||
      new TextEncoder().encode(newName).length > 255
    ) {
      return json(400, { error: "invalid new_name" });
    }
    const parent = cleanSrc.slice(0, cleanSrc.lastIndexOf("/")) || "/workspace";
    const dst = parent + "/" + newName;
    if (dst === "/workspace/.ratchet" || dst.startsWith("/workspace/.ratchet/")) {
      return json(400, { error: "/workspace/.ratchet is protected" });
    }
    const fm = world.files.get(pod.id) || new Map();
    const dm = world.dirs.get(pod.id) || new Set(["/workspace"]);
    const info = demoHasPath(fm, dm, cleanSrc);
    if (!info.exists) return json(404, { error: `workspace path not found: ${cleanSrc}` });
    if (dst !== cleanSrc) {
      if (demoHasPath(fm, dm, dst).exists) return json(409, { error: `workspace destination already exists: ${dst}` });
      demoRelocatePath(fm, dm, cleanSrc, dst, info.isDir);
    }
    publish({ type: "workspace_changed", pod_id: pod.id, payload: { pod_id: pod.id, paths: dst === cleanSrc ? [cleanSrc] : [cleanSrc, dst], reason: "rename" } });
    return json(200, { from: cleanSrc, to: dst, path: dst, name: newName });
  }

  function moveWorkspaceDemoPaths(pod, rawPaths, rawDest) {
    if (!Array.isArray(rawPaths) || rawPaths.length === 0 || rawPaths.length > 500) {
      return json(400, { error: "invalid workspace paths" });
    }
    const destDir = cleanDemoDestDir(rawDest);
    if (!destDir) return json(400, { error: "invalid dest_dir" });
    const fm = world.files.get(pod.id) || new Map();
    const dm = world.dirs.get(pod.id) || new Set(["/workspace"]);
    const destInfo = demoHasPath(fm, dm, destDir);
    if (!destInfo.exists) return json(404, { error: `destination directory not found: ${destDir}` });
    if (!destInfo.isDir) return json(400, { error: `destination ${destDir} is not a directory` });
    const unique = [];
    for (const rp of rawPaths) {
      const cp = cleanDemoTargetPath(rp);
      if (!cp) return json(400, { error: "invalid workspace path" });
      if (!unique.includes(cp)) unique.push(cp);
    }
    const dirSet = new Set(unique.filter((p) => demoHasPath(fm, dm, p).isDir));
    const targets = unique.filter((p) => ![...dirSet].some((d) => d !== p && p.startsWith(d + "/")));
    const seenBases = new Set();
    const plan = [];
    for (const src of targets) {
      const info = demoHasPath(fm, dm, src);
      if (!info.exists) return json(404, { error: `workspace path not found: ${src}` });
      if (destDir === src || destDir.startsWith(src + "/")) {
        return json(400, { error: "cannot move a directory into itself or its own descendant" });
      }
      const base = src.split("/").pop();
      if (seenBases.has(base)) return json(409, { error: `duplicate filename "${base}" in selection` });
      seenBases.add(base);
      const dst = destDir + "/" + base;
      if (dst === "/workspace/.ratchet" || dst.startsWith("/workspace/.ratchet/")) {
        return json(400, { error: "/workspace/.ratchet is protected" });
      }
      const srcParent = src.slice(0, src.lastIndexOf("/")) || "/workspace";
      if (srcParent === destDir) continue;
      if (demoHasPath(fm, dm, dst).exists) return json(409, { error: `workspace destination already exists: ${dst}` });
      plan.push({ src, dst, isDir: info.isDir });
    }
    const moved = [];
    for (const pm of plan) {
      demoRelocatePath(fm, dm, pm.src, pm.dst, pm.isDir);
      moved.push({ from: pm.src, to: pm.dst });
    }
    if (moved.length > 0) {
      const affected = [];
      for (const m of moved) affected.push(m.from, m.to);
      publish({ type: "workspace_changed", pod_id: pod.id, payload: { pod_id: pod.id, paths: affected, reason: "move" } });
    }
    return json(200, { dest_dir: destDir, moved });
  }

  function listDir(pod, dir) {
    dir = normPath(dir);
    const fm = (pod && world.files.get(pod.id)) || new Map();
    const dm = (pod && world.dirs.get(pod.id)) || new Set(["/workspace"]);
    const entries = new Map();
    for (const [p, content] of fm) {
      if (!p.startsWith(dir + "/")) continue;
      const rest = p.slice(dir.length + 1);
      const name = rest.split("/")[0];
      const isDir = rest.includes("/");
      if (!entries.has(name))
        entries.set(name, { name, path: dir + "/" + name, is_dir: isDir, size: isDir ? 0 : content.length, mod_time: nowISO() });
    }
    for (const d of dm) {
      if (!d.startsWith(dir + "/")) continue;
      const rest = d.slice(dir.length + 1);
      if (rest.includes("/")) continue;
      if (!entries.has(rest)) {
        const hasChild = [...fm.keys()].some((k) => k.startsWith(d + "/")) || [...dm].some((sd) => sd.startsWith(d + "/"));
        entries.set(rest, { name: rest, path: d, is_dir: true, empty: !hasChild, size: 0, mod_time: nowISO() });
      }
    }
    const list = Array.from(entries.values()).sort((a, b) => (a.is_dir === b.is_dir ? a.name.localeCompare(b.name) : a.is_dir ? -1 : 1));
    return { path: dir, entries: list };
  }

  function viewFile(pod, path) {
    path = normPath(path);
    const fm = (pod && world.files.get(pod.id)) || new Map();
    if (!fm.has(path)) return json(404, { error: "file not found" });
    const content = fm.get(path);
    const name = path.split("/").pop();
    const kind = /\.md$/i.test(name) ? "markdown" : "text";
    return json(200, { path, name, kind, mime: kind === "markdown" ? "text/markdown" : "text/plain", content, total_size: content.length, raw_url: "" });
  }

  window.fetch = async function demoFetch(input, init = {}) {
    const url = new URL(typeof input === "string" ? input : input.url, location.href);
    if (url.origin !== location.origin || !url.pathname.startsWith("/api/")) return realFetch(input, init);
    await worldReady;
    const method = String(init.method || (typeof input !== "string" && input.method) || "GET").toUpperCase();
    let body = null;
    if (typeof init.body === "string") {
      try {
        body = JSON.parse(init.body);
      } catch {
        body = init.body;
      }
    }
    await sleepRaw(15 + Math.random() * 25); // a believable round trip
    return route(method, url.pathname, url.searchParams, body, init);
  };

  // -------------------------------------------------------------------------
  // Overlay: cursor, captions, control bar, start gate, library
  // -------------------------------------------------------------------------
  const css = `
  .demo-cursor{position:fixed;left:0;top:0;z-index:2147483646;pointer-events:none;width:44px;height:44px;transform:translate(-200px,-200px);will-change:transform;filter:drop-shadow(0 4px 6px rgba(0,0,0,.55))}
  .demo-cursor svg{width:100%;height:100%;transition:transform .09s ease}
  .demo-cursor.down svg{transform:scale(.84)}
  .demo-ripple{position:fixed;z-index:2147483645;pointer-events:none;width:18px;height:18px;margin:-9px 0 0 -9px;border-radius:50%;border:3px solid #7ee787;animation:demo-rip .5s ease-out forwards}
  @keyframes demo-rip{from{transform:scale(.4);opacity:1}to{transform:scale(3.4);opacity:0}}
  .demo-caption{position:fixed;left:50%;bottom:clamp(84px,14vh,140px);transform:translateX(-50%);z-index:2147483640;max-width:min(760px,calc(100vw - 32px));padding:12px 18px;border-radius:10px;background:rgba(5,8,12,.9);border:1px solid #2e3949;color:#e6edf3;font:500 17px/1.45 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;text-align:center;pointer-events:none;opacity:0;transition:opacity .35s ease}
  .demo-caption.on{opacity:1}
  .demo-bar{position:fixed;top:10px;left:50%;transform:translateX(-50%);z-index:2147483641;display:flex;align-items:center;gap:6px;padding:5px 6px 5px 14px;border-radius:999px;background:rgba(16,20,29,.94);border:1px solid #2e3949;color:#e6edf3;font:13px -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;box-shadow:0 6px 20px rgba(0,0,0,.4)}
  .demo-bar b{color:#7ee787;font-weight:600}
  .demo-bar .t{max-width:34vw;overflow:hidden;white-space:nowrap;text-overflow:ellipsis;color:#8b98ab}
  .demo-bar button{min-width:34px;height:30px;border-radius:999px;border:1px solid #2e3949;background:#151a25;color:#e6edf3;font:inherit;cursor:pointer;padding:0 10px}
  .demo-bar button:hover{border-color:#7ee787}
  .demo-bar .prog{width:80px;height:4px;border-radius:2px;background:#232b3a;overflow:hidden}
  .demo-bar .prog i{display:block;height:100%;width:0;background:#7ee787;transition:width .3s}
  .demo-gate,.demo-lib{position:fixed;inset:0;z-index:2147483642;display:grid;place-items:center;background:rgba(6,8,12,.82);backdrop-filter:blur(3px);color:#e6edf3;font:16px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;padding:16px;overflow:auto}
  .demo-card{max-width:560px;width:100%;background:#10141d;border:1px solid #2e3949;border-radius:14px;padding:28px}
  .demo-card h1{margin:0 0 6px;font-size:28px;line-height:1.15;color:#7ee787}
  .demo-card p{margin:0 0 18px;color:#b7c2d0}
  .demo-card .note{font-size:13px;color:#8b98ab;margin:16px 0 0}
  .demo-play{min-height:44px;padding:0 22px;border-radius:10px;border:0;background:#7ee787;color:#0b0e14;font-family:inherit;font-size:16px;font-weight:600;cursor:pointer}
  .demo-play:focus-visible,.demo-item:focus-visible{outline:2px solid #39c5cf;outline-offset:2px}
  .demo-lib .demo-card{max-width:760px}
  .demo-list{display:grid;gap:10px}
  .demo-item{display:block;text-align:left;width:100%;padding:14px 16px;border-radius:10px;border:1px solid #2e3949;background:#151a25;color:inherit;font:inherit;cursor:pointer}
  .demo-item:hover{border-color:#7ee787}
  .demo-item b{display:block;color:#e6edf3;font-size:17px}
  .demo-item span{color:#8b98ab;font-size:14px}
  @media (prefers-reduced-motion: reduce){.demo-ripple{animation:none;opacity:0}}
  `;
  function mountStyle() {
    const st = document.createElement("style");
    st.textContent = css;
    document.head.appendChild(st);
  }

  const cursor = {
    el: null,
    x: -100,
    y: -100,
    mount() {
      if (!opt.cursor) return;
      const el = document.createElement("div");
      el.className = "demo-cursor";
      el.innerHTML =
        '<svg viewBox="0 0 32 32" aria-hidden="true"><path d="M5 3 L5 25 L11 19.5 L15 29 L19.2 27.2 L15.2 18 L23.5 18 Z" fill="#fff" stroke="#0b0e14" stroke-width="2" stroke-linejoin="round"/></svg>';
      document.body.appendChild(el);
      this.el = el;
      this.x = window.innerWidth * 0.62;
      this.y = window.innerHeight * 0.7;
      this.place();
    },
    place() {
      // The arrow's tip sits ~5px into the svg; offset so the tip is the hotspot.
      if (this.el) this.el.style.transform = `translate(${this.x - 7}px, ${this.y - 4}px)`;
    },
    async moveTo(x, y, ms) {
      const sx = this.x,
        sy = this.y;
      const dist = Math.hypot(x - sx, y - sy);
      const dur = ms ?? Math.min(1100, 260 + dist * 0.75);
      // A gentle arc: offset the midpoint perpendicular to the path.
      const bend = Math.min(80, dist * 0.18) * (Math.random() < 0.5 ? -1 : 1);
      const nx = -(y - sy) / (dist || 1),
        ny = (x - sx) / (dist || 1);
      const cx = (sx + x) / 2 + nx * bend,
        cy = (sy + y) / 2 + ny * bend;
      const t0 = performance.now();
      const total = dur / opt.speed;
      await new Promise((res) => {
        const step = (now) => {
          let t = Math.min(1, (now - t0) / total);
          const e = t < 0.5 ? 4 * t * t * t : 1 - (-2 * t + 2) ** 3 / 2;
          const u = 1 - e;
          this.x = u * u * sx + 2 * u * e * cx + e * e * x;
          this.y = u * u * sy + 2 * u * e * cy + e * e * y;
          this.place();
          if (t < 1) requestAnimationFrame(step);
          else res();
        };
        requestAnimationFrame(step);
      });
    },
    async press() {
      if (this.el) this.el.classList.add("down");
      const r = document.createElement("div");
      r.className = "demo-ripple";
      r.style.left = this.x + "px";
      r.style.top = this.y + "px";
      document.body.appendChild(r);
      setTimeout(() => r.remove(), 600);
      await sleepRaw(90 / opt.speed);
      if (this.el) this.el.classList.remove("down");
    },
  };

  let captionEl = null;
  function caption(text) {
    if (!opt.captions) return;
    if (!captionEl) {
      captionEl = document.createElement("div");
      captionEl.className = "demo-caption";
      captionEl.setAttribute("role", "status");
      document.body.appendChild(captionEl);
    }
    if (!text) {
      captionEl.classList.remove("on");
      return;
    }
    captionEl.textContent = text;
    captionEl.classList.add("on");
  }

  // -------------------------------------------------------------------------
  // Player: pause/resume aware timing
  // -------------------------------------------------------------------------
  const player = {
    paused: false,
    stopped: false,
    progress: 0,
    resumeWaiters: [],
    async gate() {
      while (this.paused && !this.stopped) await new Promise((r) => this.resumeWaiters.push(r));
      if (this.stopped) throw new DemoStopped();
    },
    setPaused(v) {
      this.paused = v;
      if (!v) this.resumeWaiters.splice(0).forEach((r) => r());
      renderBar();
    },
  };
  class DemoStopped extends Error {}

  async function wait(ms) {
    let left = ms / opt.speed;
    while (left > 0) {
      await player.gate();
      const slice = Math.min(left, 100);
      await sleepRaw(slice);
      left -= slice;
    }
    await player.gate();
  }

  // -------------------------------------------------------------------------
  // Director API handed to scenes
  // -------------------------------------------------------------------------
  function resolveTarget(target) {
    if (target && typeof target === "object" && "x" in target) return { el: null, x: target.x, y: target.y };
    const el = typeof target === "string" ? document.querySelector(target) : target;
    if (!el) throw new Error(`[demo] element not found: ${target}`);
    el.scrollIntoView({ block: "nearest", inline: "nearest" });
    const r = el.getBoundingClientRect();
    return { el, x: r.left + Math.min(r.width / 2, r.width - 8), y: r.top + r.height / 2 };
  }

  async function waitFor(selector, timeout = 8000) {
    const t0 = Date.now();
    for (;;) {
      const el = document.querySelector(selector);
      if (el && el.getClientRects().length) return el;
      if (Date.now() - t0 > timeout) throw new Error(`[demo] timed out waiting for ${selector}`);
      await player.gate();
      await sleepRaw(60);
    }
  }

  function fireClick(el, x, y) {
    const o = { bubbles: true, cancelable: true, composed: true, clientX: x, clientY: y, button: 0, view: window };
    el.dispatchEvent(new PointerEvent("pointerdown", Object.assign({ pointerId: 1, pointerType: "mouse", isPrimary: true }, o)));
    el.dispatchEvent(new MouseEvent("mousedown", o));
    if (typeof el.focus === "function") el.focus({ preventScroll: true });
    el.dispatchEvent(new PointerEvent("pointerup", Object.assign({ pointerId: 1, pointerType: "mouse", isPrimary: true }, o)));
    el.dispatchEvent(new MouseEvent("mouseup", o));
    el.dispatchEvent(new MouseEvent("click", o));
  }

  const valueSetter = (el) =>
    Object.getOwnPropertyDescriptor(el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype, "value").set;

  function chunkText(text, avg) {
    // Split into token-like pieces so streaming looks like a model, not a typist.
    const out = [];
    const re = /\s*\S{1,6}|\s+/g;
    let m;
    while ((m = re.exec(text))) out.push(m[0]);
    if (avg > 1) {
      const merged = [];
      for (let i = 0; i < out.length; i += 2) merged.push(out[i] + (out[i + 1] || ""));
      return merged;
    }
    return out;
  }

  const director = {
    opt,
    wait,
    caption,
    waitFor,
    async moveTo(target, ms) {
      await player.gate();
      const { x, y } = resolveTarget(typeof target === "string" ? await waitFor(target) : target);
      await cursor.moveTo(x, y, ms);
    },
    async click(target, opts = {}) {
      await player.gate();
      const el = typeof target === "string" ? await waitFor(target) : target;
      const p = resolveTarget(el);
      await cursor.moveTo(p.x, p.y, opts.ms);
      await wait(opts.hover ?? 140);
      await cursor.press();
      fireClick(p.el, p.x, p.y);
      await wait(opts.after ?? 250);
    },
    async type(target, text, opts = {}) {
      const el = typeof target === "string" ? await waitFor(target) : target;
      if (document.activeElement !== el) await director.click(el, { after: 120 });
      const set = valueSetter(el);
      const base = opts.replace ? "" : el.value;
      let cur = base;
      const cps = opts.cps || 16; // characters per second
      for (const ch of String(text)) {
        await player.gate();
        cur += ch;
        set.call(el, cur);
        el.dispatchEvent(new InputEvent("input", { bubbles: true, data: ch, inputType: "insertText" }));
        let d = 1000 / cps;
        d *= 0.55 + Math.random() * 0.9;
        if (/[ ,.]/.test(ch)) d *= 1.6;
        await wait(d);
      }
    },
    // Type into a bot's composer and press Send, like a user.
    async send(botRef, text, opts = {}) {
      const { bot } = findBot(botRef);
      await director.openBot(botRef);
      const sent = director.expectMessage(botRef);
      await director.type("#composer-input", text, opts);
      await wait(opts.beforeSend ?? 350);
      await director.click("#send-btn", { after: 50 });
      await sent;
      director.rest();
      return bot;
    },
    // Drift the cursor off the controls to a resting spot over the chat.
    rest() {
      const main = document.querySelector("#main");
      const r = main ? main.getBoundingClientRect() : { left: 0, top: 0, width: innerWidth, height: innerHeight };
      void cursor.moveTo(r.left + r.width * (0.72 + Math.random() * 0.1), r.top + r.height * (0.55 + Math.random() * 0.1), 900);
    },
    // Resolve when the UI posts a message to the bot (from any input path).
    expectMessage(botRef) {
      const { bot } = findBot(botRef);
      return new Promise((resolve) => waiters.push({ botId: bot.id, resolve }));
    },
    // Select a bot in the sidebar with the cursor (no-op if already open).
    async openBot(botRef, opts = {}) {
      const { bot } = findBot(botRef);
      const label = bot.display_name || bot.task_title || bot.name || "";
      const isOpen = () => document.querySelector("#composer-input") && document.querySelector("#composer-input").placeholder.includes(label);
      if (isOpen() && !opts.force) return;
      const row = document.querySelector(`.bot-row[data-bot-id="${CSS.escape(bot.id)}"], .task-row[data-bot-id="${CSS.escape(bot.id)}"]`);
      if (row) await director.click(row, { after: 400 });
      else location.hash = "#/bot/" + encodeURIComponent(bot.id);
      const t0 = Date.now();
      while (!isOpen() && Date.now() - t0 < 4000) await sleepRaw(60);
    },
    // Deliver a non-user event into a bot's timeline (timer, webhook, process exit, bot message).
    deliver(botRef, ev) {
      const { pod, bot } = findBot(botRef);
      const type = ev.type || "system_notice";
      return appendMessage(pod, bot, userMsg(pod, bot, type, ev.from || type, ev.content || "", null, { fromPod: ev.fromPod, hop: ev.hop }));
    },
    // Append a structured task_event card to a bot's (or task's) timeline.
    taskEvent(botRef, payload) {
      const { pod, bot } = findBot(botRef);
      return appendMessage(pod, bot, taskEventMsg(payload));
    },
    vm(podRef, state, extra) {
      const pod = findPod(podRef);
      if (pod) setVM(pod, state, extra);
    },
    state(botRef, state, activity) {
      const { pod, bot } = findBot(botRef);
      setBotState(pod, bot, state, activity);
    },
    setFile(podRef, path, content) {
      const pod = findPod(podRef);
      if (pod) world.files.get(pod.id).set(normPath(path), String(content));
    },
    // Play one bot turn. `steps` is a list of model iterations, each with any of:
    //   think: reasoning text (streamed into the collapsible thoughts)
    //   say:   spoken voice cue (TTS + avatar captions), 1–2 short sentences
    //   text:  visible Markdown reply (streamed)
    //   tools: [{name, args, result, ms, activity}] executed in order
    //          shorthand: {bash: "cmd", output: "...", exit: 0, ms}
    //                     {background: "cmd", proc: "p-1"}
    //                     {message: "other-bot", text: "..."}  (send_bot_message)
    async turn(botRef, steps, opts = {}) {
      const { pod, bot } = findBot(botRef);
      if (!Array.isArray(steps)) steps = [steps];
      const tps = opts.tps || 38; // streamed tokens per second
      if (pod.vm_status.state !== "active") {
        setVM(pod, "booting");
        await wait(opts.boot ?? 700);
        setVM(pod, "active", { active_turns: 1 });
      }
      setBotState(pod, bot, "thinking");
      await wait(opts.latency ?? 500);
      // Stream deltas and bot_state share one monotonic seq, as on the server:
      // the UI drops any state update older than the last delta it saw.
      for (const step of steps) {
        await player.gate();
        if (step.think) {
          for (const piece of chunkText(step.think, 2)) {
            await player.gate();
            publish({ type: "reasoning_delta", pod_id: pod.id, bot_id: bot.id, payload: { delta: piece, seq: ++world.stateSeq } });
            await wait(1000 / (tps * 1.4));
          }
          await wait(250);
        }
        if (step.say) speak(pod, bot, step.say, step.sayPhase || "opening");
        if (step.text) {
          for (const piece of chunkText(step.text, 1)) {
            await player.gate();
            publish({ type: "token_delta", pod_id: pod.id, bot_id: bot.id, payload: { delta: piece, seq: ++world.stateSeq } });
            await wait(1000 / tps);
          }
        }
        const calls = (step.tools || []).map((t, i) => normalizeTool(t, i));
        appendMessage(pod, bot, {
          role: "assistant",
          event_type: "assistant_reply",
          content: step.text || (calls.length ? "" : step.say || ""),
          reasoning_content: step.think || "",
          tool_calls: calls.length ? calls.map((c) => c.call) : undefined,
        });
        for (const c of calls) {
          setBotState(pod, bot, "running_tool", c.call.function.name);
          await wait(c.ms);
          appendMessage(pod, bot, { role: "tool", event_type: c.eventType || "tool_result", content: c.result, tool_call_id: c.call.id });
          if (c.after) await c.after(director);
        }
        if (calls.length) {
          setBotState(pod, bot, "thinking");
          await wait(opts.latency ?? 450);
        }
      }
      setBotState(pod, bot, "sleeping");
      bot.latest_reply_seq = world.seq;
    },
    // Speak a cue right now without a turn (e.g. host narration in a video).
    say(botRef, text) {
      const { pod, bot } = findBot(botRef);
      speak(pod, bot, text, "opening");
    },
  };

  let callSeq = 1;
  function normalizeTool(t, i) {
    let name = t.name,
      args = t.args || {},
      result = t.result ?? "",
      ms = t.ms ?? 900;
    if (t.bash != null) {
      name = "bash";
      args = Object.assign({ command: t.bash }, t.args || {});
      result = `exit_code: ${t.exit ?? 0}\n${t.output ?? ""}`;
    } else if (t.background != null) {
      name = "bash";
      const proc = t.proc || `p-${world.procSeq++}`;
      args = Object.assign({ command: t.background, background: true, notify_on_exit: true }, t.args || {});
      result = `Background process started: proc_id=${proc} log=/workspace/.ratchet/logs/${proc}.log`;
      ms = t.ms ?? 600;
    } else if (t.message != null) {
      name = "send_bot_message";
      args = { to_bot: t.message, message: t.text || "" };
      result = t.result ?? `Message delivered to ${t.message}.`;
    }
    return {
      call: { id: `call_demo_${callSeq++}_${i}`, type: "function", function: { name, arguments: JSON.stringify(args) } },
      result: String(result),
      ms,
      eventType: t.eventType,
      after: t.after,
    };
  }

  function speak(pod, bot, text, phase) {
    const ev = { id: world.speechId++, bot_id: bot.id, pod_id: pod.id, text, voice: bot.tts_voice || "", phase, seq: world.seq, created_at: nowISO() };
    if (!world.speech.has(bot.id)) world.speech.set(bot.id, []);
    world.speech.get(bot.id).push(ev);
    publish({
      type: "tts_speak",
      pod_id: pod.id,
      bot_id: bot.id,
      payload: { id: ev.id, text, voice: ev.voice, phase, seq: ev.seq, ts: ev.created_at },
    });
  }

  // -------------------------------------------------------------------------
  // Scene registry, control bar, start gate, library
  // -------------------------------------------------------------------------
  const scenes = [];
  let resolveWorld;
  const worldReady = new Promise((r) => (resolveWorld = r));
  let current = null;
  let barEl = null;

  function renderBar() {
    if (opt.clean || !barEl || !current) return;
    barEl.innerHTML = `<b>Demo</b><span class="t">${esc(current.title)}</span>
      <span class="prog" aria-hidden="true"><i style="width:${Math.round(player.progress * 100)}%"></i></span>
      <button type="button" data-d="pause" title="Pause or resume (space)">${player.paused ? "▶" : "❚❚"}</button>
      <button type="button" data-d="restart" title="Restart">↺</button>
      <button type="button" data-d="library" title="All demos">☰</button>
      <button type="button" data-d="exit" title="Leave demo mode">✕</button>`;
  }

  function mountBar() {
    if (opt.clean) return;
    barEl = document.createElement("div");
    barEl.className = "demo-bar";
    barEl.setAttribute("role", "toolbar");
    barEl.setAttribute("aria-label", "Demo controls");
    barEl.addEventListener("click", (e) => {
      const b = e.target.closest("button");
      if (!b || !e.isTrusted) return;
      const a = b.dataset.d;
      if (a === "pause") player.setPaused(!player.paused);
      if (a === "restart") location.reload();
      if (a === "library") location.href = location.pathname + "?demo";
      if (a === "exit") location.href = location.pathname;
    });
    document.body.appendChild(barEl);
    renderBar();
    document.addEventListener("keydown", (e) => {
      if (!e.isTrusted) return;
      if (e.key === " " && e.target === document.body) {
        e.preventDefault();
        player.setPaused(!player.paused);
      }
    });
  }

  function showGate(scene) {
    return new Promise((resolve) => {
      const g = document.createElement("div");
      g.className = "demo-gate";
      g.innerHTML = `<div class="demo-card" role="dialog" aria-modal="true" aria-labelledby="demo-gate-title">
        <h1 id="demo-gate-title">${esc(scene.title)}</h1>
        <p>${esc(scene.description || "")}</p>
        <button type="button" class="demo-play" id="demo-play-btn">Play demo</button>
        <p class="note">This is a recorded play running in the real Ratchet interface. Nothing here touches your Pods, bots or settings.</p>
      </div>`;
      document.body.appendChild(g);
      const btn = g.querySelector("#demo-play-btn");
      btn.focus();
      btn.addEventListener("click", () => {
        // Hide immediately, remove after the click finishes bubbling to
        // document's ttsUnlockOnGesture handler so WebAudio unlocks reliably.
        g.style.display = "none";
        queueMicrotask(() => g.remove());
        resolve();
      });
    });
  }

  function showEnd(scene) {
    const next = scenes[(scenes.indexOf(scene) + 1) % scenes.length];
    const g = document.createElement("div");
    g.className = "demo-gate";
    g.innerHTML = `<div class="demo-card" role="dialog" aria-modal="true" aria-labelledby="demo-end-title">
      <h1 id="demo-end-title">That's the demo</h1>
      <p>${esc(scene.title)} is over. Everything you saw is what your own bots do.</p>
      <div style="display:flex;flex-wrap:wrap;gap:10px">
        <button type="button" class="demo-play" data-e="replay">Replay</button>
        ${next && next !== scene ? `<button type="button" class="demo-item" style="width:auto" data-e="next"><b>Next: ${esc(next.title)}</b></button>` : ""}
        <button type="button" class="demo-item" style="width:auto" data-e="library"><b>All demos</b></button>
      </div>
      <p class="note"><a href="${esc(location.pathname)}" style="color:#39c5cf">Back to Ratchet</a></p></div>`;
    g.addEventListener("click", (e) => {
      const b = e.target.closest("[data-e]");
      if (!b) return;
      if (b.dataset.e === "replay") location.reload();
      if (b.dataset.e === "next") location.href = location.pathname + "?demo=" + encodeURIComponent(next.id);
      if (b.dataset.e === "library") location.href = location.pathname + "?demo";
    });
    document.body.appendChild(g);
  }

  function showLibrary() {
    const lib = document.createElement("div");
    lib.className = "demo-lib";
    const items = scenes
      .map(
        (s) => `<button type="button" class="demo-item" data-id="${esc(s.id)}"><b>${esc(s.title)}</b><span>${esc(s.description || "")}${s.seconds ? ` · ${esc(Math.max(1, Math.round(s.seconds / 10) * 10))} seconds` : ""}</span></button>`,
      )
      .join("");
    lib.innerHTML = `<div class="demo-card"><h1>Ratchet demos</h1>
      <p>Short self-playing walkthroughs. Each one runs the real interface against a pretend server, so you can watch without touching your own bots.</p>
      <div class="demo-list">${items || "<p>No demos are installed.</p>"}</div>
      <p class="note"><a href="${esc(location.pathname)}" style="color:#39c5cf">Back to Ratchet</a></p></div>`;
    lib.addEventListener("click", (e) => {
      const b = e.target.closest(".demo-item");
      if (b) location.href = location.pathname + "?demo=" + encodeURIComponent(b.dataset.id);
    });
    document.body.appendChild(lib);
  }

  async function run() {
    mountStyle();
    current = scenes.find((s) => s.id === demoId);
    if (!current) {
      buildWorld({ pods: [] });
      resolveWorld();
      showLibrary();
      return;
    }
    buildWorld(current.world || {});
    if (current.world && current.world.select) {
      const { bot } = findBot(current.world.select);
      history.replaceState(null, "", location.pathname + location.search + "#/bot/" + encodeURIComponent(bot.id));
    }
    resolveWorld();
    document.title = `${current.title} · Ratchet demo`;
    if (opt.voice === "auto" || opt.voice === "real") probeRealTts();
    if (!opt.autoplay) await showGate(current);
    cursor.mount();
    mountBar();
    await sleepRaw(600);
    document.documentElement.dataset.demoState = "playing";
    const total = (current.seconds || 60) * 1000;
    const t0 = Date.now();
    const tick = setInterval(() => {
      if (!player.paused) {
        player.progress = Math.min(0.98, (Date.now() - t0) / (total / opt.speed));
        renderBar();
      }
    }, 500);
    try {
      await current.play(director);
      player.progress = 1;
      document.documentElement.dataset.demoState = "done";
      caption("");
      if (!opt.clean) showEnd(current);
    } catch (e) {
      if (!(e instanceof DemoStopped)) {
        console.error("[demo] scene failed:", e);
        caption("This demo hit a snag: " + (e && e.message ? e.message : e));
        document.documentElement.dataset.demoState = "error";
      }
    } finally {
      clearInterval(tick);
      renderBar();
    }
  }

  window.RatchetDemo = {
    active: true,
    id: demoId,
    options: opt,
    register(scene) {
      if (!scene || !scene.id || typeof scene.play !== "function") throw new Error("[demo] scene needs id and play()");
      scenes.push(scene);
    },
    get scenes() {
      return scenes.slice();
    },
    director,
    pause: () => player.setPaused(true),
    resume: () => player.setPaused(false),
  };

  // Load the scene library, then start once the DOM and app shell exist.
  const s = document.createElement("script");
  s.src = "/demo-scenes.js";
  s.onload = () => {
    if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", () => run());
    else run();
  };
  s.onerror = () => {
    console.error("[demo] could not load demo-scenes.js");
    resolveWorld();
  };
  document.head.appendChild(s);
})();
