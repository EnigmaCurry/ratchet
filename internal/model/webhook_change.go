package model

// WebhookChange names the settings of a webhook that a request changes, like PodChange
// those of a Pod: by a pointer to each new value; nil leaves what is stored.
type WebhookChange struct {
	Slug           *string
	TargetBotID    *string
	SecretMode     *string
	SecretValue    *string
	PromptTemplate *string
	Enabled        *bool
}
