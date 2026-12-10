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

// InterviewPrompt is stored as the JSON Content of an EventInterviewPrompt
// (role="tool") message when a bot calls ask_questions / interview.
type InterviewPrompt struct {
	ID        string              `json:"id"`
	Title     string              `json:"title,omitempty"`
	Questions []InterviewQuestion `json:"questions"`
}

// InterviewQuestion describes one multiple-choice or free-text interview step.
type InterviewQuestion struct {
	ID          string   `json:"id"`
	Header      string   `json:"header,omitempty"`
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"`
	AllowOther  bool     `json:"allow_other"`
	Placeholder string   `json:"placeholder,omitempty"`
}

// InterviewAnswer captures the user's answer to a single InterviewQuestion.
type InterviewAnswer struct {
	QuestionID string   `json:"question_id"`
	Header     string   `json:"header,omitempty"`
	Question   string   `json:"question,omitempty"`
	Selected   []string `json:"selected,omitempty"`
	Other      string   `json:"other,omitempty"`
}

// InterviewReplyRequest is posted to POST /api/bots/{botID}/interview-reply.
type InterviewReplyRequest struct {
	InterviewID string            `json:"interview_id"`
	Title       string            `json:"title,omitempty"`
	Answers     []InterviewAnswer `json:"answers"`
	Notes       string            `json:"notes,omitempty"`
	Skipped     bool              `json:"skipped,omitempty"`
}

// UploadMediaRequest is posted to POST /api/pods/{podID}/media (sketches,
// annotations, or pasted/uploaded images).
type UploadMediaRequest struct {
	Filename string `json:"filename"`
	DataURL  string `json:"data_url"` // data:image/<ext>;base64,<payload>
}

// UploadMediaResponse is returned by POST /api/pods/{podID}/media.
type UploadMediaResponse struct {
	Filename      string `json:"filename"`
	URL           string `json:"url"`
	WorkspacePath string `json:"workspace_path"`
	Markdown      string `json:"markdown"`
}
