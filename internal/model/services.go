package model

import "context"

// WebSearcher queries SearXNG when configured.
type WebSearcher interface {
	Enabled() bool
	Search(ctx context.Context, query, categories, timeRange string, limit int) ([]SearchResult, error)
}

// WebFetcher fetches HTTP(S) URLs and extracts Markdown/text/raw content.
type WebFetcher interface {
	Fetch(ctx context.Context, rawURL, format string, maxChars, offset int) (FetchResult, error)
}

// SkillManager discovers layered SKILL.md files and manages Git skill repositories.
type SkillManager interface {
	ResolveForBot(ctx context.Context, pod Pod, bot Bot) ([]SkillMeta, error)
	ListAll(ctx context.Context, pod *Pod, bot *Bot) ([]SkillMeta, error)
	FormatSkillsIndex(skills []SkillMeta) string
	InstallFromGit(ctx context.Context, req InstallSkillRequest, pod *Pod) (SkillSource, error)
	UpdateSource(ctx context.Context, sourceID string) (SkillSource, error)
	RemoveSource(ctx context.Context, sourceID string) error
}

// BlobSpiller implements Tier 1 Pod-scoped >12 KB output spilling and ACL-checked reads.
type BlobSpiller interface {
	MaybeSpill(podID, output string) (inlineText string, blobID string, err error)
	ReadBlob(podID, blobID string, startLine, endLine int) (string, error)
}

// ContextCompactor implements Tier 2 75% -> 35% watermark compaction and KV-stable prompt assembly.
type ContextCompactor interface {
	EstimateTokens(text string) int
	ShouldCompact(bot Bot, checkpoint *Checkpoint, recent []Message, systemPrefix string) bool
	Compact(ctx context.Context, pod Pod, bot Bot, systemPrefix string) (*Checkpoint, error)
	BuildPromptMessages(systemPrefix string, checkpoint *Checkpoint, recent []Message) []ChatMessage
}

// EventBroadcaster publishes live SSE events to connected UI subscribers.
type EventBroadcaster interface {
	Publish(ev SSEEvent)
	Subscribe() (ch <-chan SSEEvent, unsubscribe func())
}
