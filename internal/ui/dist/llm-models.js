// Pure helpers for per-user LLM endpoint & model management UI.

/**
 * Parses an `<llm_model_unavailable bot_id="..." model_id="..." purpose="...">...</llm_model_unavailable>`
 * error notice emitted by the actor when a bot's explicit LLM model fails closed.
 * Returns null if content does not contain the structured notice.
 */
export function parseModelUnavailableNotice(content) {
  const raw = String(content || "");
  const m = raw.match(/^\s*<llm_model_unavailable\s+([^>]+)>([\s\S]*?)<\/llm_model_unavailable>\s*$/i);
  if (!m) return null;
  const attrs = m[1] || "";
  const inner = (m[2] || "").trim();
  const attr = (name) => {
    const re = new RegExp(`\\b${name}="([^"]*)"`, "i");
    const hit = attrs.match(re);
    return hit ? hit[1] : "";
  };
  return {
    botId: attr("bot_id"),
    modelId: attr("model_id"),
    purpose: attr("purpose") || "chat",
    accountDefault: attr("account_default") === "1",
    innerMarkdown: inner,
  };
}

/**
 * Returns true when a ModelTestResult passed both the completion and tool-calling
 * checks required by the onboarding gate.
 */
export function onboardingTestPassed(result) {
  const r = parseModelTestJSON(result);
  if (!r || !r.checks) return false;
  const c = r.checks.completion;
  const t = r.checks.tools;
  return Boolean(c && c.ok && !c.skipped && t && t.ok && !t.skipped);
}

/**
 * Derives a sensible short endpoint display name from a base URL when the user
 * leaves the Endpoint Name field blank during onboarding.
 */
export function defaultEndpointNameFromURL(baseURL) {
  try {
    const u = new URL(String(baseURL || "").trim());
    if (u.hostname) return u.hostname;
  } catch { /* ignore */ }
  return "My LLM Endpoint";
}

/**
 * Parses multi-line `Header-Name: value` text into a plain object suitable for
 * POST/PUT /api/account/llm/endpoints. Ignores blank lines and comments.
 */
export function parseHeadersText(raw) {
  const out = {};
  const lines = String(raw || "").split(/\r?\n/);
  for (const line of lines) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const idx = trimmed.indexOf(":");
    if (idx <= 0) continue;
    const key = trimmed.slice(0, idx).trim();
    const val = trimmed.slice(idx + 1).trim();
    if (key && val) out[key] = val;
  }
  return out;
}

/**
 * Parses a persisted model.last_test_json payload safely.
 */
export function parseModelTestJSON(raw) {
  if (!raw) return null;
  if (typeof raw === "object") return raw;
  try {
    const parsed = JSON.parse(String(raw));
    return parsed && typeof parsed === "object" ? parsed : null;
  } catch {
    return null;
  }
}

/**
 * Summarizes the individual sub-checks from a ModelTestResult for display.
 * Returns an array of { key, label, state: "ok"|"error"|"skipped", detail, error }.
 */
export function summarizeModelTestChecks(result) {
  const r = parseModelTestJSON(result);
  if (!r || !r.checks) return [];
  const checks = r.checks;
  const out = [];

  if (checks.completion) {
    const c = checks.completion;
    const parts = [];
    if (typeof c.latency_ms === "number" && c.latency_ms >= 0) parts.push(`${c.latency_ms}ms`);
    if (typeof c.ttft_ms === "number" && c.ttft_ms > 0) parts.push(`TTFT ${c.ttft_ms}ms`);
    if (c.streaming) parts.push("SSE");
    if (c.usage_reported) parts.push("usage");
    if (c.reasoning_seen) parts.push("reasoning");
    out.push({
      key: "completion",
      label: "Completion",
      state: c.skipped ? "skipped" : c.ok ? "ok" : "error",
      detail: parts.join(" · "),
      error: c.error || "",
    });
  }
  if (checks.tools) {
    const t = checks.tools;
    const parts = [];
    if (!t.skipped && typeof t.latency_ms === "number" && t.latency_ms >= 0) parts.push(`${t.latency_ms}ms`);
    out.push({
      key: "tools",
      label: "Tool calls",
      state: t.skipped ? "skipped" : t.ok ? "ok" : "error",
      detail: t.skipped ? "skipped" : parts.join(" · "),
      error: t.error || "",
    });
  }
  if (checks.vision) {
    const v = checks.vision;
    const parts = [];
    if (!v.skipped && typeof v.latency_ms === "number" && v.latency_ms >= 0) parts.push(`${v.latency_ms}ms`);
    out.push({
      key: "vision",
      label: "Vision",
      state: v.skipped ? "skipped" : v.ok ? "ok" : "error",
      detail: v.skipped ? "skipped" : parts.join(" · "),
      error: v.error || "",
    });
  }
  return out;
}

