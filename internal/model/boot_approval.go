package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

// What a Pod starts by itself when its container boots. In bash approval mode
// "all" each of these runs only with content the Pod owner approved.
const (
	BootFileBootstrap = "bootstrap" // /workspace/etc/bootstrap.sh
	BootFileServices  = "services"  // the autostart services of /workspace/etc/services.toml
)

// MaxBootFileBytes is the largest start-up file that can be approved (and so
// run in mode "all"): one a person can still read, and the size limit of
// services.toml.
const MaxBootFileBytes = 64 << 10

// Why a start-up file was not run (BootHeld.State).
const (
	BootHeldPending = "pending" // waits for the owner's approval
	BootHeldDenied  = "denied"  // the owner refused this content
	BootHeldProblem = "problem" // cannot be approved (Detail says why)
	BootHeldFailed  = "failed"  // approved, but running it then failed
)

// Errors of DecidePodBootAsk.
var (
	ErrBootAskNotOpen      = errors.New("this startup approval is no longer open")
	ErrBootAskHashMismatch = errors.New("the startup file is not the one that was shown")
)

// BootFilePath returns the path of a start-up file in the Pod.
func BootFilePath(kind string) string {
	if kind == BootFileServices {
		return "/workspace/etc/services.toml"
	}
	return "/workspace/etc/bootstrap.sh"
}

// BootFile is a start-up file as read once from a Pod. The bytes in Content
// are the ones that are hashed, shown, and run.
type BootFile struct {
	Kind    string
	Content []byte
	// Runs is false for a file that would start nothing: absent, not
	// executable, or without a (valid) autostart service.
	Runs bool
	// Problem says why the file can be neither shown nor approved.
	Problem string
}

// SHA256 returns the hex SHA-256 of the content.
func (f BootFile) SHA256() string {
	sum := sha256.Sum256(f.Content)
	return hex.EncodeToString(sum[:])
}

// BootVerdict says whether a start-up file may run now.
type BootVerdict struct {
	Run  bool
	Held string // BootHeld* when a file that would run may not
	// Asked is set when this check opened a new approval; Changed when it
	// opened, replaced or dropped one.
	Asked   bool
	Changed bool
}

// BootHeld is a start-up file that did not run in the current container.
type BootHeld struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	State  string `json:"state"`            // BootHeld*
	Detail string `json:"detail,omitempty"` // server text only, nothing from the Pod
}

// PodBootAsk is a start-up file waiting for the owner, or denied by them. One
// that cannot be approved (BootHeldProblem) has a Problem and no ID or content.
type PodBootAsk struct {
	ID          string
	PodID       string
	Kind        string
	Status      string // BootHeldPending | BootHeldDenied | BootHeldProblem
	Problem     string
	Content     []byte
	SHA256      string
	ContainerID string // the container that did not run it, "" for none
	CreatedAt   time.Time
	DecidedBy   string
	DecidedAt   *time.Time
}

// PodBootPin is the last content of a start-up file that the owner approved.
type PodBootPin struct {
	Kind     string
	Content  []byte
	SHA256   string
	PinnedBy string
	PinnedAt time.Time
}

// PodBootStore keeps a Pod's approved start-up files and open approvals.
// Methods that touch file contents fail with ErrPodLocked on a locked Pod.
type PodBootStore interface {
	// CheckPodBootFile compares f, read in containerID, with the approved
	// content, and opens an approval when it is new.
	CheckPodBootFile(ctx context.Context, podID, containerID string, f BootFile, now time.Time) (BootVerdict, error)
	// ApprovedPodBootContent returns the approved content of one kind of
	// file, nil for none.
	ApprovedPodBootContent(ctx context.Context, podID, kind string) ([]byte, error)
	// ClearPodBootFiles drops what is approved and all open approvals.
	ClearPodBootFiles(ctx context.Context, podID string) error
	ListPodBootFiles(ctx context.Context, podID string) ([]PodBootAsk, []PodBootPin, error)
	// DecidePodBootAsk approves or denies one approval. sha256 must be the
	// hash of the content that was shown.
	DecidePodBootAsk(ctx context.Context, podID, askID, sha256 string, approve bool, by string, now time.Time) (PodBootAsk, error)
	// CountPendingPodBootAsks counts, by Pod, the files that need the owner:
	// those that wait for approval and those that cannot be approved.
	CountPendingPodBootAsks(ctx context.Context) (map[string]int, error)
	// HeldPodBootFiles lists the files that containerID did not run. It needs
	// no key: it also answers for a locked Pod.
	HeldPodBootFiles(ctx context.Context, podID, containerID string) ([]BootHeld, error)
}

