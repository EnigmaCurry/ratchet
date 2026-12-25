package model

// LLMEndpointChange names the settings of an endpoint that a request changes, like
// PodChange those of a Pod: by a pointer to each new value; nil leaves what is stored.
type LLMEndpointChange struct {
	Name          *string
	APIType       *string
	BaseURL       *string
	APIKey        *SealedAPIKey  // empty: none
	Headers       *SealedHeaders // empty: none
	MaxConcurrent *int
	Enabled       *bool
}

// SealedAPIKey is an endpoint's key, encrypted, with what may be shown of it.
type SealedAPIKey struct{ Enc, Hint string }

// SealedHeaders are an endpoint's headers, encrypted, with their names.
type SealedHeaders struct {
	Enc   string
	Names []string
}

// LLMModelChange names the settings of a model that a request changes, like
// LLMEndpointChange those of an endpoint.
type LLMModelChange struct {
	ModelID                *string
	DisplayName            *string // empty: the model ID
	ContextWindow          *int
	MaxTokens              *int
	SupportsTools          *bool
	SupportsVision         *bool
	DefaultReasoningEffort *string
	Enabled                *bool
}