/**
 * Formats a context window token count compactly (e.g. 262144 -> "256k", 131072 -> "128k").
 */
export function formatContextWindow(tokens) {
  const n = Number(tokens) || 0;
  if (n <= 0) return "default";
  if (n >= 1000 && n % 1000 === 0) return `${n / 1000}k`;
  if (n >= 1024 && n % 1024 === 0) return `${n / 1024}k`;
  if (n >= 1000) return `${Math.round(n / 1000)}k`;
  return String(n);
}

/**
 * Looks up a model row by ID in the viewer's own or granted models.
 */
export function findAccessibleModel(llmData, modelId) {
  const id = String(modelId || "").trim();
  if (!id || !llmData) return null;
  const models = Array.isArray(llmData.models) ? llmData.models : [];
  const granted = Array.isArray(llmData.granted_models) ? llmData.granted_models : [];
  return models.find((m) => m && m.id === id) || granted.find((m) => m && m.id === id) || null;
}

/**
 * Resolves a bot's effective chat model row ID (explicit or account default).
 */
export function resolveEffectiveModelId(modelId, llmData, me) {
  const explicit = String(modelId || "").trim();
  if (explicit) return explicit;
  return String((llmData && llmData.default_llm_model_id) || (me && me.default_llm_model_id) || "").trim();
}

/**
 * Returns the opaque endpoint equivalence token for a model row ID, or ""
 * when unknown/inaccessible.
 */
export function resolveModelEndpointGroup(llmData, modelId, me) {
  // The account default counts by its endpoint even while it is disabled, as
  // in the server's model.AreConfiguredModelsCrossEndpoint.
  if (!String(modelId || "").trim() && llmData && llmData.default_endpoint_group) {
    return String(llmData.default_endpoint_group).trim();
  }
  const effId = resolveEffectiveModelId(modelId, llmData, me);
  if (!effId) return "";
  const m = findAccessibleModel(llmData, effId);
  if (!m) return "";
  return String(m.endpoint_group || m.endpoint_id || "").trim();
}

/**
 * Reports whether taskModelId resolves to a different endpoint from parentModelId.
 * Empty taskModelId inherits the parent's model (same endpoint -> false).
 */
export function isCrossEndpointTaskModels(llmData, parentModelId, taskModelId, me) {
  const taskId = String(taskModelId || "").trim();
  if (!taskId) return false;
  const taskGroup = resolveModelEndpointGroup(llmData, taskId, me);
  if (!taskGroup) return false;
  const parentGroup = resolveModelEndpointGroup(llmData, parentModelId, me);
  if (!parentGroup) return true;
  return taskGroup !== parentGroup;
}

/**
 * Reports whether an owned model's parent endpoint is enabled in llmData.
 * Granted models are filtered to enabled endpoints server-side, so models
 * without an owned endpoint_id return true.
 */
export function isOwnedEndpointEnabled(llmData, model) {
  if (!model || !model.endpoint_id) return true;
  const endpoints = Array.isArray(llmData && llmData.endpoints) ? llmData.endpoints : [];
  const ep = endpoints.find((e) => e && e.id === model.endpoint_id);
  return ep ? Boolean(ep.enabled) : true;
}

/**
 * Builds the POST /api/bots/{id}/tasks request body, forwarding only populated
 * task-creation fields (including optional llm_model_id and confirm_cross_endpoint).
 */
export function buildCreateTaskPayload(payload = {}) {
  const body = {};
  for (const key of ["title", "description", "prompt", "llm_model_id"]) {
    const v = payload ? payload[key] : undefined;
    if (typeof v === "string" && v.trim()) {
      body[key] = key === "llm_model_id" ? v.trim() : v;
    }
  }
  if (payload && payload.confirm_cross_endpoint === true) {
    body.confirm_cross_endpoint = true;
  }
  return body;
}

/**
 * Computes the model badge for a task when its effective model differs from
 * its parent bot's model. Returns null when the task inherits or matches the
 * parent's model. Never reveals model names, wire IDs, or grantors for models
 * the viewer cannot access (shows "unavailable model").
 */