// PodBootFilesResponse is returned by GET /api/pods/{podID}/boot-approvals.
type PodBootFilesResponse struct {
	Approvals []PodBootApproval `json:"approvals"`
	Pinned    []PodBootPinned   `json:"pinned"`
	// Problems are files that can never run in mode "all" as they are.
	Problems []PodBootProblem `json:"problems"`
}

// PodBootProblem is a start-up file that cannot be approved.
type PodBootProblem struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Detail string `json:"detail"` // server text only, nothing from the Pod
}

// PodBootText is a start-up file's content as text. NotText is set when it is
// not valid UTF-8 (see PodBootApproval.Escaped).
type PodBootText struct {
	SHA256  string `json:"sha256"`
	Text    string `json:"text"`
	NotText bool   `json:"not_text,omitempty"`
}

// PodBootApproval is one approval card. Text, old text and services come from
// the Pod and are untrusted.
type PodBootApproval struct {
	ID        string       `json:"id"`
	Kind      string       `json:"kind"`
	Path      string       `json:"path"`
	Status    string       `json:"status"`
	New       PodBootText  `json:"new"`
	Old       *PodBootText `json:"old,omitempty"` // nil: nothing was approved before
	CreatedAt time.Time    `json:"created_at"`
	DecidedBy string       `json:"decided_by,omitempty"`
	DecidedAt *time.Time   `json:"decided_at,omitempty"`
	// InUse is set when the file was there when mode "all" was turned on:
	// what it had started keeps running until the next Pod start.
	InUse bool `json:"in_use,omitempty"`
	// Runs says when the file runs if it is approved now: "now", or
	// "next_start" (see PodBootDecisionResponse).
	Runs string `json:"runs"`
	// Escaped is set when a content is not text: then in both contents a
	// backslash is written as \\ and such a byte as \xNN, so no two different
	// contents read the same.
	Escaped bool `json:"escaped,omitempty"`
	// Services are the services as Ratchet reads the file.
	Services []PodBootService `json:"services,omitempty"`
}

// PodBootService is one service of a services.toml to approve.
type PodBootService struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Cwd     string `json:"cwd"`
	Env     string `json:"env,omitempty"`
	Restart string `json:"restart,omitempty"`
	// Autostart is false for a service that only a person or a bot starts.
	Autostart bool `json:"autostart"`
}

// PodBootPinned is one approved start-up file.
type PodBootPinned struct {
	Kind     string    `json:"kind"`
	Path     string    `json:"path"`
	SHA256   string    `json:"sha256"`
	PinnedBy string    `json:"pinned_by"`
	PinnedAt time.Time `json:"pinned_at"`
}

// PodBootDecisionRequest is posted to POST /api/pods/{podID}/boot-approvals/{askID}.
type PodBootDecisionRequest struct {
	Decision string `json:"decision"` // "approve" | "deny"
	SHA256   string `json:"sha256"`   // the content that was shown
}

// PodBootDecisionResponse answers it.
type PodBootDecisionResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"` // "approved" | "denied"
	// Runs says when an approved file runs: "now", or "next_start" when the
	// container that did not run it is gone.
	Runs string `json:"runs,omitempty"`
}
