// Ratchet Web UI — a zero-dependency, reactive single-page application.
//
// It talks to the control-plane REST/SSE API described in internal/model/api.go
// and renders the pod-grouped, dark-mode engineering console from docs/design.md
// section 8. No framework, no CDN, no build step beyond web/build.mjs copying
// these files into internal/ui/dist/.

"use strict";

// ---------------------------------------------------------------------------
// Small utilities
// ---------------------------------------------------------------------------

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

const ESC_MAP = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};
function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => ESC_MAP[c]);
}
function escAttr(s) {
  return esc(s);
}
function num(v, d) {
  return v === undefined || v === null || v === "" ? d : v;
}

const LOGO_SVG = `
<svg class="logo-mark" viewBox="0 0 24 24" fill="none" aria-hidden="true">
  <circle cx="12" cy="12" r="4.4" stroke="#4f9cf9" stroke-width="2"/>
  <path d="M12 2.5v2.5M12 19v2.5M2.5 12H5M19 12h2.5M5.3 5.3l1.8 1.8M16.9 16.9l1.8 1.8M18.7 5.3l-1.8 1.8M7.1 16.9l-1.8 1.8" stroke="#4f9cf9" stroke-width="2" stroke-linecap="round"/>
</svg>`;

// ---------------------------------------------------------------------------
// Global application state
// ---------------------------------------------------------------------------

const state = {
  me: null,
  pods: [], // []model.PodWithDetails
  selectedBotId: null,
  threads: new Map(), // botId -> {messages, checkpoints, pausedEvents, beforeSeq, hasMore, loaded, loading}
  botStates: new Map(), // botId -> {state, current_activity}
  sse: "connecting", // connecting | open | closed
  streaming: null, // {botId, content, reasoning} live assistant reply being streamed
  closedPods: new Set(), // pod ids whose bot list is collapsed
  logs: [], // []model.LogEntry (newest first)
  unreadErrors: 0,
};

function selectedBot() {
  if (!state.selectedBotId) return null;
  for (const pod of state.pods) {
    const b = (pod.bots || []).find((x) => x.id === state.selectedBotId);
    if (b) return b;
  }
  return null;
}
function selectedPod() {
  const bot = selectedBot();
  return bot ? state.pods.find((p) => p.id === bot.pod_id) || null : null;
}
function findBot(id) {
  for (const p of state.pods) {
    const b = (p.bots || []).find((x) => x.id === id);
    if (b) return b;
  }
  return null;
}
function getThread(botId) {
  if (!state.threads.has(botId)) {
    state.threads.set(botId, {
      messages: [],
      checkpoints: [],
      pausedEvents: [],
      beforeSeq: 0,
      hasMore: false,
      loaded: false,
      loading: false,
    });
  }
  return state.threads.get(botId);
}

// ---------------------------------------------------------------------------
// API helper
// ---------------------------------------------------------------------------

async function api(path, opts = {}) {
  const init = { method: opts.method || "GET", headers: {} };
  if (opts.body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  const text = await res.text();
  if (!res.ok) {
    let msg = `${res.status} ${res.statusText}`;
    if (text) {
      try {
        const j = JSON.parse(text);
        if (j && typeof j === "object") msg = j.error || j.message || msg;
      } catch {
        /* not json */
      }
    }
    throw new Error(msg);
  }
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

// ---------------------------------------------------------------------------
// Toasts
// ---------------------------------------------------------------------------

function toast(msg, kind = "") {
  const root = $("#toast-root");
  const el = document.createElement("div");
  el.className = `toast ${kind}`;
  el.textContent = msg;
  root.appendChild(el);
  setTimeout(() => el.remove(), 5000);
}

// ---------------------------------------------------------------------------
// Time / text helpers
// ---------------------------------------------------------------------------

function fmtTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d)) return "";
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}
function fmtDate(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (isNaN(d)) return String(iso);
  return d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

function objToKV(obj) {
  return Object.entries(obj || {})
    .map(([k, v]) => `${k}=${v}`)
    .join("\n");
}
function kvToObj(text) {
  const out = {};
  for (const line of String(text || "").split("\n")) {
    const t = line.trim();
    if (!t || t.startsWith("#")) continue;
    const i = t.indexOf("=");
    if (i <= 0) continue;
    const k = t.slice(0, i).trim();
    const v = t.slice(i + 1).trim();
    if (k) out[k] = v;
  }
  return out;
}

// Minimal, XSS-safe markdown renderer: code fences, inline code, bold/italic,
// links, headings, and lists. Everything is escaped before markup is added.
function md(text) {
  if (!text) return "";
  const inline = (s) => {
    s = esc(s);
    s = s.replace(/`([^`]+)`/g, (_m, c) => `<code>${c}</code>`);
    s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
    s = s.replace(/\*([^*]+)\*/g, "<em>$1</em>");
    s = s.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_m, t, u) => {
      const href = String(u).replace(/^javascript:/i, "");
      return `<a href="${escAttr(href)}" target="_blank" rel="noopener noreferrer">${t}</a>`;
    });
    return s;
  };

  const lines = String(text).split("\n");
  let html = "";
  let codeBuf = [];
  let inCode = false;
  let listTag = null;
  const flushList = () => {
    if (listTag) {
      html += `</${listTag}>`;
      listTag = null;
    }
  };
  const openList = (tag) => {
    if (listTag !== tag) {
      flushList();
      html += `<${tag}>`;
      listTag = tag;
    }
  };

  for (const raw of lines) {
    if (raw.trimStart().startsWith("```")) {
      if (inCode) {
        html += `<pre><code>${esc(codeBuf.join("\n"))}</code></pre>`;
        codeBuf = [];
        inCode = false;
      } else {
        flushList();
        inCode = true;
      }
      continue;
    }
    if (inCode) {
      codeBuf.push(raw);
      continue;
    }
    const t = raw.trim();
    if (t === "") {
      flushList();
      continue;
    }
    if (/^#{1,4}\s/.test(t)) {
      flushList();
      html += `<h3>${inline(t.replace(/^#+\s*/, ""))}</h3>`;
      continue;
    }
    if (/^[-*+]\s+/.test(t)) {
      openList("ul");
      html += `<li>${inline(t.replace(/^[-*+]\s+/, ""))}</li>`;
      continue;
    }
    if (/^\d+\.\s+/.test(t)) {
      openList("ol");
      html += `<li>${inline(t.replace(/^\d+\.\s+/, ""))}</li>`;
      continue;
    }
    flushList();
    html += `<p>${inline(t)}</p>`;
  }
  if (inCode) html += `<pre><code>${esc(codeBuf.join("\n"))}</code></pre>`;
  flushList();
  return html;
}

function prettyArgs(args) {
  if (!args) return "";
  try {
    return JSON.stringify(JSON.parse(args), null, 2);
  } catch {
    return args;
  }
}

// unwrapEventContent strips the internal <event ...>...</event> XML envelope
// stored for LLM prompt construction so humans read the clean message body.
function unwrapEventContent(text) {
  const s = String(text ?? "");
  const m = s.match(/^\s*<event\b[^>]*>([\s\S]*?)<\/event>\s*$/);
  if (!m) return s;
  return m[1]
    .replace(/&quot;/g, '"')
    .replace(/&apos;/g, "'")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&");
}

// ---------------------------------------------------------------------------
// Render: header
// ---------------------------------------------------------------------------

