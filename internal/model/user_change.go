package model

// UserChange names the settings of a user that a request changes, like PodChange those of a
// Pod: by a pointer to each new value; nil leaves what is stored.
type UserChange struct {
	Username                 *string
	DisplayName              *string // empty: the username
	Email                    *string
	Role                     *string
	Disabled                 *bool
	AllowPrivateLLMEndpoints *bool
	MaxPods                  *int
	MaxRunningPods           *int
	MaxTotalCPUs             *float64
	MaxTotalMemoryMB         *int64
}