export function resolveTaskModelBadge(task, parent, llmData, me) {
  if (!task || task.kind !== "task") return null;
  const own = String(task.llm_model_id || "").trim();
  const parentTask = String((parent && parent.task_llm_model_id) || "").trim();
  const overrideId = own || parentTask;
  if (!overrideId) return null;
  const parentEffId = resolveEffectiveModelId(parent && parent.llm_model_id, llmData, me);
  if (parentEffId && overrideId === parentEffId) return null;
  // Sticky parent-context containment: a task that already holds parent context
  // stays on the parent's model when its configured override is on a different
  // endpoint and sharing is off — render an amber badge consistent with fallback.
  const shareOn = Boolean(parent && parent.task_share_parent_context);
  if (task.holds_parent_context && !shareOn && isCrossEndpointTaskModels(llmData, parent && parent.llm_model_id, overrideId, me)) {
    return {
      label: "parent model",
      unavailable: true,
      heldOnParent: true,
      title: "Stays on parent bot's model because this task already holds parent context (turn on sharing or start a new task to use a cross-endpoint model)",
    };
  }
  const m = findAccessibleModel(llmData, overrideId);
  if (!m || !m.enabled || !m.supports_tools || !isOwnedEndpointEnabled(llmData, m)) {
    return {
      label: "unavailable model",
      unavailable: true,
      title: "Task model is unavailable (will fall back to parent bot's model)",
    };
  }
  const label = String(m.display_name || m.model_id || "").trim() || "model";
  const sourceNote = own ? "Pinned task model" : "Inherited from parent bot's task model";
  return {
    label,
    unavailable: false,
    title: `${sourceNote}: ${label}`,
  };
}

/**
 * Reports whether the server would refuse to start a chat turn with bot
 * because the account has no usable default model. Mirrors
 * llm.Router.ResolveBotModel: only a bot that ends up on the Account Default
 * is refused. A bot with its own model is not, nor is a task whose own (or
 * parent's task) model is usable; a task whose model is not falls back to the
 * parent's. When the client cannot tell, it leaves the decision to the server.
 *
 * @param {object|null} bot - The bot or task being chatted with
 * @param {{ parent?: object|null, pod?: object|null, llmData?: object|null, me?: object|null }} ctx
 */
export function isBotChatBlocked(bot, { parent = null, pod = null, llmData = null, me = null } = {}) {
  if (!me || me.llm_ready !== false) return false;
  // Turns run on the Pod owner's default, and me.llm_ready is the viewer's.
  const owner = String((pod && (pod.owner_user_id || pod.created_by)) || "").trim();
  if (owner && me.user && owner !== me.user) return false;
  if (!bot) return true;
  const isTask = bot.kind === "task";
  if (isTask && parent) {
    const overrideId = String(bot.llm_model_id || "").trim() || String(parent.task_llm_model_id || "").trim();
    if (overrideId) {
      if (!llmData) return false;
      const badge = resolveTaskModelBadge(bot, parent, llmData, me);
      if (badge && !badge.unavailable) return false;
    }
  }
  const base = isTask && parent ? parent : bot;
  return !String(base.llm_model_id || "").trim();
}

/**
 * Builds structured option groups for Bot Settings model, vision, and task
 * model dropdowns.
 *
 * @param {object|null} llmData - Response from GET /api/account/llm
 * @param {string} currentId - Current model row ID
 * @param {object|null} me - /api/me payload
 * @param {{ kind?: "chat"|"vision"|"task", defaultLabel?: string }} opts
 */