function renderHeader() {
  const me = state.me;
  const user = (me && me.user) || "…";
  const initial = ((user && user[0]) || "?").toUpperCase();
  const sseLabel = state.sse === "open" ? "Live" : state.sse === "connecting" ? "Connecting" : "Disconnected";
  const errCount = state.unreadErrors || state.logs.filter((l) => l.level === "error").length;
  const logBadge = errCount > 0 ? `<span class="logs-count">${errCount}</span>` : "";
  $("#header").innerHTML = `
    <a class="logo" href="/">${LOGO_SVG}<span>Ratchet</span></a>
    <div class="badges">
      <span class="badge searxng" title="SearXNG web search backend"><span class="dot"></span>${me && me.searxng_enabled ? "SearXNG" : "No Search"}</span>
      <span class="badge model" title="Default model"><span class="dot"></span>${esc((me && me.default_model) || "…")}</span>
    </div>
    <div class="header-spacer"></div>
    <button class="btn ghost small ${errCount > 0 ? "logs-alert" : ""}" data-action="open-logs" title="System &amp; Error Logs">Logs${logBadge}</button>
    <button class="btn ghost small" data-action="global-skills">Skills &amp; Settings</button>
    <span class="sse-indicator ${state.sse}" title="Server-sent events connection"><span class="lamp"></span>${sseLabel}</span>
    <span class="user-badge"><span class="avatar">${esc(initial)}</span>${esc(user)}</span>
  `;
}

// ---------------------------------------------------------------------------
// Render: sidebar (pods grouped, collapsible)
// ---------------------------------------------------------------------------

function vmPill(vm) {
  const s = (vm && vm.state) || "reaped";
  if (s === "active") return `<span class="pill active">VM: Active · ${vm.user_procs ?? 0} proc</span>`;
  if (s === "booting") return `<span class="pill booting">VM: Booting</span>`;
  if (s === "idle_grace") return `<span class="pill idle">VM: Idle grace</span>`;
  return `<span class="pill reaped">VM: Reaped</span>`;
}

function activityLabel(s) {
  return (
    { thinking: "Thinking", running_tool: "Running tool", paused_hops: "Paused (hop limit)", compacting: "Compacting", sleeping: "Sleeping" }[s] ||
    "Sleeping"
  );
}

function renderBotRow(bot) {
  const st = state.botStates.get(bot.id) || { state: bot.state, current_activity: bot.current_activity };
  const s = st.state || "sleeping";
  const activity = st.current_activity || activityLabel(s);
  const selected = state.selectedBotId === bot.id;
  return `
    <div class="bot-row ${selected ? "selected" : ""}" data-action="select-bot" data-bot-id="${escAttr(bot.id)}">
      <span class="status-dot ${s}" title="${esc(activity)}"></span>
      <span class="bot-name">${esc(bot.display_name || bot.name)}</span>
      <span class="bot-activity">${esc(activity)}</span>
    </div>`;
}

function renderPodSection(pod) {
  const open = !state.closedPods.has(pod.id);
  const vm = pod.vm_status || {};
  const priv = pod.privileged ? `<span class="pill privileged">Privileged</span>` : "";
  const restart = pod.privileged_restart_required ? `<span class="pill restart">Restart required</span>` : "";
  const bots = (pod.bots || []).map(renderBotRow).join("");
  return `
    <div class="pod-section">
      <div class="pod-row ${open ? "open" : ""}" data-action="toggle-pod" data-pod-id="${escAttr(pod.id)}">
        <span class="pod-caret">▶</span>
        <span class="pod-name">${esc(pod.display_name || pod.slug)}<span class="slug">${esc(pod.slug)}</span></span>
        <span class="pod-pills">${vmPill(vm)}${priv}${restart}
          <button class="icon-btn" data-action="pod-settings" data-pod-id="${escAttr(pod.id)}" title="Pod settings">⚙</button>
        </span>
      </div>
      ${open ? `<div class="bot-list">${bots}<button class="new-bot" data-action="new-bot" data-pod-id="${escAttr(pod.id)}">+ New Bot</button></div>` : ""}
    </div>`;
}

function renderSidebar() {
  const pods = state.pods;
  $("#sidebar").innerHTML = `
    <div class="sidebar-head">
      <span class="title">Pods</span>
      <button class="btn ghost small" data-action="new-pod">+ New Pod</button>
    </div>
    ${pods.map(renderPodSection).join("") || `<div class="muted small" style="padding:10px 14px">No Pods yet — create one to begin.</div>`}
  `;
}

// ---------------------------------------------------------------------------
// Render: messages & timeline
// ---------------------------------------------------------------------------

function eventBadge(m, pod) {
  const ev = m.event_type;
  if (ev === "user_message") return { cls: "user-event", badge: `<span class="event-badge you">You</span>` };
  if (ev === "bot_message") {
    const cross = m.sender_pod_slug && m.sender_pod_slug !== (pod && pod.slug);
    return cross
      ? { cls: "event", badge: `<span class="event-badge cross">From privileged pod: ${esc(m.sender || "?")}@${esc(m.sender_pod_slug)}</span>` }
      : { cls: "event", badge: `<span class="event-badge bot">From bot: ${esc(m.sender || "?")}</span>` };
  }
  if (ev === "webhook_event") return { cls: "event", badge: `<span class="event-badge webhook">Webhook: ${esc(m.sender || "inbound")}</span>` };
  if (ev === "process_event") return { cls: "event", badge: `<span class="event-badge proc">Process Exited</span>` };
  if (ev === "timer_event") return { cls: "event", badge: `<span class="event-badge timer">Timer</span>` };
  if (ev === "error_notice") return { cls: "error-event", badge: `<span class="event-badge error">Error</span>` };
  if (ev === "system_notice") return { cls: "event", badge: `<span class="event-badge system">System</span>` };
  return { cls: m.role === "assistant" || m.role === "tool" ? "assistant" : "", badge: "" };
}

function renderMessage(m, pod) {
  const { cls, badge } = eventBadge(m, pod);
  const meta = `<div class="msg-meta">${badge}<span class="mono">#${m.seq}</span><span>${fmtTime(m.created_at)}</span></div>`;

  let body = "";
  if (m.role === "tool") {
    body = `
      <div class="collapse tool" data-action="toggle-tool">
        <div class="collapse-head"><span class="chev">▶</span> Tool result</div>
        <div class="collapse-body">${esc(m.content)}</div>
      </div>`;
  } else if (m.role === "assistant") {
    const thinking = m.reasoning_content
      ? `<div class="collapse thinking" data-action="toggle-tool"><div class="collapse-head"><span class="chev">▶</span> Thinking</div><div class="collapse-body">${esc(m.reasoning_content)}</div></div>`
      : "";
    const tools = (m.tool_calls || [])
      .map(
        (tc) => `
      <div class="collapse tool" data-action="toggle-tool">
        <div class="collapse-head"><span class="chev">▶</span> Tool call · ${esc((tc.function && tc.function.name) || tc.type || "tool")}</div>
        <div class="collapse-body">${esc(prettyArgs(tc.function && tc.function.arguments))}</div>
      </div>`
      )
      .join("");
    body = `${thinking}${tools}<div class="msg-content">${md(m.content)}</div>`;
  } else {
    body = `<div class="msg-content">${md(unwrapEventContent(m.content))}</div>`;
  }

  return `<div class="msg ${cls}" id="msg-${m.seq}">${meta}<div class="msg-body">${body}</div></div>`;
}

function renderCheckpoint(cp) {
  return `
    <div class="checkpoint">
      <button class="btn small ghost" data-action="toggle-checkpoint" data-checkpoint-id="${escAttr(cp.id)}">▸ Compaction checkpoint</button>
    </div>
    <div class="checkpoint-summary" id="cp-${escAttr(cp.id)}" hidden>${md(cp.summary_markdown)}</div>`;
}

