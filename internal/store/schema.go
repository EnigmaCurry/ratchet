package store

// schemaStatements creates the full Slice 1 schema (Section 7 of docs/design.md)
// plus the small helper cache tables and the FTS5 index with its sync triggers.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS users (
		id                  TEXT PRIMARY KEY,
		username            TEXT NOT NULL UNIQUE,
		display_name        TEXT NOT NULL DEFAULT '',
		email               TEXT NOT NULL DEFAULT '',
		role                        TEXT NOT NULL DEFAULT 'user',
		disabled                    INTEGER NOT NULL DEFAULT 0,
		allow_private_llm_endpoints INTEGER NOT NULL DEFAULT 0,
		max_pods                    INTEGER NOT NULL DEFAULT 0,
		max_running_pods    INTEGER NOT NULL DEFAULT 0,
		max_total_cpus      REAL NOT NULL DEFAULT 0,
		max_total_memory_mb INTEGER NOT NULL DEFAULT 0,
		created_at          INTEGER NOT NULL DEFAULT 0,
		updated_at          INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS pods (
		id                          TEXT PRIMARY KEY,
		owner_user_id               TEXT NOT NULL DEFAULT '',
		slug                        TEXT NOT NULL,
		display_name                TEXT NOT NULL DEFAULT '',
		created_by                  TEXT NOT NULL DEFAULT '',
		sandbox_image               TEXT NOT NULL DEFAULT '',
		sandbox_image_set_by        TEXT NOT NULL DEFAULT '',
		extra_packages              TEXT NOT NULL DEFAULT '[]',
		egress_policy               TEXT NOT NULL DEFAULT '',
		bash_approval_policy        TEXT NOT NULL DEFAULT '',
		env_json                    TEXT NOT NULL DEFAULT '{}',
		disabled_skills_json        TEXT NOT NULL DEFAULT '[]',
		privileged                  INTEGER NOT NULL DEFAULT 0,
		allow_privileged_messages   INTEGER NOT NULL DEFAULT 0,
		allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
		idle_reap_seconds           INTEGER NOT NULL DEFAULT 0,
		cpu_limit                   REAL NOT NULL DEFAULT 0,
		memory_limit_mb             INTEGER NOT NULL DEFAULT 0,
		encrypted                   INTEGER NOT NULL DEFAULT 0,
		encrypted_dek               TEXT NOT NULL DEFAULT '',
		ssh_enabled                 INTEGER NOT NULL DEFAULT 0,
		speech_enabled              INTEGER NOT NULL DEFAULT 0,
		auto_lock_seconds           INTEGER NOT NULL DEFAULT 0,
		sort_order                  INTEGER NOT NULL DEFAULT 0,
		preview_key                 TEXT NOT NULL DEFAULT '',
		created_at                  INTEGER NOT NULL DEFAULT 0,
		UNIQUE(owner_user_id, slug)
	);`,

	// pod_members is the canonical authorization join table for Pod access.
	// V1 inserts one 'owner' row per Pod; future multi-user Pod sharing adds
	// 'editor'/'viewer' rows (and a sibling pod_key_slots table for encrypted
	// Pods) without changing any ACL seam.
	`CREATE TABLE IF NOT EXISTS pod_members (
		pod_id     TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		user_id    TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'owner',
		created_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (pod_id, user_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_pod_members_user ON pod_members(user_id);`,

	`CREATE TABLE IF NOT EXISTS bots (
		id                   TEXT PRIMARY KEY,
		pod_id               TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		name                 TEXT NOT NULL,
		display_name         TEXT NOT NULL DEFAULT '',
		description          TEXT NOT NULL DEFAULT '',
		system_prompt        TEXT NOT NULL DEFAULT '',
		model                TEXT NOT NULL DEFAULT '',
		vision_model         TEXT NOT NULL DEFAULT '',
		llm_model_id         TEXT NOT NULL DEFAULT '',
		vision_llm_model_id  TEXT NOT NULL DEFAULT '',
		task_llm_model_id    TEXT NOT NULL DEFAULT '',
		task_share_parent_context INTEGER NOT NULL DEFAULT 0,
		task_fallback_noticed_key TEXT NOT NULL DEFAULT '',
		holds_parent_context INTEGER NOT NULL DEFAULT 0,
		reasoning_effort     TEXT NOT NULL DEFAULT '',
		temperature          REAL NOT NULL DEFAULT 0,
		tts_enabled          INTEGER NOT NULL DEFAULT 0,
		tts_voice            TEXT NOT NULL DEFAULT '',
		tts_style            TEXT NOT NULL DEFAULT '',
		tts_style_prompt     TEXT NOT NULL DEFAULT '',
		avatar_head          TEXT NOT NULL DEFAULT '',
		avatar_config        TEXT NOT NULL DEFAULT '',
		context_window       INTEGER NOT NULL DEFAULT 0,
		default_cwd          TEXT NOT NULL DEFAULT '',
		env_json             TEXT NOT NULL DEFAULT '{}',
		disabled_skills_json TEXT NOT NULL DEFAULT '[]',
		active_checkpoint_id TEXT NOT NULL DEFAULT '',
		state                TEXT NOT NULL DEFAULT 'sleeping',
		sort_order           INTEGER NOT NULL DEFAULT 0,
		archived             INTEGER NOT NULL DEFAULT 0,
		disable_auto_tasks   INTEGER NOT NULL DEFAULT 0,
		kind                 TEXT NOT NULL DEFAULT 'bot',
		parent_bot_id        TEXT NOT NULL DEFAULT '',
		task_title           TEXT NOT NULL DEFAULT '',
		task_title_manual    INTEGER NOT NULL DEFAULT 0,
		task_description     TEXT NOT NULL DEFAULT '',
		task_description_manual INTEGER NOT NULL DEFAULT 0,
		task_status          TEXT NOT NULL DEFAULT '',
		task_seq             INTEGER NOT NULL DEFAULT 0,
		task_closed_at       INTEGER NOT NULL DEFAULT 0,
		task_result          TEXT NOT NULL DEFAULT '',
		task_context_snapshot TEXT NOT NULL DEFAULT '',
		task_origin          TEXT NOT NULL DEFAULT '',
		task_mode            TEXT NOT NULL DEFAULT '',
		task_reported_to_parent INTEGER NOT NULL DEFAULT 0,
		task_requester_bot_id   TEXT NOT NULL DEFAULT '',
		task_requester_pod_id   TEXT NOT NULL DEFAULT '',
		task_requester_chain_id TEXT NOT NULL DEFAULT '',
		task_requester_hop      INTEGER NOT NULL DEFAULT 0,
		task_requester_task_id  TEXT NOT NULL DEFAULT '',
		next_task_seq        INTEGER NOT NULL DEFAULT 0,
		created_at           INTEGER NOT NULL DEFAULT 0,
		UNIQUE(pod_id, name)
	);`,

	`CREATE TABLE IF NOT EXISTS task_chains (
		chain_id   TEXT PRIMARY KEY,
		task_id    TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		pod_id     TEXT NOT NULL,
		created_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_task_chains_task ON task_chains(task_id);`,

	`CREATE TABLE IF NOT EXISTS skill_sources (
		id         TEXT PRIMARY KEY,
		scope      TEXT NOT NULL DEFAULT 'global',
		pod_id     TEXT REFERENCES pods(id) ON DELETE CASCADE,
		name       TEXT NOT NULL DEFAULT '',
		repo_url   TEXT NOT NULL DEFAULT '',
		ref        TEXT NOT NULL DEFAULT '',
		local_path TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS messages (
		seq                   INTEGER PRIMARY KEY AUTOINCREMENT,
		bot_id                TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		pod_id                TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		role                  TEXT NOT NULL DEFAULT '',
		event_type            TEXT NOT NULL DEFAULT '',
		sender                TEXT NOT NULL DEFAULT '',
		sender_pod_id         TEXT REFERENCES pods(id) ON DELETE SET NULL,
		chain_id              TEXT NOT NULL DEFAULT '',
		hop_count             INTEGER NOT NULL DEFAULT 0,
		content               TEXT NOT NULL DEFAULT '',
		reasoning_content     TEXT NOT NULL DEFAULT '',
		tool_calls_json       TEXT NOT NULL DEFAULT '[]',
		tool_call_id          TEXT NOT NULL DEFAULT '',
		tool_error_resolved   INTEGER NOT NULL DEFAULT 0,
		tool_error_resolution TEXT NOT NULL DEFAULT '',
		blob_id               TEXT NOT NULL DEFAULT '',
		origin                TEXT NOT NULL DEFAULT '',
		token_estimate        INTEGER NOT NULL DEFAULT 0,
		created_at            INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
		content,
		bot_id UNINDEXED,
		seq UNINDEXED,
		tokenize = 'porter unicode61'
	);`,

	`CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages
	WHEN new.content NOT LIKE 'enc:v1:%' AND COALESCE((SELECT encrypted FROM pods WHERE id = new.pod_id), 0) = 0
	BEGIN
		INSERT INTO messages_fts(rowid, content, bot_id, seq)
		VALUES (new.seq, new.content, new.bot_id, new.seq);
	END;`,

	`CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
		DELETE FROM messages_fts WHERE rowid = old.seq;
	END;`,

	`CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
		DELETE FROM messages_fts WHERE rowid = old.seq;
		INSERT INTO messages_fts(rowid, content, bot_id, seq)
		SELECT new.seq, new.content, new.bot_id, new.seq
		WHERE new.content NOT LIKE 'enc:v1:%' AND COALESCE((SELECT encrypted FROM pods WHERE id = new.pod_id), 0) = 0;
	END;`,

	`CREATE TABLE IF NOT EXISTS speech_events (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		bot_id     TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		pod_id     TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		text       TEXT NOT NULL DEFAULT '',
		voice      TEXT NOT NULL DEFAULT '',
		tone       TEXT NOT NULL DEFAULT '',
		phase      TEXT NOT NULL DEFAULT '',
		seq        INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE INDEX IF NOT EXISTS idx_speech_events_bot_id ON speech_events(bot_id, id DESC);`,

	`CREATE TABLE IF NOT EXISTS checkpoints (
		id                  TEXT PRIMARY KEY,
		bot_id              TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		covered_through_seq INTEGER NOT NULL DEFAULT 0,
		summary_markdown    TEXT NOT NULL DEFAULT '',
		token_estimate      INTEGER NOT NULL DEFAULT 0,
		created_at          INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS mailbox_events (
		id            TEXT PRIMARY KEY,
		bot_id        TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		pod_id        TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		sender_pod_id TEXT REFERENCES pods(id) ON DELETE SET NULL,
		request_id    TEXT NOT NULL DEFAULT '',
		event_type    TEXT NOT NULL DEFAULT '',
		payload_json  TEXT NOT NULL DEFAULT '{}',
		chain_id      TEXT NOT NULL DEFAULT '',
		hop_count     INTEGER NOT NULL DEFAULT 0,
		status        TEXT NOT NULL DEFAULT 'pending',
		created_at    INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS webhooks (
		id                 TEXT PRIMARY KEY,
		slug               TEXT NOT NULL UNIQUE,
		pod_id             TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		target_bot_id      TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		secret_mode        TEXT NOT NULL DEFAULT 'bearer',
		secret_value       TEXT NOT NULL DEFAULT '',
		prompt_template    TEXT NOT NULL DEFAULT '',
		enabled            INTEGER NOT NULL DEFAULT 0,
		last_triggered_at  INTEGER,
		created_at         INTEGER NOT NULL DEFAULT 0
	);`,

	// name and path are sealed under the Pod's DEK for encrypted Pods.
	`CREATE TABLE IF NOT EXISTS pod_preview_bookmarks (
		id         TEXT PRIMARY KEY,
		pod_id     TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		name       TEXT NOT NULL,
		port       INTEGER NOT NULL,
		path       TEXT NOT NULL DEFAULT '/',
		sort_order INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_pod_preview_bookmarks_pod ON pod_preview_bookmarks(pod_id, sort_order);`,

	`CREATE TABLE IF NOT EXISTS schedules (
		id          TEXT PRIMARY KEY,
		bot_id      TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		kind        TEXT NOT NULL DEFAULT 'once',
		spec        TEXT NOT NULL DEFAULT '',
		prompt      TEXT NOT NULL DEFAULT '',
		next_run_at INTEGER NOT NULL DEFAULT 0,
		enabled     INTEGER NOT NULL DEFAULT 1,
		created_at  INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS cached_bot_memory (
		bot_id     TEXT PRIMARY KEY,
		content    TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS cached_pod_skills (
		pod_id      TEXT NOT NULL,
		bot_name    TEXT NOT NULL,
		skills_json TEXT NOT NULL DEFAULT '[]',
		updated_at  INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (pod_id, bot_name)
	);`,

	`CREATE TABLE IF NOT EXISTS vault_config (
		user                 TEXT PRIMARY KEY,
		public_key_b64       TEXT NOT NULL,
		prf_salt_b64         TEXT NOT NULL,
		recovery_salt_b64    TEXT NOT NULL DEFAULT '',
		recovery_wrapped_key TEXT NOT NULL DEFAULT '',
		recovery_rotated_at  INTEGER,
		created_at           INTEGER NOT NULL DEFAULT 0
	);`,

	`CREATE TABLE IF NOT EXISTS webauthn_credentials (
		id                TEXT PRIMARY KEY,
		user              TEXT NOT NULL,
		name              TEXT NOT NULL DEFAULT '',
		credential_id     TEXT NOT NULL UNIQUE,
		public_key_alg    INTEGER NOT NULL DEFAULT -7,
		public_key_b64    TEXT NOT NULL,
		prf_salt_b64      TEXT NOT NULL DEFAULT '',
		wrapped_key       TEXT NOT NULL DEFAULT '',
		can_login         INTEGER NOT NULL DEFAULT 0,
		user_verification TEXT NOT NULL DEFAULT 'preferred',
		sign_count        INTEGER NOT NULL DEFAULT 0,
		transports_json   TEXT NOT NULL DEFAULT '[]',
		created_at        INTEGER NOT NULL DEFAULT 0,
		last_used_at      INTEGER
	);`,

	`CREATE INDEX IF NOT EXISTS idx_webauthn_user ON webauthn_credentials(user);`,

	`CREATE TABLE IF NOT EXISTS auth_sessions (
		id            TEXT PRIMARY KEY,
		token_hash    TEXT NOT NULL UNIQUE,
		user          TEXT NOT NULL,
		credential_id TEXT NOT NULL DEFAULT '',
		user_agent    TEXT NOT NULL DEFAULT '',
		ip            TEXT NOT NULL DEFAULT '',
		created_at    INTEGER NOT NULL DEFAULT 0,
		expires_at    INTEGER NOT NULL DEFAULT 0,
		last_seen_at  INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_auth_sessions_user ON auth_sessions(user);`,
	`CREATE INDEX IF NOT EXISTS idx_auth_sessions_expires ON auth_sessions(expires_at);`,

	`CREATE TABLE IF NOT EXISTS auth_bootstrap_tokens (
		id                  TEXT PRIMARY KEY,
		token_hash          TEXT NOT NULL UNIQUE,
		user                TEXT NOT NULL,
		purpose             TEXT NOT NULL DEFAULT '',
		role                       TEXT NOT NULL DEFAULT '',
		invited_by                 TEXT NOT NULL DEFAULT '',
		granted_llm_model_id       TEXT NOT NULL DEFAULT '',
		granted_vision_llm_model_id TEXT NOT NULL DEFAULT '',
		max_pods                   INTEGER NOT NULL DEFAULT 0,
		max_running_pods    INTEGER NOT NULL DEFAULT 0,
		max_total_cpus      REAL NOT NULL DEFAULT 0,
		max_total_memory_mb INTEGER NOT NULL DEFAULT 0,
		created_at          INTEGER NOT NULL DEFAULT 0,
		expires_at          INTEGER NOT NULL DEFAULT 0,
		consumed_at         INTEGER
	);`,
	`CREATE INDEX IF NOT EXISTS idx_auth_bootstrap_user ON auth_bootstrap_tokens(user);`,
	`CREATE INDEX IF NOT EXISTS idx_auth_bootstrap_expires ON auth_bootstrap_tokens(expires_at);`,

	`CREATE INDEX IF NOT EXISTS idx_messages_bot_seq ON messages(bot_id, seq);`,
	// idx_mailbox_bot_request_id is created in migrate() right after ALTER TABLE
	// mailbox_events ADD COLUMN request_id so existing DBs upgrade cleanly.
	`CREATE INDEX IF NOT EXISTS idx_mailbox_status ON mailbox_events(bot_id, status);`,
	`CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(enabled, next_run_at);`,
	`CREATE INDEX IF NOT EXISTS idx_webhooks_pod ON webhooks(pod_id);`,
	`CREATE INDEX IF NOT EXISTS idx_checkpoints_bot ON checkpoints(bot_id, covered_through_seq);`,

	`CREATE TABLE IF NOT EXISTS user_settings (
		user           TEXT PRIMARY KEY,
		image_base_url TEXT NOT NULL DEFAULT '',
		image_api_key  TEXT NOT NULL DEFAULT '',
		image_model    TEXT NOT NULL DEFAULT '',
		tts_pronunciations_json TEXT NOT NULL DEFAULT '',
		push_prefs_json TEXT NOT NULL DEFAULT '{}',
		default_llm_model_id TEXT NOT NULL DEFAULT '',
		default_vision_llm_model_id TEXT NOT NULL DEFAULT '',
		updated_at     INTEGER NOT NULL DEFAULT 0
	);`,

	// Matrix bridge (docs/matrix-bridge.md). Created whether or not it is on.
	`CREATE TABLE IF NOT EXISTS matrix_links (
		user_id     TEXT PRIMARY KEY,
		mxid        TEXT NOT NULL UNIQUE,
		dm_room_id  TEXT NOT NULL DEFAULT '',
		verified_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE TABLE IF NOT EXISTS matrix_link_codes (
		user_id    TEXT PRIMARY KEY,
		mxid       TEXT NOT NULL,
		dm_room_id TEXT NOT NULL DEFAULT '',
		code_hash  TEXT NOT NULL,
		attempts   INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE TABLE IF NOT EXISTS matrix_pods (
		pod_id        TEXT PRIMARY KEY REFERENCES pods(id) ON DELETE CASCADE,
		enabled       INTEGER NOT NULL DEFAULT 0,
		space_room_id TEXT NOT NULL DEFAULT '',
		mxid          TEXT NOT NULL DEFAULT '',
		synced_name   TEXT NOT NULL DEFAULT '',
		last_error    TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE TABLE IF NOT EXISTS matrix_rooms (
		bot_id           TEXT PRIMARY KEY REFERENCES bots(id) ON DELETE CASCADE,
		room_id          TEXT NOT NULL UNIQUE,
		mxid             TEXT NOT NULL DEFAULT '',
		state            TEXT NOT NULL DEFAULT 'idle',
		bridge_from      INTEGER NOT NULL DEFAULT 0,
		last_bridged_seq INTEGER NOT NULL DEFAULT 0,
		synced_name      TEXT NOT NULL DEFAULT '',
		synced_avatar    TEXT NOT NULL DEFAULT '',
		last_error       TEXT NOT NULL DEFAULT ''
	);`,
	// Rooms the bridge still has to leave. No foreign keys: a row outlives the
	// Pod or bot it was for. The triggers fill it on every kind of deletion,
	// including foreign key cascades and with the bridge switched off.
	`CREATE TABLE IF NOT EXISTS matrix_cleanup (
		room_id TEXT PRIMARY KEY,
		kind    TEXT NOT NULL,
		ref_id  TEXT NOT NULL,
		mxid    TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE TRIGGER IF NOT EXISTS matrix_rooms_ad AFTER DELETE ON matrix_rooms BEGIN
		INSERT OR REPLACE INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (old.room_id, 'bot', old.bot_id, old.mxid);
	END;`,
	`CREATE TRIGGER IF NOT EXISTS matrix_pods_ad AFTER DELETE ON matrix_pods WHEN old.space_room_id != '' BEGIN
		INSERT OR REPLACE INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (old.space_room_id, 'pod', old.pod_id, old.mxid);
	END;`,
	// Processed inbound Matrix event IDs; survives ResetPodHistory so wiping
	// mailbox_events never reopens the deduplication window.
	`CREATE TABLE IF NOT EXISTS matrix_seen_events (
		event_id TEXT PRIMARY KEY,
		seen_at  INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_matrix_seen_events_seen ON matrix_seen_events(seen_at);`,
	// Acknowledged appservice transaction IDs, persisted across restarts so
	// retried transactions are acknowledged without reprocessing.
	`CREATE TABLE IF NOT EXISTS matrix_transactions (
		txn_id  TEXT PRIMARY KEY,
		seen_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_matrix_transactions_seen ON matrix_transactions(seen_at);`,

	`CREATE TABLE IF NOT EXISTS push_devices (
		id                 TEXT PRIMARY KEY,
		user               TEXT NOT NULL,
		label              TEXT NOT NULL DEFAULT '',
		endpoint           TEXT NOT NULL,
		p256dh             TEXT NOT NULL,
		auth_secret        TEXT NOT NULL,
		device_secret_hash TEXT NOT NULL,
		status             TEXT NOT NULL DEFAULT 'active',
		last_error         TEXT NOT NULL DEFAULT '',
		last_sent_at       INTEGER,
		last_event_id      TEXT NOT NULL DEFAULT '',
		last_event_at      TEXT,
		last_payload_json  TEXT NOT NULL DEFAULT '',
		created_at         INTEGER NOT NULL DEFAULT 0,
		updated_at         INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_push_devices_user ON push_devices(user);`,

	`CREATE TABLE IF NOT EXISTS push_pair_codes (
		code_hash  TEXT PRIMARY KEY,
		user       TEXT NOT NULL,
		label      TEXT NOT NULL DEFAULT '',
		expires_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_push_pair_codes_expires ON push_pair_codes(expires_at);`,

	`CREATE TABLE IF NOT EXISTS ssh_clients (
		id           TEXT PRIMARY KEY,
		user_id      TEXT NOT NULL,
		name         TEXT NOT NULL,
		secret_hash  TEXT NOT NULL,
		status       TEXT NOT NULL DEFAULT 'active',
		last_used_at TEXT NOT NULL DEFAULT '',
		created_at   TEXT NOT NULL,
		updated_at   TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_ssh_clients_user ON ssh_clients(user_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS ssh_pair_codes (
		code_hash  TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL,
		label      TEXT NOT NULL DEFAULT '',
		expires_at TEXT NOT NULL,
		created_at TEXT NOT NULL
	);`,

	`CREATE TABLE IF NOT EXISTS ssh_authorized_keys (
		id          TEXT PRIMARY KEY,
		user_id     TEXT NOT NULL,
		name        TEXT NOT NULL,
		public_key  TEXT NOT NULL,
		fingerprint TEXT NOT NULL,
		created_at  TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_ssh_authorized_keys_user ON ssh_authorized_keys(user_id, created_at DESC);`,

	// One-shot data migrations that must not re-run (each a row by name).
	`CREATE TABLE IF NOT EXISTS store_migrations (
		name       TEXT PRIMARY KEY,
		applied_at INTEGER NOT NULL
	);`,

	// User-owned LLM provider endpoints (secrets encrypted at rest via internal/secrets).
	`CREATE TABLE IF NOT EXISTS llm_endpoints (
		id                TEXT PRIMARY KEY,
		owner_user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name              TEXT NOT NULL,
		api_type          TEXT NOT NULL DEFAULT 'openai_chat',
		base_url          TEXT NOT NULL,
		api_key_enc       TEXT NOT NULL DEFAULT '',
		api_key_hint      TEXT NOT NULL DEFAULT '',
		headers_enc       TEXT NOT NULL DEFAULT '',
		header_names_json TEXT NOT NULL DEFAULT '[]',
		max_concurrent    INTEGER NOT NULL DEFAULT 0,
		enabled           INTEGER NOT NULL DEFAULT 1,
		last_test_status  TEXT NOT NULL DEFAULT '',
		last_test_error   TEXT NOT NULL DEFAULT '',
		last_test_at      INTEGER NOT NULL DEFAULT 0,
		created_at        INTEGER NOT NULL DEFAULT 0,
		updated_at        INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_endpoints_owner ON llm_endpoints(owner_user_id);`,

	// Named models served under a user-owned LLM endpoint.
	`CREATE TABLE IF NOT EXISTS llm_models (
		id                       TEXT PRIMARY KEY,
		endpoint_id              TEXT NOT NULL REFERENCES llm_endpoints(id) ON DELETE CASCADE,
		owner_user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		model_id                 TEXT NOT NULL,
		display_name             TEXT NOT NULL DEFAULT '',
		context_window           INTEGER NOT NULL DEFAULT 0,
		max_tokens               INTEGER NOT NULL DEFAULT 0,
		supports_tools           INTEGER NOT NULL DEFAULT 1,
		supports_vision          INTEGER NOT NULL DEFAULT 0,
		default_reasoning_effort TEXT NOT NULL DEFAULT '',
		enabled                  INTEGER NOT NULL DEFAULT 1,
		last_test_status         TEXT NOT NULL DEFAULT '',
		last_test_json           TEXT NOT NULL DEFAULT '',
		last_test_at             INTEGER NOT NULL DEFAULT 0,
		created_at               INTEGER NOT NULL DEFAULT 0,
		updated_at               INTEGER NOT NULL DEFAULT 0,
		UNIQUE(endpoint_id, model_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_models_owner ON llm_models(owner_user_id);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_models_endpoint ON llm_models(endpoint_id);`,

	// Admin-granted access to a model owned by an admin, with optional token
	// budget per UTC calendar day or month (token_limit = 0 means unlimited).
	`CREATE TABLE IF NOT EXISTS user_llm_grants (
		id              TEXT PRIMARY KEY,
		grantee_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		grantor_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		llm_model_id    TEXT NOT NULL REFERENCES llm_models(id) ON DELETE CASCADE,
		token_limit     INTEGER NOT NULL DEFAULT 0,
		budget_period   TEXT NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL DEFAULT 0,
		UNIQUE(grantee_user_id, llm_model_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_user_llm_grants_grantee ON user_llm_grants(grantee_user_id);`,

	// Raw per-call token usage ledger (retained 30 days, then rolled into
	// llm_usage_daily). Intentionally has NO cascading foreign keys and stores
	// counts and IDs only (never prompts, completions, display names, or Pod/bot
	// names), so history survives grant revocation, re-grant, deletion, and
	// ResetPodHistory and remains readable for encrypted Pods.
	`CREATE TABLE IF NOT EXISTS llm_usage_events (
		id                     INTEGER PRIMARY KEY AUTOINCREMENT,
		spender_user_id        TEXT NOT NULL,
		endpoint_owner_user_id TEXT NOT NULL DEFAULT '',
		endpoint_id            TEXT NOT NULL DEFAULT '',
		llm_model_id           TEXT NOT NULL,
		bot_id                 TEXT NOT NULL DEFAULT '',
		task_id                TEXT NOT NULL DEFAULT '',
		purpose                TEXT NOT NULL,
		priority               INTEGER NOT NULL DEFAULT 0,
		prompt_tokens          INTEGER NOT NULL DEFAULT 0,
		completion_tokens      INTEGER NOT NULL DEFAULT 0,
		cached_prompt_tokens   INTEGER,
		estimated              INTEGER NOT NULL DEFAULT 0,
		duration_ms            INTEGER NOT NULL DEFAULT 0,
		day                    TEXT NOT NULL,
		created_at             INTEGER NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_spender ON llm_usage_events(spender_user_id, day, llm_model_id, bot_id, purpose);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_owner ON llm_usage_events(endpoint_owner_user_id, day, llm_model_id, spender_user_id, purpose);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_usage_events_day ON llm_usage_events(day, id);`,

	// Permanent UTC daily rollups per (day, spender, model, bot, purpose).
	// Strictly disjoint from llm_usage_events (rows are rolled and deleted in
	// the same transaction). Indexes serve both own-usage views and Stage 2
	// owner-of-grantees views (totals split by purpose, never bot/Pod names).
	`CREATE TABLE IF NOT EXISTS llm_usage_daily (
		day                    TEXT NOT NULL,
		spender_user_id        TEXT NOT NULL,
		endpoint_owner_user_id TEXT NOT NULL DEFAULT '',
		endpoint_id            TEXT NOT NULL DEFAULT '',
		llm_model_id           TEXT NOT NULL,
		bot_id                 TEXT NOT NULL DEFAULT '',
		purpose                TEXT NOT NULL,
		call_count             INTEGER NOT NULL DEFAULT 0,
		estimated_calls        INTEGER NOT NULL DEFAULT 0,
		prompt_tokens          INTEGER NOT NULL DEFAULT 0,
		completion_tokens      INTEGER NOT NULL DEFAULT 0,
		cached_prompt_tokens   INTEGER NOT NULL DEFAULT 0,
		cached_reported_calls  INTEGER NOT NULL DEFAULT 0,
		duration_ms            INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (day, spender_user_id, llm_model_id, bot_id, purpose)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_spender ON llm_usage_daily(spender_user_id, day, llm_model_id);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_owner ON llm_usage_daily(endpoint_owner_user_id, day, llm_model_id, spender_user_id, purpose);`,

	// Deduplication ledger for owner grant-budget notices (80% and limit),
	// keyed by (grantee, model, period_key, threshold) so each threshold alerts
	// the owner at most once per period. Stores IDs and counts only.
	`CREATE TABLE IF NOT EXISTS llm_budget_notices (
		owner_user_id   TEXT NOT NULL,
		grantee_user_id TEXT NOT NULL,
		llm_model_id    TEXT NOT NULL,
		period_key      TEXT NOT NULL,
		threshold       TEXT NOT NULL,
		tokens_used     INTEGER NOT NULL DEFAULT 0,
		token_limit     INTEGER NOT NULL DEFAULT 0,
		sent_at         INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (grantee_user_id, llm_model_id, period_key, threshold)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_llm_budget_notices_owner ON llm_budget_notices(owner_user_id, period_key);`,

	// Durable budget-exhaustion pause state per bot/task. Stores IDs, counts,
	// and UTC timestamps only (model_label is resolved at read time for the
	// viewer so private model names never leak into shared Pods or at rest).
	`CREATE TABLE IF NOT EXISTS bot_budget_pauses (
		bot_id        TEXT PRIMARY KEY REFERENCES bots(id) ON DELETE CASCADE,
		pod_id        TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		spender_id    TEXT NOT NULL DEFAULT '',
		llm_model_id  TEXT NOT NULL,
		purpose       TEXT NOT NULL DEFAULT '',
		pause_reason  TEXT NOT NULL DEFAULT '',
		budget_period TEXT NOT NULL DEFAULT '',
		token_limit   INTEGER NOT NULL DEFAULT 0,
		tokens_used   INTEGER NOT NULL DEFAULT 0,
		reset_at      INTEGER NOT NULL DEFAULT 0,
		paused_at     INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_bot_budget_pauses_grant ON bot_budget_pauses(spender_id, llm_model_id);`,
	`CREATE INDEX IF NOT EXISTS idx_bot_budget_pauses_pod ON bot_budget_pauses(pod_id);`,
	`CREATE INDEX IF NOT EXISTS idx_bot_budget_pauses_reset ON bot_budget_pauses(reset_at);`,

	// Durable single-use bash/monitor command approval records.
	// payload_json is sealed under the Pod DEK on encrypted Pods; status,
	// command_sha256, created_at, expires_at, decided_at remain plaintext for
	// lock-safe expiry sweeps, Pod-level pending counts, and atomic claims.
	`CREATE TABLE IF NOT EXISTS bash_approvals (
		id             TEXT PRIMARY KEY,
		pod_id         TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		bot_id         TEXT NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
		tool_call_id   TEXT NOT NULL DEFAULT '',
		status         TEXT NOT NULL DEFAULT 'pending',
		command_sha256 TEXT NOT NULL DEFAULT '',
		payload_json   TEXT NOT NULL DEFAULT '{}',
		decided_by     TEXT NOT NULL DEFAULT '',
		decided_at     INTEGER NOT NULL DEFAULT 0,
		expires_at     INTEGER NOT NULL DEFAULT 0,
		created_at     INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_bash_approvals_bot_status ON bash_approvals(bot_id, status, created_at);`,
	`CREATE INDEX IF NOT EXISTS idx_bash_approvals_pod_status ON bash_approvals(pod_id, status);`,
	`CREATE INDEX IF NOT EXISTS idx_bash_approvals_pending_exp ON bash_approvals(status, expires_at) WHERE status = 'pending';`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_bash_approvals_one_pending_per_bot ON bash_approvals(bot_id) WHERE status = 'pending';`,

	// A Pod's start-up files in bash approval mode "all": per file the content
	// the owner last approved (pin_*) and at most one approval, open or denied
	// (ask_*). pin_json and ask_json (hash and content) are sealed under the
	// Pod DEK on encrypted Pods; the rest is plaintext so a locked Pod's
	// pending approvals can be counted.
	`CREATE TABLE IF NOT EXISTS pod_boot_files (
		pod_id        TEXT NOT NULL REFERENCES pods(id) ON DELETE CASCADE,
		kind          TEXT NOT NULL,
		pin_json      TEXT NOT NULL DEFAULT '',
		pinned_by     TEXT NOT NULL DEFAULT '',
		pinned_at     INTEGER NOT NULL DEFAULT 0,
		ask_id        TEXT NOT NULL DEFAULT '',
		ask_status    TEXT NOT NULL DEFAULT '',
		ask_json      TEXT NOT NULL DEFAULT '',
		ask_problem   TEXT NOT NULL DEFAULT '',
		ask_container TEXT NOT NULL DEFAULT '',
		ask_at        INTEGER NOT NULL DEFAULT 0,
		decided_by    TEXT NOT NULL DEFAULT '',
		decided_at    INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (pod_id, kind)
	);`,
}
