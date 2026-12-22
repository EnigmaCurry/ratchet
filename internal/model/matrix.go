package model

import "time"

// Matrix bridge records (docs/matrix-bridge.md).

// MatrixLink is a Ratchet user's verified Matrix account.
type MatrixLink struct {
	UserID     string
	MXID       string
	DMRoomID   string // direct room with the bridge bot
	VerifiedAt time.Time
}

// MatrixLinkCode is a pending request to link a Matrix account.
type MatrixLinkCode struct {
	UserID    string
	MXID      string
	DMRoomID  string
	CodeHash  string
	Attempts  int
	ExpiresAt time.Time
}

// MatrixPod is a Pod's opt-in and its Space.
type MatrixPod struct {
	PodID       string
	Enabled     bool
	SpaceRoomID string
	MXID        string // account invited to the Space
	SyncedName  string // name last sent to the homeserver
	LastError   string
}

// Matrix room states.
const (
	MatrixRoomActive   = "active"   // messages flow
	MatrixRoomIdle     = "idle"     // switched off, or the bot is archived
	MatrixRoomLeft     = "left"     // the owner left; waits for a re-invite
	MatrixRoomUnusable = "unusable" // cannot be bridged (the homeserver encrypted it)
)

// MatrixRoom is one bot's room.
type MatrixRoom struct {
	BotID          string
	RoomID         string
	MXID           string // account invited to the room
	State          string
	BridgeFrom     time.Time // Matrix events older than this are never delivered
	LastBridgedSeq int64     // newest message already posted to Matrix
	SyncedName     string
	SyncedAvatar   string
	LastError      string
}

// Kinds of MatrixCleanup.
const (
	MatrixCleanupBot = "bot" // a bot's room; RefID is the bot ID
	MatrixCleanupPod = "pod" // a Pod's Space; RefID is the Pod ID
	MatrixCleanupDM  = "dm"  // a direct room with the bridge bot
)

// MatrixCleanup is a room the bridge still has to leave.
type MatrixCleanup struct {
	RoomID string
	Kind   string
	RefID  string
	MXID   string
}