function renderStreaming(s) {
  const thinking = s.reasoning
    ? `<div class="collapse thinking open" data-action="toggle-tool"><div class="collapse-head"><span class="chev">▶</span> Thinking</div><div class="collapse-body" id="stream-reasoning">${esc(s.reasoning)}</div></div>`
    : "";
  return `
    <div class="msg assistant" id="msg-stream">
      <div class="msg-meta"><span class="event-badge system">Streaming</span></div>
      <div class="msg-body">${thinking}<div class="msg-content"><span id="stream-content">${esc(s.content)}</span><span class="stream-cursor"></span></div></div>
    </div>`;
}

function buildTimelineItems(thread) {
  const items = [];
  for (const m of thread.messages || []) items.push({ kind: "message", key: m.seq, msg: m });
  for (const c of thread.checkpoints || []) items.push({ kind: "checkpoint", key: c.covered_through_seq + 0.5, cp: c });
  items.sort((a, b) => a.key - b.key);
  return items;
}

function renderTimeline(bot, thread, pod) {
  const items = buildTimelineItems(thread);
  const loadBtn = thread.hasMore
    ? `<button class="btn small load-older" data-action="load-older" data-bot-id="${escAttr(bot.id)}">↑ Load older messages</button>`
    : "";
  const loading = thread.loading
    ? `<div class="muted small" style="text-align:center; padding:8px"><span class="spinner"></span> Loading…</div>`
    : "";
  const body = items.map((it) => (it.kind === "checkpoint" ? renderCheckpoint(it.cp) : renderMessage(it.msg, pod))).join("");
  const stream = state.streaming && state.streaming.botId === bot.id ? renderStreaming(state.streaming) : "";
  return `${loadBtn}${loading}<div class="timeline">${body}${stream}</div>`;
}

// ---------------------------------------------------------------------------
// Render: main thread pane
// ---------------------------------------------------------------------------

function renderThreadHead(bot, s, isActive) {
  return `
    <div class="thread-head">
      <div class="thread-title">
        <span class="name">${esc(bot.display_name || bot.name)}</span>
        <span class="desc">${esc(bot.description || bot.name)}</span>
      </div>
      <div class="thread-actions">
        <span class="badge model"><span class="dot"></span>${esc(bot.model || (state.me && state.me.default_model) || "")}</span>
        ${bot.reasoning_effort ? `<span class="badge">${esc(bot.reasoning_effort)}</span>` : ""}
        <button class="btn small" data-action="schedules" data-bot-id="${escAttr(bot.id)}">Schedules</button>
        <button class="btn small" data-action="compact" data-bot-id="${escAttr(bot.id)}" ${isActive ? "disabled" : ""}>${s === "compacting" ? "Compacting…" : "Compact Now"}</button>
        ${isActive ? `<button class="btn danger small" data-action="stop" data-bot-id="${escAttr(bot.id)}">■ Stop</button>` : ""}
        <button class="icon-btn" data-action="bot-settings" data-bot-id="${escAttr(bot.id)}" title="Bot settings">⚙</button>
      </div>
    </div>`;
}

function pauseBanner() {
  const bot = selectedBot();
  const max = (state.me && state.me.max_bot_hops) || 12;
  return `
    <div class="pause-banner">
      <span style="font-size:16px">⛔</span>
      <span class="text">Hop limit reached (MAX_BOT_HOPS=${esc(max)}) — the autonomous bot-to-bot chain is paused. Resume to continue the chain.</span>
      <button class="btn small primary" data-action="resume-hops" data-bot-id="${escAttr(bot.id)}">Resume Autonomous Chain</button>
    </div>`;
}

function renderComposer(bot) {
  return `
    <div class="composer">
      <div class="composer-inner">
        <textarea id="composer-input" rows="1" placeholder="Message ${esc(bot.display_name || bot.name)}…"></textarea>
        <button class="btn primary" id="send-btn">Send</button>
      </div>
      <div class="hint">Ctrl+Enter or Enter to send · Shift+Enter for a newline</div>
    </div>`;
}

function renderThread(bot, pod, opts = {}) {
  const thread = getThread(bot.id);
  const st = state.botStates.get(bot.id) || { state: bot.state, current_activity: bot.current_activity };
  const s = st.state || "sleeping";
  const isActive = s === "thinking" || s === "running_tool" || s === "compacting";
  const paused = s === "paused_hops" || (thread.pausedEvents && thread.pausedEvents.length > 0);
  const prevScroll = (() => {
    const el = $("#thread-scroll");
    return el ? el.scrollTop : 0;
  })();

  $("#main").innerHTML = `
    <div class="thread">
      ${renderThreadHead(bot, s, isActive)}
      ${paused ? pauseBanner() : ""}
      <div class="thread-scroll" id="thread-scroll">${renderTimeline(bot, thread, pod)}</div>
      ${renderComposer(bot)}
    </div>`;

  const scrollEl = $("#thread-scroll");
  scrollEl.scrollTop = opts.scroll === "bottom" ? scrollEl.scrollHeight : prevScroll;

  const ta = $("#composer-input");
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      submitComposer();
    }
  });
  ta.addEventListener("input", () => autosize(ta));
  $("#send-btn").addEventListener("click", submitComposer);
  autosize(ta);
}

function emptyState() {
  return `<div class="empty"><div class="big">⚙</div><div>Select a bot, or create a Pod and a bot to get started.</div></div>`;
}

function renderMain() {
  const bot = selectedBot();
  const pod = selectedPod();
  if (!bot || !pod) {
    $("#main").innerHTML = emptyState();
    return;
  }
  renderThread(bot, pod);
}

function renderAll() {
  renderHeader();
  renderSidebar();
  renderMain();
}

function autosize(ta) {
  ta.style.height = "auto";
  ta.style.height = Math.min(ta.scrollHeight, 200) + "px";
}
function scrollThreadToBottom() {
  const el = $("#thread-scroll");
  if (el) el.scrollTop = el.scrollHeight;
}

// ---------------------------------------------------------------------------
// Modals
// ---------------------------------------------------------------------------

function openModal(title, bodyHTML, opts = {}) {
  const root = $("#modal-root");
  root.innerHTML = `
    <div class="modal-backdrop">
      <div class="modal ${opts.wide ? "wide" : ""}" role="dialog" aria-modal="true">
        <div class="modal-head"><h2>${esc(title)}</h2><button class="icon-btn" data-action="close-modal" aria-label="Close">×</button></div>
        <div class="modal-body">${bodyHTML}</div>
      </div>
    </div>`;
  const backdrop = root.querySelector(".modal-backdrop");
  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) closeModal();
  });
  if (opts.onMount) opts.onMount(root, root.querySelector(".modal"));
}

function closeModal() {
  $("#modal-root").innerHTML = "";
}

function field(label, inputHTML, hint) {
  return `<div class="field"><label>${esc(label)}</label>${inputHTML}${hint ? `<div class="hint">${hint}</div>` : ""}</div>`;
}

function tabBar(name, tabs, active) {
  return `<div class="tabs">${tabs
    .map(([id, label]) => `<button type="button" class="tab ${id === active ? "active" : ""}" data-action="${name}" data-tab="${id}">${esc(label)}</button>`)
    .join("")}</div>`;
}

function switchTab(el) {
  const tab = el.dataset.tab;
  const modal = el.closest(".modal");
  $$(".tab", modal).forEach((t) => t.classList.toggle("active", t.dataset.tab === tab));
  $$("[data-pane]", modal).forEach((p) => (p.hidden = p.dataset.pane !== tab));
}