export function buildBotModelOptions(llmData, currentId, me, opts = {}) {
  const kind = opts.kind === "vision" ? "vision" : opts.kind === "task" ? "task" : "chat";
  const selected = String(currentId || "").trim();
  const endpoints = Array.isArray(llmData && llmData.endpoints) ? llmData.endpoints : [];
  const models = Array.isArray(llmData && llmData.models) ? llmData.models : [];
  const grantedModels = Array.isArray(llmData && llmData.granted_models) ? llmData.granted_models : [];
  const epById = new Map(endpoints.map((ep) => [ep.id, ep]));

  let defaultLabel = "Account default";
  if (kind === "task") {
    defaultLabel = opts.defaultLabel || "Inherit from bot model";
  } else if (kind === "vision") {
    const defVisId = (llmData && llmData.default_vision_llm_model_id) || (me && me.default_vision_llm_model_id) || "";
    const defVisModel = defVisId ? (models.find((m) => m.id === defVisId) || grantedModels.find((m) => m.id === defVisId)) : null;
    const defVisEp = defVisModel ? epById.get(defVisModel.endpoint_id) : null;
    if (defVisModel) {
      const mLabel = defVisModel.display_name || defVisModel.model_id;
      defaultLabel = defVisEp ? `Account default vision (${mLabel} · ${defVisEp.name})` : `Account default vision (${mLabel})`;
    } else if (me && me.default_vision_llm_model_name) {
      defaultLabel = `Account default vision (${me.default_vision_llm_model_name})`;
    } else {
      defaultLabel = "Same as Model";
    }
  } else {
    const defId = (llmData && llmData.default_llm_model_id) || (me && me.default_llm_model_id) || "";
    const defModel = defId ? (models.find((m) => m.id === defId) || grantedModels.find((m) => m.id === defId)) : null;
    const defEp = defModel ? epById.get(defModel.endpoint_id) : null;
    if (defModel) {
      const mLabel = defModel.display_name || defModel.model_id;
      defaultLabel = defEp ? `Account default (${mLabel} · ${defEp.name})` : `Account default (${mLabel})`;
    } else if (me && me.default_llm_model_name) {
      defaultLabel = `Account default (${me.default_llm_model_name})`;
    } else {
      defaultLabel = "Account default (not configured)";
    }
  }

  const groups = [];
  let foundSelected = selected === "";
  const formatItem = (m) => {
    if (m.id === selected) foundSelected = true;
    const baseLabel = m.display_name && m.display_name !== m.model_id
      ? `${m.display_name} (${m.model_id})`
      : m.model_id;
    const suffix = kind === "vision" && m.supports_vision ? " [vision]" : "";
    return {
      value: m.id,
      label: baseLabel + suffix,
      contextWindow: Number(m.context_window) || 0,
      supportsVision: Boolean(m.supports_vision),
      supportsTools: Boolean(m.supports_tools),
      endpointGroup: String(m.endpoint_group || m.endpoint_id || ""),
    };
  };

  const eligible = (m) => Boolean(m && m.enabled && (kind !== "task" || m.supports_tools));

  for (const ep of endpoints) {
    if (!ep.enabled) continue;
    const epModels = models.filter((m) => m.endpoint_id === ep.id && eligible(m));
    if (!epModels.length) continue;
    groups.push({
      label: ep.name || ep.base_url,
      items: epModels.map(formatItem),
    });
  }

  const enabledGranted = grantedModels.filter(eligible);
  if (enabledGranted.length) {
    groups.push({
      label: "Shared with you",
      items: enabledGranted.map((m) => {
        const item = formatItem(m);
        if (m.shared_by) {
          item.label += ` (shared by ${m.shared_by})`;
        }
        return item;
      }),
    });
  }

  let unavailableOption = null;
  if (selected && !foundSelected) {
    const existing = models.find((m) => m.id === selected) || grantedModels.find((m) => m.id === selected);
    if (kind === "task" && !existing) {
      // Never leak inaccessible model IDs, names, or grantors to viewers who lack access.
      unavailableOption = {
        value: selected,
        label: "⚠ unavailable model",
      };
    } else {
      const reason = !existing
        ? "deleted or unavailable"
        : !isOwnedEndpointEnabled(llmData, existing)
          ? "endpoint disabled"
          : kind === "task" && existing.enabled && !existing.supports_tools
            ? "no tool support"
            : "disabled";
      const name = existing ? (existing.display_name || existing.model_id) : selected;
      unavailableOption = {
        value: selected,
        label: `⚠ Unavailable model (${name} — ${reason})`,
      };
    }
  }

  return {
    defaultOption: { value: "", label: defaultLabel },
    unavailableOption,
    groups,
  };
}

/**
 * Builds a complete PUT /api/bots/{id} payload from an existing bot record,
 * clearing only llm_model_id (or vision_llm_model_id when purpose === "vision")
 * so handleUpdateBot preserves display_name, description, system_prompt,
 * vision_model, reasoning_effort, disabled_skills, and all other settings.
 * Deliberately omits `env` so handleUpdateBot keeps existing.Env untouched.
 */
export function buildResetBotModelPayload(bot, purpose = "chat") {
  const b = bot && typeof bot === "object" ? bot : {};
  const out = {
    name: b.name || "",
    display_name: b.display_name || b.name || "",
    description: b.description || "",
    system_prompt: b.system_prompt || "",
    model: b.model || "",
    vision_model: b.vision_model || "",
    llm_model_id: purpose === "vision" ? (b.llm_model_id || "") : "",
    vision_llm_model_id: purpose === "vision" ? "" : (b.vision_llm_model_id || ""),
    task_llm_model_id: b.task_llm_model_id || "",
    task_share_parent_context: Boolean(b.task_share_parent_context),
    reasoning_effort: b.reasoning_effort || "",
    temperature: typeof b.temperature === "number" ? b.temperature : 0.7,
    context_window: Number(b.context_window) || 0,
    default_cwd: b.default_cwd || "",
    disabled_skills: Array.isArray(b.disabled_skills) ? [...b.disabled_skills] : [],
    tts_enabled: Boolean(b.tts_enabled),
    tts_voice: b.tts_voice || "",
    tts_style: b.tts_style || "",
    tts_style_prompt: b.tts_style_prompt || "",
    avatar_head: b.avatar_head || "",
    avatar_config: b.avatar_config || "",
    archived: Boolean(b.archived),
    disable_auto_tasks: Boolean(b.disable_auto_tasks),
  };
  return out;
}

