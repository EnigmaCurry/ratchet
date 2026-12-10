package model

// MeResponse is returned by GET /api/me.
type MeResponse struct {
	User           string `json:"user"`
	SearXNGEnabled bool   `json:"searxng_enabled"`
	DefaultModel   string `json:"default_model"`
	LLMBaseURL     string `json:"llm_base_url"`
	MaxBotHops     int    `json:"max_bot_hops"`
}

// PodWithDetails bundles a Pod with its bots and live VM status for GET /api/pods.
type PodWithDetails struct {
	Pod
	VMStatus PodVMStatus `json:"vm_status"`
	Bots     []Bot       `json:"bots"`
}

// ThreadResponse is returned by GET /api/bots/{botID}/messages.
type ThreadResponse struct {
	Messages     []Message      `json:"messages"`
	Checkpoints  []Checkpoint   `json:"checkpoints"`
	PausedEvents []MailboxEvent `json:"paused_events"`
}

// SendMessageRequest is posted to POST /api/bots/{botID}/messages.
type SendMessageRequest struct {
	Content string `json:"content"`
}

// SkillsListResponse is returned by GET /api/skills.
type SkillsListResponse struct {
	Skills  []SkillMeta   `json:"skills"`
	Sources []SkillSource `json:"sources"`
}

// InstallSkillRequest is posted to POST /api/skills/install.
type InstallSkillRequest struct {
	Scope   string `json:"scope"` // global | pod
	PodID   string `json:"pod_id,omitempty"`
	RepoURL string `json:"repo_url"`
	Ref     string `json:"ref,omitempty"`
}
