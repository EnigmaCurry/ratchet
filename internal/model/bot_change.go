package model

// BotChange names the settings of a bot that a request changes, like PodChange those of a
// Pod: by a pointer to each new value; nil leaves what is stored.
type BotChange struct {
	Name                   *string // renames its tasks too
	DisplayName            *string
	Description            *string
	SystemPrompt           *string
	Model                  *string
	VisionModel            *string
	LLMModelID             *string
	VisionLLMModelID       *string
	TaskLLMModelID         *string
	TaskShareParentContext *bool
	ReasoningEffort        *string
	Temperature            *float64
	TTSEnabled             *bool
	TTSVoice               *string
	TTSStyle               *string
	TTSStylePrompt         *string
	AvatarHead             *string
	AvatarConfig           *string
	ContextWindow          *int
	DefaultCwd             *string
	Env                    *map[string]string
	DisabledSkills         *[]string
	State                  *string
	Archived               *bool // of its tasks too; see Bot.ArchiveNotes
	SortOrder              *int
	DisableAutoTasks       *bool
}
