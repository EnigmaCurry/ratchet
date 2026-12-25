package model

// UserSettingsChange names the account settings that a request changes, like PodChange the
// settings of a Pod: by a pointer to each new value; nil leaves what is stored. The default
// models have their own methods, such as SetUserDefaultLLMModel.
type UserSettingsChange struct {
	ImageBaseURL          *string
	ImageAPIKey           *string // empty: none
	ImageModel            *string
	TTSPronunciationsJSON *string
	PushPrefsJSON         *string
}