// --- Pod modal -------------------------------------------------------------

function openPodModal(existing) {
  const p = existing || {};
  const isNew = !existing;
  const tabs = isNew ? "" : tabBar("pod-tab", [["general", "General"], ["vm", "Live VM"], ["webhooks", "Webhooks"], ["skills", "Skills"]], "general");

  const general = `
    <form data-form="pod" data-pod-id="${escAttr(p.id || "")}">
      <div class="field-row">
        ${field("Display name", `<input type="text" name="display_name" value="${escAttr(p.display_name || "")}" placeholder="My Pod">`)}
        ${field("Slug", `<input type="text" name="slug" value="${escAttr(p.slug || "")}" ${isNew ? "" : "disabled"} placeholder="infra">`)}
      </div>
      ${field("Sandbox image", `<input type="text" name="sandbox_image" value="${escAttr(p.sandbox_image || "")}" placeholder="ratchet-sandbox:latest">`)}
      ${field("Idle reap (seconds)", `<input type="number" name="idle_reap_seconds" min="10" value="${num(p.idle_reap_seconds, 120)}">`)}
      ${field("Environment variables", `<textarea name="env" rows="4" placeholder="KEY=VALUE">${esc(objToKV(p.env || {}))}</textarea>`, "One KEY=VALUE per line")}
      <label class="toggle" style="margin-bottom:8px">
        <input type="checkbox" name="privileged" ${p.privileged ? "checked" : ""}>
        <span class="track"></span>
        <span class="label">Privileged Pod</span>
      </label>
      <div class="small muted" style="margin:2px 0 14px 2px">
        ${
          isNew
            ? "Privilege is latched at daemon startup; changes require a Control Plane restart."
            : p.privileged !== p.privileged_active
              ? '<b style="color:var(--amber)">Restart required</b> — the change takes effect after a Control Plane restart.'
              : "Changes require a Control Plane restart to take effect."
        }
      </div>
      <label class="toggle" style="margin-bottom:8px">
        <input type="checkbox" name="allow_privileged" ${p.allow_privileged_messages ? "checked" : ""}>
        <span class="track"></span>
        <span class="label">Allow messages from privileged pods</span>
      </label>
      ${field(
        "Allowed privileged pod slugs",
        `<input type="text" name="allowed_privileged_pods" value="${escAttr((p.allowed_privileged_pods || []).join(", "))}" placeholder="leave empty to allow any active privileged pod">`,
        "Comma-separated; empty means any active privileged pod"
      )}
      <div style="display:flex; gap:8px; justify-content:flex-end; margin-top:10px">
        ${!isNew ? `<button type="button" class="btn danger" data-action="delete-pod" data-pod-id="${escAttr(p.id)}">Delete Pod</button>` : ""}
        <button type="submit" class="btn primary">${isNew ? "Create Pod" : "Save Changes"}</button>
      </div>
    </form>`;

  const body = `
    ${tabs}
    <div data-pane="general">${general}</div>
    ${
      isNew
        ? ""
        : `
      <div data-pane="vm" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>
      <div data-pane="webhooks" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>
      <div data-pane="skills" hidden><div class="muted small"><span class="spinner"></span> Loading…</div></div>`
    }`;

  openModal(isNew ? "New Pod" : `Pod · ${esc(p.display_name || p.slug)}`, body, {
    onMount: (root) => {
      if (!isNew) {
        loadPodVMPane(p.id, root);
        loadPodWebhooksPane(p.id, root);
        loadPodSkillsPane(p.id, root);
      }
    },
  });
}

