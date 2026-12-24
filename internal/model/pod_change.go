package model

// PodChange names the settings of a Pod that a request changes, by a pointer to each new
// value; nil leaves what is stored. The settings whose value can itself be nil are pointers
// to a pointer: one to nil removes the stored value.
//
// A writer names only what it was asked to change. What it read of the others can be old by
// the time it writes, and would undo what someone else has stored since.
type PodChange struct {
	DisplayName *string
	// SandboxImage records SandboxImageSetBy (nil: nobody) with it. The image that the Pod
	// has already is no change, and keeps who set it. SandboxImageSetBy alone approves the
	// image that is there.
	SandboxImage            *string
	SandboxImageSetBy       *string
	ExtraPackages           *[]string
	EgressPolicy            **PodEgressPolicy
	BashApprovalPolicy      **PodBashApprovalPolicy
	Env                     *map[string]string
	DisabledSkills          *[]string
	Privileged              *bool
	AllowPrivilegedMessages *bool
	AllowedPrivilegedPods   *[]string
	IdleReapSeconds         *int
	CPULimit                *float64
	MemoryLimitMB           *int64
	SSHEnabled              *bool
	SpeechEnabled           *bool
	AutoLockSeconds         *int
	SortOrder               *int
}