/**
 * Formats the toast shown after "Share with All Current Users" based on the
 * server response { granted_count, defaults_set }.
 */
export function formatShareAllToast(res) {
  const granted = res && typeof res.granted_count === "number" ? res.granted_count : null;
  const defaultsSet = res && typeof res.defaults_set === "number" ? res.defaults_set : 0;
  if (granted === null) return "Shared with all users";
  const base = `Shared with ${granted} new ${granted === 1 ? "user" : "users"}`;
  if (defaultsSet > 0) {
    return `${base} (default set for ${defaultsSet})`;
  }
  return base;
}

/**
 * Extracts a clear human-readable refusal reason from an API error (never
 * returning a bare "403 Forbidden", "409 Conflict", "423 Locked", or empty string).
 */
export function formatCrossEndpointRefusalError(err, fallback = "Only the Pod owner may make this cross-endpoint change.") {
  const status = err && typeof err.status === "number" ? err.status : 0;
  const raw = String((err && err.message) || err || "").trim();
  if (!raw || /^(403|409|423)\b/i.test(raw) || /^(forbidden|conflict|locked)$/i.test(raw)) {
    if (status === 423) return "This encrypted Pod is locked. Unlock it before changing model settings.";
    if (status === 409) return "This change could not be saved because the Pod or model requires confirmation or is not ready.";
    return fallback;
  }
  return raw;
}

/**
 * Builds the optional POST /api/bots/{id}/reopen request body. Returns
 * undefined (empty body) unless confirm_cross_endpoint is explicitly true.
 */
export function buildReopenTaskPayload(opts = {}) {
  if (opts && opts.confirm_cross_endpoint === true) {
    return { confirm_cross_endpoint: true };
  }
  return undefined;
}

/**
 * Builds the POST /api/bots/{id}/messages request body, including
 * confirm_cross_endpoint only when explicitly confirmed.
 */
export function buildSendMessagePayload(content, opts = {}) {
  const body = { content };
  if (opts && opts.confirm_cross_endpoint === true) {
    body.confirm_cross_endpoint = true;
  }
  return body;
}

/**
 * Builds the POST /api/bots/{id}/interview-reply request body, including
 * confirm_cross_endpoint only when explicitly confirmed.
 */
export function buildInterviewReplyPayload(payload = {}, opts = {}) {
  const body = { ...(payload || {}) };
  if (opts && opts.confirm_cross_endpoint === true) {
    body.confirm_cross_endpoint = true;
  }
  return body;
}

/**
 * Returns truthful explanation and reset-checkbox copy for the Delete Model /
 * Delete Endpoint dialog based on whether affected bots use the model for
 * chat/vision, tasks only, or both.
 */
export function describeAffectedBotsDeleteWarning(bots) {
  const list = Array.isArray(bots) ? bots : [];
  const hasChatOrVision = list.some((b) => Boolean(b && (b.uses_chat || b.uses_vision)));
  const hasTasks = list.some((b) => Boolean(b && b.uses_tasks));
  const plural = list.length !== 1;
  if (hasTasks && !hasChatOrVision) {
    return {
      explanation: "Tasks whose default or pinned model is deleted fall back to their parent bot's model with a notice.",
      resetLabel: `Reset affected bot${plural ? "s'" : "'s"} task model to inherit parent model`,
    };
  }
  if (hasTasks && hasChatOrVision) {
    return {
      explanation: "Bots using this model for chat or vision fail closed until switched to another model; tasks using it as a task model fall back to their parent bot's model with a notice.",
      resetLabel: `Reset affected bot${plural ? "s" : ""} (Account Default for chat/vision; inherit parent for tasks)`,
    };
  }
  return {
    explanation: "Bots whose selected model is deleted fail closed until switched to another model.",
    resetLabel: `Reset affected bot${plural ? "s" : ""} to Account Default`,
  };
}