async function loadPodVMPane(podId, root) {
  const pane = root.querySelector('[data-pane="vm"]');
  try {
    const vm = await api(`/api/pods/${podId}/vm`);
    pane.innerHTML = `
      <div class="field-row" style="margin-bottom:12px">
        <div><div class="muted small">State</div><div><span class="pill ${esc(vm.state)}">${esc(vm.state)}</span></div></div>
        <div><div class="muted small">User processes</div><div>${vm.user_procs ?? 0}</div></div>
        <div><div class="muted small">Container</div><div class="mono small">${esc(vm.container_name || "—")}</div></div>
      </div>
      ${renderProcessTable(vm.processes)}
      <button type="button" class="btn danger" data-action="reset-vm" data-pod-id="${escAttr(podId)}">Reset Pod VM</button>`;
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

function renderProcessTable(procs) {
  if (!procs || !procs.length) return `<div class="muted small" style="margin-bottom:12px">No processes running.</div>`;
  return `
    <table class="proc-table"><thead><tr><th>PID</th><th>Command</th><th>Cwd</th><th>Status</th></tr></thead><tbody>
      ${procs
        .map(
          (p) => `<tr><td>${p.pid ?? "—"}</td><td class="cmd">${esc(p.command)}</td><td>${esc(p.cwd || "")}</td>
          <td>${p.running ? '<span style="color:var(--green)">running</span>' : `<span style="color:var(--text-dim)">exit ${p.exit_code ?? ""}</span>`}</td></tr>`
        )
        .join("")}
    </tbody></table>`;
}

function botOptions(podId) {
  const pod = state.pods.find((p) => p.id === podId);
  return (pod ? pod.bots || [] : [])
    .map((b) => `<option value="${escAttr(b.id)}">${esc(b.display_name || b.name)}</option>`)
    .join("");
}
function botNameById(id) {
  const b = findBot(id);
  return b ? b.display_name || b.name : "?";
}
function webhookURL(slug) {
  return `${location.origin}/api/webhooks/${slug}`;
}

async function loadPodWebhooksPane(podId, root) {
  const pane = root.querySelector('[data-pane="webhooks"]');
  try {
    const whs = await api(`/api/pods/${podId}/webhooks`);
    pane.innerHTML = `
      <form data-form="webhook" data-pod-id="${escAttr(podId)}" style="margin-bottom:16px">
        <div class="field-row">
          ${field("Target bot", `<select name="target_bot_id">${botOptions(podId)}</select>`)}
          ${field("Secret mode", `<select name="secret_mode"><option value="bearer">Bearer token</option><option value="hmac_sha256">HMAC-SHA256</option></select>`)}
        </div>
        <div class="field-row">
          ${field("Slug", `<input type="text" name="slug" placeholder="github">`)}
          ${field("Secret value", `<input type="text" name="secret_value" placeholder="auto-generated if empty">`)}
        </div>
        ${field("Prompt template", `<textarea name="prompt_template" rows="2" placeholder="Webhook payload:\n{{body}}"></textarea>`)}
        <button type="submit" class="btn primary small">Create webhook</button>
      </form>
      <div class="list">
        ${(whs || [])
          .map(
            (wh) => `
          <div class="list-item">
            <div class="grow">
              <div class="title">${esc(wh.slug)}</div>
              <div class="sub">→ ${esc(botNameById(wh.target_bot_id))} · ${esc(wh.secret_mode)} · ${wh.enabled ? "enabled" : "disabled"}</div>
              <div class="sub mono">${esc(webhookURL(wh.slug))}</div>
            </div>
            <button class="btn small ghost" data-action="copy-webhook" data-url="${escAttr(webhookURL(wh.slug))}">Copy URL</button>
            <button class="btn small danger" data-action="delete-webhook" data-webhook-id="${escAttr(wh.id)}">Delete</button>
          </div>`
          )
          .join("") || `<div class="muted small">No webhooks yet.</div>`}
      </div>`;
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

function renderSkillChecks(skills) {
  if (!skills || !skills.length) return `<div class="muted small">No skills installed.</div>`;
  return skills
    .map(
      (s) => `
    <label class="check-row">
      <input type="checkbox" name="skill" value="${escAttr(s.name)}" ${s.enabled ? "checked" : ""}>
      <span class="name">${esc(s.name)}</span>
      <span class="desc">${esc(s.scope)}${s.description ? " · " + esc(s.description) : ""}</span>
    </label>`
    )
    .join("");
}

function renderSkillSources(sources) {
  if (!sources || !sources.length) return `<div class="muted small">No skill repositories installed.</div>`;
  return sources
    .map(
      (s) => `
    <div class="list-item">
      <div class="grow">
        <div class="title">${esc(s.name)}</div>
        <div class="sub mono">${esc(s.repo_url)}${s.ref ? " @" + esc(s.ref) : ""}</div>
      </div>
      <button class="btn small ghost" data-action="update-source" data-source-id="${escAttr(s.id)}">Pull</button>
      <button class="btn small danger" data-action="delete-source" data-source-id="${escAttr(s.id)}">Remove</button>
    </div>`
    )
    .join("");
}

async function loadPodSkillsPane(podId, root) {
  const pane = root.querySelector('[data-pane="skills"]');
  try {
    const res = await api(`/api/skills?pod_id=${encodeURIComponent(podId)}`);
    pane.innerHTML = `
      <div class="muted small" style="margin-bottom:10px">Uncheck a skill to disable it for this Pod (adds it to the Pod's disabled_skills).</div>
      <div id="pod-skill-list">${renderSkillChecks(res.skills || [])}</div>
      <form data-form="install-skill" data-scope="pod" data-pod-id="${escAttr(podId)}" style="margin-top:16px; padding-top:14px; border-top:1px solid var(--border)">
        <div class="field-row">
          ${field("Git repo URL", `<input type="text" name="repo_url" placeholder="https://github.com/org/agent-skills">`)}
          ${field("Ref (optional)", `<input type="text" name="ref" placeholder="main">`)}
        </div>
        <button type="submit" class="btn primary small">Install skill repo into Pod</button>
      </form>
      <div class="list" style="margin-top:14px">${renderSkillSources((res.sources || []).filter((s) => s.scope === "pod"))}</div>`;
    $$('input[name="skill"]', pane).forEach((cb) =>
      cb.addEventListener("change", () => togglePodSkill(podId, cb))
    );
  } catch (e) {
    pane.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
  }
}

async function togglePodSkill(podId, cb) {
  const pod = state.pods.find((p) => p.id === podId);
  if (!pod) return;
  const name = cb.value;
  const disabled = new Set(pod.disabled_skills || []);
  if (cb.checked) disabled.delete(name);
  else disabled.add(name);
  try {
    await api(`/api/pods/${podId}`, { method: "PUT", body: { disabled_skills: [...disabled] } });
    pod.disabled_skills = [...disabled];
    toast(cb.checked ? `Enabled ${name}` : `Disabled ${name}`, "ok");
  } catch (e) {
    toast(e.message, "error");
    cb.checked = !cb.checked; // revert
  }
}

// --- Bot modal -------------------------------------------------------------

function openBotModal(existing, podId) {
  const b = existing || {};
  const isNew = !existing;
  const body = `
    <form data-form="bot" data-bot-id="${escAttr(b.id || "")}" data-pod-id="${escAttr(podId || "")}">
      <div class="field-row">
        ${field("Name (slug)", `<input type="text" name="name" value="${escAttr(b.name || "")}" ${isNew ? "" : "disabled"} placeholder="coder">`)}
        ${field("Display name", `<input type="text" name="display_name" value="${escAttr(b.display_name || "")}" placeholder="Coder">`)}
      </div>
      ${field("Description (Pod Roster)", `<input type="text" name="description" value="${escAttr(b.description || "")}" placeholder="Writes and edits code in /workspace/projects">`)}
      ${field("System prompt", `<textarea name="system_prompt" rows="5">${esc(b.system_prompt || "")}</textarea>`)}
      <div class="field-row">
        ${field("Model", `<input type="text" name="model" value="${escAttr(b.model || "")}" placeholder="${escAttr((state.me && state.me.default_model) || "Qwen4-35B-A3B")}">`)}
        ${field(
          "Reasoning effort",
          `<select name="reasoning_effort">
            <option value="" ${!b.reasoning_effort ? "selected" : ""}>default (provider)</option>
            <option value="low" ${b.reasoning_effort === "low" ? "selected" : ""}>low</option>
            <option value="medium" ${b.reasoning_effort === "medium" ? "selected" : ""}>medium</option>
            <option value="high" ${b.reasoning_effort === "high" ? "selected" : ""}>high</option>
          </select>`
        )}
      </div>
      <div class="field-row triple">
        ${field("Temperature", `<input type="number" name="temperature" step="0.1" value="${num(b.temperature, 0.7)}">`)}
        ${field("Context window", `<input type="number" name="context_window" value="${num(b.context_window, 32768)}">`)}
        ${field("Default cwd", `<input type="text" name="default_cwd" value="${escAttr(b.default_cwd || "")}" placeholder="/workspace/projects">`)}
      </div>
      ${field("Environment variables", `<textarea name="env" rows="3" placeholder="KEY=VALUE">${esc(objToKV(b.env || {}))}</textarea>`, "One KEY=VALUE per line")}
      <div data-skill-section>
        <div class="muted small" style="margin:4px 0 10px">Disabled skills (uncheck to disable a global/pod skill for this bot):</div>
        <div id="bot-skill-list"><div class="muted small">Loading skills…</div></div>
      </div>
      <div style="display:flex; gap:8px; justify-content:flex-end; margin-top:14px">
        ${!isNew ? `<button type="button" class="btn danger" data-action="delete-bot" data-bot-id="${escAttr(b.id)}">Delete Bot</button>` : ""}
        <button type="submit" class="btn primary">${isNew ? "Create Bot" : "Save Changes"}</button>
      </div>
    </form>`;

  openModal(isNew ? "New Bot" : `Bot · ${esc(b.display_name || b.name)}`, body, {
    onMount: async (root) => {
      const listEl = root.querySelector("#bot-skill-list");
      try {
        const params = new URLSearchParams({ pod_id: podId });
        if (existing) params.set("bot_id", existing.id);
        const res = await api(`/api/skills?${params}`);
        listEl.innerHTML = renderSkillChecks(res.skills || []);
        listEl.closest("[data-skill-section]").dataset.loaded = "1";
      } catch (e) {
        listEl.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

// --- Global skills modal ----------------------------------------------------

function openGlobalSkills() {
  const body = `
    <div class="muted small" style="margin-bottom:12px">Global skills live on the Control Plane under /data/skills and are bind-mounted read-only into every Pod sandbox.</div>
    <div id="global-skill-list"><div class="muted small"><span class="spinner"></span> Loading…</div></div>
    <form data-form="install-skill" data-scope="global" style="margin-top:16px; padding-top:14px; border-top:1px solid var(--border)">
      <div class="field-row">
        ${field("Git repo URL", `<input type="text" name="repo_url" placeholder="https://github.com/EnigmaCurry/agent-skills">`)}
        ${field("Ref (optional)", `<input type="text" name="ref" placeholder="main">`)}
      </div>
      <button type="submit" class="btn primary small">Install global skill repo</button>
    </form>
    <div id="global-source-list" style="margin-top:14px"></div>`;

  openModal("Global Skills & Settings", body, {
    onMount: async (root) => {
      try {
        const res = await api("/api/skills");
        const skills = (res.skills || []).filter((s) => s.scope !== "bot");
        root.querySelector("#global-skill-list").innerHTML =
          `<div class="list">${skills
            .map(
              (s) => `<div class="list-item"><div class="grow"><div class="title">${esc(s.name)}</div><div class="sub">${esc(s.description || "")}</div></div><span class="badge">${esc(s.scope)}</span></div>`
            )
            .join("") || `<div class="muted small">No skills installed.</div>`}</div>`;
        root.querySelector("#global-source-list").innerHTML = `<div class="list">${renderSkillSources(
          (res.sources || []).filter((s) => s.scope === "global")
        )}</div>`;
      } catch (e) {
        root.querySelector("#global-skill-list").innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

// --- Schedules modal --------------------------------------------------------

async function openSchedules(botId) {
  openModal("Schedules", `<div class="muted small"><span class="spinner"></span> Loading…</div>`, {
    onMount: async (root) => {
      const body = root.querySelector(".modal-body");
      try {
        const scheds = await api(`/api/bots/${botId}/schedules`);
        body.innerHTML = `<div class="list">${(scheds || [])
          .map(
            (s) => `
          <div class="list-item">
            <div class="grow">
              <div class="title">${esc(s.kind)} · <span class="mono">${esc(s.spec)}</span></div>
              <div class="sub">${esc(s.prompt || "")}</div>
              <div class="sub">next run: ${fmtDate(s.next_run_at)}${s.enabled ? "" : " (disabled)"}</div>
            </div>
            <button class="btn small danger" data-action="delete-schedule" data-bot-id="${escAttr(botId)}" data-schedule-id="${escAttr(s.id)}">Delete</button>
          </div>`
          )
          .join("") || `<div class="muted small">No schedules.</div>`}</div>`;
      } catch (e) {
        body.innerHTML = `<div class="muted small">${esc(e.message)}</div>`;
      }
    },
  });
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

async function refreshPods() {
  try {
    const data = await api("/api/pods");
    state.pods = Array.isArray(data) ? data : data && data.pods ? data.pods : [];
    for (const p of state.pods) {
      for (const b of p.bots || []) {
        state.botStates.set(b.id, { state: b.state, current_activity: b.current_activity });
      }
    }
  } catch (e) {
    toast(e.message, "error");
    return;
  }
  if (!state.selectedBotId || !selectedBot()) {
    const first = state.pods.flatMap((p) => p.bots || [])[0];
    state.selectedBotId = first ? first.id : null;
  }
  renderSidebar();
  renderMain();
  if (state.selectedBotId) loadThread(state.selectedBotId);
}

async function loadThread(botId, opts = {}) {
  const thread = getThread(botId);
  if (thread.loading) return;
  thread.loading = true;
  if (state.selectedBotId === botId) renderThread(selectedBot(), selectedPod(), { scroll: opts.older ? "keep" : "bottom" });
  try {
    const beforeSeq = opts.older ? thread.beforeSeq : 0;
    const res = await api(`/api/bots/${botId}/messages?before_seq=${encodeURIComponent(beforeSeq)}&limit=100`);
    const msgs = res.messages || [];
    const cps = res.checkpoints || [];
    thread.pausedEvents = res.paused_events || [];
    if (opts.older) {
      thread.messages = [...msgs, ...thread.messages];
    } else {
      thread.messages = msgs;
      thread.checkpoints = [];
    }
    for (const c of cps) if (!thread.checkpoints.some((x) => x.id === c.id)) thread.checkpoints.push(c);
    thread.checkpoints.sort((a, b) => a.covered_through_seq - b.covered_through_seq);
    thread.hasMore = msgs.length >= 100;
    if (thread.messages.length) thread.beforeSeq = thread.messages[0].seq;
    thread.loaded = true;
  } catch (e) {
    toast(e.message, "error");
  } finally {
    thread.loading = false;
  }
  if (state.selectedBotId === botId) renderThread(selectedBot(), selectedPod(), { scroll: opts.older ? "keep" : "bottom" });
}

function selectBot(botId) {
  if (state.selectedBotId === botId) return;
  state.selectedBotId = botId;
  state.streaming = null;
  renderSidebar();
  renderMain();
  const thread = getThread(botId);
  if (!thread.loaded) loadThread(botId, { scroll: "bottom" });
}

async function submitComposer() {
  const bot = selectedBot();
  if (!bot) return;
  const ta = $("#composer-input");
  const content = (ta.value || "").trim();
  if (!content) return;
  ta.value = "";
  autosize(ta);
  try {
    await api(`/api/bots/${bot.id}/messages`, { method: "POST", body: { content } });
  } catch (e) {
    toast(e.message, "error");
  }
}

async function stopBot(botId) {
  try {
    await api(`/api/bots/${botId}/stop`, { method: "POST" });
    toast("Stop requested", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function resumeHops(botId) {
  try {
    await api(`/api/bots/${botId}/resume-hops`, { method: "POST" });
    toast("Resumed autonomous chain", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function compactBot(botId) {
  toast("Compacting conversation…");
  try {
    const cp = await api(`/api/bots/${botId}/compact`, { method: "POST" });
    if (cp && cp.id) {
      toast(`Compacted through #${cp.covered_through_seq}`, "ok");
    } else {
      toast("Nothing new to compact");
    }
  } catch (e) {
    toast(e.message, "error");
  }
}
async function resetVM(podId) {
  try {
    await api(`/api/pods/${podId}/vm/reset`, { method: "POST" });
    toast("Pod VM reset", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteWebhook(id) {
  if (!confirm("Delete this webhook?")) return;
  try {
    await api(`/api/webhooks/${id}`, { method: "DELETE" });
    toast("Webhook deleted", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteSchedule(id, botId) {
  if (!confirm("Delete this schedule?")) return;
  try {
    await api(`/api/bots/${botId}/schedules/${id}`, { method: "DELETE" });
    toast("Schedule deleted", "ok");
    openSchedules(botId);
  } catch (e) {
    toast(e.message, "error");
  }
}
async function updateSource(id) {
  try {
    await api(`/api/skills/sources/${id}/update`, { method: "POST" });
    toast("Skill source updated (pulled)", "ok");
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteSource(id) {
  if (!confirm("Remove this skill source?")) return;
  try {
    await api(`/api/skills/sources/${id}`, { method: "DELETE" });
    toast("Skill source removed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deletePod(id) {
  if (!confirm("Delete this Pod and its bots? (The workspace volume is preserved unless removed separately.)")) return;
  try {
    await api(`/api/pods/${id}`, { method: "DELETE" });
    toast("Pod deleted", "ok");
    closeModal();
    await refreshPods();
  } catch (e) {
    toast(e.message, "error");
  }
}
async function deleteBot(id) {
  if (!confirm("Delete this bot and its thread?")) return;
  try {
    await api(`/api/bots/${id}`, { method: "DELETE" });
    toast("Bot deleted", "ok");
    closeModal();
    if (state.selectedBotId === id) state.selectedBotId = null;
    await refreshPods();
  } catch (e) {
    toast(e.message, "error");
  }
}

// --- Form submission --------------------------------------------------------

function collectPod(form) {
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  return {
    display_name: get("display_name"),
    slug: get("slug"),
    sandbox_image: get("sandbox_image"),
    env: kvToObj(get("env")),
    idle_reap_seconds: parseInt(get("idle_reap_seconds") || "120", 10) || 120,
    privileged: form.querySelector('[name="privileged"]').checked,
    allow_privileged_messages: form.querySelector('[name="allow_privileged"]').checked,
    allowed_privileged_pods: get("allowed_privileged_pods")
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean),
  };
}

function collectBot(form) {
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  return {
    name: get("name"),
    display_name: get("display_name"),
    description: get("description"),
    system_prompt: get("system_prompt"),
    model: get("model"),
    reasoning_effort: get("reasoning_effort"),
    temperature: parseFloat(get("temperature")),
    context_window: parseInt(get("context_window") || "32768", 10) || 32768,
    default_cwd: get("default_cwd"),
    env: kvToObj(get("env")),
  };
}

async function savePod(form) {
  const podId = form.dataset.podId || "";
  const body = collectPod(form);
  try {
    if (podId) {
      const existing = state.pods.find((p) => p.id === podId);
      delete body.slug; // slug is immutable
      if (existing) body.disabled_skills = existing.disabled_skills || [];
      await api(`/api/pods/${podId}`, { method: "PUT", body });
      toast("Pod updated", "ok");
    } else {
      if (!body.slug) {
        toast("Slug is required", "error");
        return;
      }
      await api("/api/pods", { method: "POST", body });
      toast("Pod created", "ok");
    }
    closeModal();
    await refreshPods();
  } catch (e) {
    toast(e.message, "error");
  }
}

async function saveBot(form) {
  const podId = form.dataset.podId;
  const botId = form.dataset.botId || "";
  const body = collectBot(form);
  const skillSection = form.querySelector("[data-skill-section]");
  if (skillSection && skillSection.dataset.loaded === "1") {
    const disabled = [];
    $$('input[name="skill"]', form).forEach((cb) => {
      if (!cb.checked) disabled.push(cb.value);
    });
    body.disabled_skills = disabled;
  } else if (botId) {
    const ex = findBot(botId);
    body.disabled_skills = ex ? ex.disabled_skills || [] : [];
  }
  try {
    if (botId) {
      delete body.name; // name is immutable after creation
      await api(`/api/bots/${botId}`, { method: "PUT", body });
      toast("Bot updated", "ok");
    } else {
      if (!body.name) {
        toast("Name is required", "error");
        return;
      }
      await api(`/api/pods/${podId}/bots`, { method: "POST", body });
      toast("Bot created", "ok");
    }
    closeModal();
    await refreshPods();
  } catch (e) {
    toast(e.message, "error");
  }
}

async function createWebhook(form) {
  const podId = form.dataset.podId;
  const fd = new FormData(form);
  const get = (k) => String(fd.get(k) || "").trim();
  const body = {
    slug: get("slug"),
    target_bot_id: get("target_bot_id"),
    secret_mode: get("secret_mode") || "bearer",
    secret_value: get("secret_value"),
    prompt_template: get("prompt_template"),
    enabled: true,
  };
  if (!body.slug || !body.target_bot_id) {
    toast("Slug and target bot are required", "error");
    return;
  }
  try {
    const wh = await api(`/api/pods/${podId}/webhooks`, { method: "POST", body });
    toast(`Webhook created: ${webhookURL(wh.slug)}`, "ok");
    loadPodWebhooksPane(podId, $("#modal-root"));
  } catch (e) {
    toast(e.message, "error");
  }
}

async function installSkill(form) {
  const scope = form.dataset.scope;
  const podId = form.dataset.podId || "";
  const fd = new FormData(form);
  const repoURL = String(fd.get("repo_url") || "").trim();
  const ref = String(fd.get("ref") || "").trim();
  if (!repoURL) {
    toast("Repo URL is required", "error");
    return;
  }
  const body = { scope, repo_url: repoURL };
  if (ref) body.ref = ref;
  if (scope === "pod" && podId) body.pod_id = podId;
  try {
    await api("/api/skills/install", { method: "POST", body });
    toast("Skill repository installed", "ok");
    closeModal();
  } catch (e) {
    toast(e.message, "error");
  }
}

async function handleFormSubmit(form) {
  const kind = form.dataset.form;
  if (kind === "pod") return savePod(form);
  if (kind === "bot") return saveBot(form);
  if (kind === "webhook") return createWebhook(form);
  if (kind === "install-skill") return installSkill(form);
}

// ---------------------------------------------------------------------------
// SSE live stream
// ---------------------------------------------------------------------------

function connectSSE() {
  const es = new EventSource("/api/events");
  state.sse = "connecting";
  renderHeader();
  es.onopen = () => {
    const wasClosed = state.sse === "closed";
    state.sse = "open";
    renderHeader();
    if (wasClosed) {
      refreshPods();
      refreshLogs();
    }
  };
  es.onerror = () => {
    if (state.sse !== "closed") {
      state.sse = "closed";
      renderHeader();
    }
  };
  const onData = (data) => handleSSEEvent(data);
  es.onmessage = (e) => onData(e.data);
  for (const name of ["message_created", "token_delta", "reasoning_delta", "bot_state", "pod_vm_status", "checkpoint_created", "log_entry"]) {
    es.addEventListener(name, (e) => onData(e.data));
  }
}

function handleSSEEvent(data) {
  let ev;
  try {
    ev = JSON.parse(data);
  } catch {
    return;
  }
  switch (ev && ev.type) {
    case "message_created":
      handleMessageCreated(ev);
      break;
    case "token_delta":
      handleTokenDelta(ev);
      break;
    case "reasoning_delta":
      handleReasoningDelta(ev);
      break;
    case "bot_state":
      handleBotState(ev);
      break;
    case "pod_vm_status":
      handlePodVMStatus(ev);
      break;
    case "checkpoint_created":
      handleCheckpointCreated(ev);
      break;
    case "log_entry":
      handleLogEntry(ev);
      break;
  }
}

function handleMessageCreated(ev) {
  const botId = ev.bot_id;
  const msg = ev.payload;
  if (!botId || !msg) return;
  const thread = getThread(botId);
  if (!thread.messages.some((m) => m.seq === msg.seq)) thread.messages.push(msg);
  thread.messages.sort((a, b) => a.seq - b.seq);
  if (
    state.streaming &&
    state.streaming.botId === botId &&
    (msg.role === "assistant" || msg.event_type === "assistant_reply" || msg.event_type === "error_notice")
  ) {
    state.streaming = null;
  }
  if (state.selectedBotId === botId) renderThread(selectedBot(), selectedPod(), { scroll: "bottom" });
}

function ensureStreaming(botId) {
  if (!state.streaming || state.streaming.botId !== botId) {
    state.streaming = { botId, content: "", reasoning: "" };
    renderThread(selectedBot(), selectedPod(), { scroll: "bottom" });
  }
}

function handleTokenDelta(ev) {
  const botId = ev.bot_id;
  if (botId !== state.selectedBotId) return;
  const p = ev.payload || {};
  const delta = p.content_delta ?? p.content ?? p.delta ?? "";
  if (!delta) return;
  ensureStreaming(botId);
  state.streaming.content += delta;
  const el = $("#stream-content");
  if (el) {
    el.textContent = state.streaming.content;
    scrollThreadToBottom();
  }
}

function handleReasoningDelta(ev) {
  const botId = ev.bot_id;
  if (botId !== state.selectedBotId) return;
  const p = ev.payload || {};
  const delta = p.reasoning_delta ?? p.reasoning ?? p.delta ?? "";
  if (!delta) return;
  ensureStreaming(botId);
  const first = state.streaming.reasoning === "";
  state.streaming.reasoning += delta;
  if (first) {
    renderThread(selectedBot(), selectedPod(), { scroll: "bottom" });
  } else {
    const el = $("#stream-reasoning");
    if (el) el.textContent = state.streaming.reasoning;
  }
}

function handleBotState(ev) {
  const botId = ev.bot_id;
  const p = ev.payload || {};
  state.botStates.set(botId, { state: p.state, current_activity: p.current_activity });
  renderSidebar();
  if (state.selectedBotId === botId && !(state.streaming && state.streaming.botId === botId)) {
    renderThread(selectedBot(), selectedPod());
  }
}

function handlePodVMStatus(ev) {
  const podId = ev.pod_id || (ev.payload && ev.payload.pod_id);
  const p = ev.payload || {};
  if (!podId) return;
  const pod = state.pods.find((x) => x.id === podId);
  if (pod) {
    pod.vm_status = p;
    renderSidebar();
  }
}

function handleCheckpointCreated(ev) {
  const botId = ev.bot_id;
  const cp = ev.payload;
  if (!botId || !cp) return;
  const thread = getThread(botId);
  if (!thread.checkpoints.some((c) => c.id === cp.id)) thread.checkpoints.push(cp);
  if (state.selectedBotId === botId) renderThread(selectedBot(), selectedPod(), { scroll: "bottom" });
}

function handleLogEntry(ev) {
  const entry = ev.payload;
  if (!entry) return;
  if (!state.logs.some((l) => l.id === entry.id)) {
    state.logs.unshift(entry);
    if (state.logs.length > 200) state.logs.length = 200;
  }
  if (entry.level === "error" || entry.level === "warn") {
    state.unreadErrors += 1;
    toast(`${entry.source || "error"}: ${entry.message}`, "error");
  }
  renderHeader();
  const listEl = $("#logs-modal-list");
  if (listEl) listEl.innerHTML = renderLogItems();
}

async function refreshLogs() {
  try {
    const list = await api("/api/logs");
    if (Array.isArray(list)) {
      state.logs = list;
      renderHeader();
    }
  } catch {
    /* ignore */
  }
}

function renderLogItems() {
  if (!state.logs.length) {
    return `<div class="muted small" style="padding:16px 4px; text-align:center">No errors or warnings recorded.</div>`;
  }
  return `<div class="list">${state.logs
    .map((l) => {
      const scope = [l.pod_slug, l.bot_name].filter(Boolean).join("/");
      const lvlCls = l.level === "error" ? "error" : l.level === "warn" ? "proc" : "system";
      return `
        <div class="log-item ${escAttr(l.level || "error")}">
          <div class="log-head">
            <span class="event-badge ${lvlCls}">${esc((l.level || "error").toUpperCase())}</span>
            <span class="mono small">${esc(l.source || "system")}</span>
            ${scope ? `<span class="badge">${esc(scope)}</span>` : ""}
            <span class="muted small" style="margin-left:auto">${esc(fmtDate(l.time))}</span>
          </div>
          <div class="log-msg">${esc(l.message || "")}</div>
          ${l.details ? `<pre class="log-details">${esc(l.details)}</pre>` : ""}
        </div>`;
    })
    .join("")}</div>`;
}

async function openLogsModal() {
  state.unreadErrors = 0;
  renderHeader();
  await refreshLogs();
  const body = `
    <div style="display:flex; align-items:center; justify-content:space-between; margin-bottom:12px">
      <div class="muted small">Recent Control Plane, LLM, Sandbox, and Tool diagnostics (live via SSE).</div>
      <div style="display:flex; gap:8px">
        <button type="button" class="btn small" data-action="refresh-logs">Refresh</button>
        <button type="button" class="btn small danger" data-action="clear-logs">Clear Logs</button>
      </div>
    </div>
    <div id="logs-modal-list">${renderLogItems()}</div>`;
  openModal("System & Error Logs", body, { wide: true });
}

async function clearLogs() {
  try {
    await api("/api/logs", { method: "DELETE" });
    state.logs = [];
    state.unreadErrors = 0;
    renderHeader();
    const listEl = $("#logs-modal-list");
    if (listEl) listEl.innerHTML = renderLogItems();
    toast("Logs cleared", "ok");
  } catch (err) {
    toast(err.message, "error");
  }
}

// ---------------------------------------------------------------------------
// Event delegation
// ---------------------------------------------------------------------------

document.addEventListener("click", (e) => {
  const el = e.target.closest("[data-action]");
  if (!el) return;
  const action = el.dataset.action;
  switch (action) {
    case "close-modal":
      closeModal();
      break;
    case "open-logs":
      openLogsModal();
      break;
    case "refresh-logs":
      refreshLogs().then(() => {
        const listEl = $("#logs-modal-list");
        if (listEl) listEl.innerHTML = renderLogItems();
      });
      break;
    case "clear-logs":
      clearLogs();
      break;
    case "global-skills":
      openGlobalSkills();
      break;
    case "new-pod":
      openPodModal(null);
      break;
    case "toggle-pod":
      togglePod(el.dataset.podId);
      break;
    case "pod-settings": {
      const p = state.pods.find((x) => x.id === el.dataset.podId);
      if (p) openPodModal(p);
      break;
    }
    case "select-bot":
      selectBot(el.dataset.botId);
      break;
    case "new-bot":
      openBotModal(null, el.dataset.podId);
      break;
    case "bot-settings": {
      const b = findBot(el.dataset.botId);
      if (b) openBotModal(b, b.pod_id);
      break;
    }
    case "schedules":
      openSchedules(el.dataset.botId);
      break;
    case "compact":
      compactBot(el.dataset.botId);
      break;
    case "stop":
      stopBot(el.dataset.botId);
      break;
    case "resume-hops":
      resumeHops(el.dataset.botId);
      break;
    case "load-older":
      loadThread(el.dataset.botId, { older: true });
      break;
    case "toggle-checkpoint":
      toggleCheckpoint(el);
      break;
    case "toggle-tool":
      toggleCollapse(el);
      break;
    case "pod-tab":
      switchTab(el);
      break;
    case "reset-vm":
      resetVM(el.dataset.podId);
      break;
    case "copy-webhook":
      copyToClipboard(el.dataset.url);
      break;
    case "delete-webhook":
      deleteWebhook(el.dataset.webhookId);
      break;
    case "delete-schedule":
      deleteSchedule(el.dataset.scheduleId, el.dataset.botId);
      break;
    case "update-source":
      updateSource(el.dataset.sourceId);
      break;
    case "delete-source":
      deleteSource(el.dataset.sourceId);
      break;
    case "delete-pod":
      deletePod(el.dataset.podId);
      break;
    case "delete-bot":
      deleteBot(el.dataset.botId);
      break;
  }
});

document.addEventListener("submit", (e) => {
  const form = e.target.closest("form[data-form]");
  if (!form) return;
  e.preventDefault();
  handleFormSubmit(form);
});

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") closeModal();
});

function togglePod(id) {
  if (state.closedPods.has(id)) state.closedPods.delete(id);
  else state.closedPods.add(id);
  renderSidebar();
}

function toggleCheckpoint(el) {
  const summary = document.getElementById("cp-" + el.dataset.checkpointId);
  if (!summary) return;
  const hidden = summary.hidden;
  summary.hidden = !hidden;
  el.textContent = (hidden ? "▾" : "▸") + " Compaction checkpoint";
}

function toggleCollapse(el) {
  const c = el.closest(".collapse");
  if (c) c.classList.toggle("open");
}

function copyToClipboard(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard
      .writeText(text)
      .then(() => toast("Copied", "ok"))
      .catch(() => toast("Copy failed", "error"));
  } else {
    toast("Copy failed", "error");
  }
}

// ---------------------------------------------------------------------------
// Boot
// ---------------------------------------------------------------------------

async function init() {
  renderAll();
  connectSSE();
  try {
    state.me = await api("/api/me");
    renderHeader();
  } catch {
    /* the header degrades gracefully without /api/me */
  }
  await refreshPods();
  await refreshLogs();
}

init();
