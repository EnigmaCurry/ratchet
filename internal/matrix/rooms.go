package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

func isStatus(err error, statuses ...int) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	for _, s := range statuses {
		if ae.Status == s {
			return true
		}
	}
	return false
}

func roomPath(roomID string, rest string) string {
	return "/_matrix/client/v3/rooms/" + url.PathEscape(roomID) + rest
}

// Register creates one of the appservice's users. It succeeds when the user
// already exists.
func (c *Client) Register(ctx context.Context, localpart string) error {
	err := c.do(ctx, http.MethodPost, "/_matrix/client/v3/register", "", nil, map[string]any{
		"type":          "m.login.application_service",
		"username":      localpart,
		"inhibit_login": true,
	}, nil)
	if ErrCode(err) == "M_USER_IN_USE" {
		return nil
	}
	return err
}

// SetDisplayName sets a user's own display name.
func (c *Client) SetDisplayName(ctx context.Context, userID, name string) error {
	return c.do(ctx, http.MethodPut, "/_matrix/client/v3/profile/"+url.PathEscape(userID)+"/displayname", userID, nil,
		map[string]string{"displayname": name}, nil)
}

// SetAvatar sets a user's own avatar to an mxc:// URI.
func (c *Client) SetAvatar(ctx context.Context, userID, mxc string) error {
	return c.do(ctx, http.MethodPut, "/_matrix/client/v3/profile/"+url.PathEscape(userID)+"/avatar_url", userID, nil,
		map[string]string{"avatar_url": mxc}, nil)
}

// Upload stores a media file and returns its mxc:// URI.
func (c *Client) Upload(ctx context.Context, asUser, filename, contentType string, data []byte) (string, error) {
	var out struct {
		URI string `json:"content_uri"`
	}
	err := c.send(ctx, http.MethodPost, "/_matrix/media/v3/upload", asUser, url.Values{"filename": {filename}}, contentType, bytes.NewReader(data), &out)
	return out.URI, err
}

type stateEvent struct {
	Type     string `json:"type"`
	StateKey string `json:"state_key"`
	Content  any    `json:"content"`
}

type createRoomOptions struct {
	Name, Topic string
	Alias       string // localpart; may be empty
	Invite      string // user ID
	Space       bool
	Direct      bool
	State       []stateEvent
}

// CreateRoom creates a private, unfederated room owned by asUser. If the alias
// is taken (an earlier attempt was interrupted), it returns that room.
func (c *Client) CreateRoom(ctx context.Context, asUser, serverName string, o createRoomOptions) (string, error) {
	creation := map[string]any{"m.federate": false}
	eventsDefault := 0
	if o.Space {
		creation["type"] = "m.space"
		eventsDefault = 100
	}
	req := map[string]any{
		"preset":           "private_chat",
		"visibility":       "private",
		"name":             o.Name,
		"topic":            o.Topic,
		"invite":           []string{o.Invite},
		"is_direct":        o.Direct,
		"creation_content": creation,
		"initial_state": append([]stateEvent{
			{Type: "m.room.history_visibility", Content: map[string]string{"history_visibility": "invited"}},
			{Type: "m.room.guest_access", Content: map[string]string{"guest_access": "forbidden"}},
		}, o.State...),
		// "users" is left to the homeserver: from room version 12 on, naming
		// the creator there is an error.
		"power_level_content_override": map[string]any{
			"users_default": 0, "events_default": eventsDefault, "state_default": 100,
			"invite": 100, "kick": 100, "ban": 100, "redact": 100,
		},
	}
	if o.Alias != "" {
		req["room_alias_name"] = o.Alias
	}
	var out struct {
		RoomID string `json:"room_id"`
	}
	err := c.do(ctx, http.MethodPost, "/_matrix/client/v3/createRoom", asUser, nil, req, &out)
	if o.Alias != "" && ErrCode(err) == "M_ROOM_IN_USE" {
		alias := "#" + o.Alias + ":" + serverName
		if err := c.do(ctx, http.MethodGet, "/_matrix/client/v3/directory/room/"+url.PathEscape(alias), asUser, nil, nil, &out); err != nil {
			return "", err
		}
		joined, verr := c.verifyAdoptedRoom(ctx, out.RoomID, asUser, o)
		if verr != nil {
			return "", verr
		}
		if joined {
			return out.RoomID, c.EnsureInvited(ctx, out.RoomID, asUser, o.Invite)
		}
		// Alias points to a room asUser is no longer in (e.g. left after an
		// earlier failed DeleteAlias). Clear the stale alias and retry once.
		derr := c.DeleteAlias(ctx, asUser, alias)
		if isStatus(derr, http.StatusForbidden) && c.id != "" {
			bridgeBot := "@" + c.id + ":" + serverName
			if bridgeBot != asUser {
				derr = c.DeleteAlias(ctx, bridgeBot, alias)
			}
		}
		if derr != nil && !isStatus(derr, http.StatusNotFound) {
			return "", errRoomNotOwned
		}
		out.RoomID = ""
		err = c.do(ctx, http.MethodPost, "/_matrix/client/v3/createRoom", asUser, nil, req, &out)
	}
	if err == nil && out.RoomID == "" {
		err = errors.New("homeserver returned no room ID")
	}
	return out.RoomID, err
}

type roomStateEvent struct {
	Type     string          `json:"type"`
	StateKey string          `json:"state_key"`
	Sender   string          `json:"sender"`
	Content  json.RawMessage `json:"content"`
}

// verifyAdoptedRoom confirms an existing room resolved from a colliding alias
// was created by asUser with the bridge's expected security invariants
// (unfederated, invite-only, matching Space/room type, and no unexpected
// members).
//
// Return values:
//   - (true, nil):  asUser created the room, is still joined, and all invariants
//                   hold — safe to adopt.
//   - (false, nil): asUser created the room (unfederated, matching type) and
//                   has already left it — safe to clear the stale alias and
//                   create a fresh room.
//   - (_, err):     refuse to adopt and refuse to delete the alias (e.g. room
//                   not created by asUser, inaccessible/403, or unsafe state).
func (c *Client) verifyAdoptedRoom(ctx context.Context, roomID, asUser string, o createRoomOptions) (bool, error) {
	var state []roomStateEvent
	err := c.do(ctx, http.MethodGet, roomPath(roomID, "/state"), asUser, nil, nil, &state)
	if isStatus(err, http.StatusForbidden, http.StatusNotFound) {
		return false, errRoomNotOwned
	}
	if err != nil {
		return false, err
	}
	var sawCreate, createdByUs, sawJoinRules, inviteOnly, asUserJoined, unexpectedMember bool
	for _, ev := range state {
		switch ev.Type {
		case "m.room.create":
			sawCreate = true
			var cc struct {
				Federate *bool  `json:"m.federate"`
				Creator  string `json:"creator"`
				Type     string `json:"type"`
			}
			if json.Unmarshal(ev.Content, &cc) == nil &&
				(ev.Sender != "" || cc.Creator != "") &&
				(ev.Sender == "" || ev.Sender == asUser) &&
				(cc.Creator == "" || cc.Creator == asUser) &&
				cc.Federate != nil && !*cc.Federate &&
				o.Space == (cc.Type == "m.space") {
				createdByUs = true
			}
		case "m.room.join_rules":
			sawJoinRules = true
			var jr struct {
				JoinRule string `json:"join_rule"`
			}
			if json.Unmarshal(ev.Content, &jr) == nil && jr.JoinRule == "invite" {
				inviteOnly = true
			}
		case "m.room.member":
			var m struct {
				Membership string `json:"membership"`
			}
			if json.Unmarshal(ev.Content, &m) != nil {
				continue
			}
			if ev.StateKey == asUser && m.Membership == "join" {
				asUserJoined = true
			}
			if (m.Membership == "join" || m.Membership == "invite") && ev.StateKey != asUser && ev.StateKey != o.Invite {
				unexpectedMember = true
			}
		}
	}
	// Never adopt or delete the alias of a room the bridge did not create.
	if !sawCreate || !createdByUs {
		return false, errRoomNotOwned
	}
	// When asUser already left our own room (e.g. historical Synapse state
	// snapshot), allow stale-alias recovery even if another member still
	// appears in the snapshot.
	if !asUserJoined {
		return false, nil
	}
	if !sawJoinRules || !inviteOnly || unexpectedMember {
		return true, errRoomNotOwned
	}
	return true, nil
}

// IsEncrypted reports whether a room has end-to-end encryption switched on.
func (c *Client) IsEncrypted(ctx context.Context, roomID, asUser string) (bool, error) {
	err := c.do(ctx, http.MethodGet, roomPath(roomID, "/state/m.room.encryption/"), asUser, nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return false, nil
	}
	return err == nil, err
}

// SetState sends a state event.
func (c *Client) SetState(ctx context.Context, roomID, asUser, evType, stateKey string, content any) error {
	return c.do(ctx, http.MethodPut, roomPath(roomID, "/state/"+url.PathEscape(evType)+"/"+url.PathEscape(stateKey)), asUser, nil, content, nil)
}

// Membership returns userID's membership state in roomID ("join", "invite",
// "leave", "ban"), or "" when the user has never had a membership event there.
func (c *Client) Membership(ctx context.Context, roomID, asUser, userID string) (string, error) {
	var member struct {
		Membership string `json:"membership"`
	}
	err := c.do(ctx, http.MethodGet, roomPath(roomID, "/state/m.room.member/"+url.PathEscape(userID)), asUser, nil, nil, &member)
	if isStatus(err, http.StatusNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return member.Membership, nil
}

// EnsureInvited invites mxid unless they are already invited or joined.
func (c *Client) EnsureInvited(ctx context.Context, roomID, asUser, mxid string) error {
	membership, err := c.Membership(ctx, roomID, asUser, mxid)
	if err != nil {
		return err
	}
	if membership == "join" || membership == "invite" {
		return nil
	}
	return c.do(ctx, http.MethodPost, roomPath(roomID, "/invite"), asUser, nil, map[string]string{"user_id": mxid}, nil)
}

// Kick removes mxid from a room.
func (c *Client) Kick(ctx context.Context, roomID, asUser, mxid, reason string) error {
	return c.do(ctx, http.MethodPost, roomPath(roomID, "/kick"), asUser, nil, map[string]string{"user_id": mxid, "reason": reason}, nil)
}

// Leave makes asUser leave a room.
func (c *Client) Leave(ctx context.Context, roomID, asUser string) error {
	return c.do(ctx, http.MethodPost, roomPath(roomID, "/leave"), asUser, nil, struct{}{}, nil)
}

// DeleteAlias removes a room alias.
func (c *Client) DeleteAlias(ctx context.Context, asUser, alias string) error {
	return c.do(ctx, http.MethodDelete, "/_matrix/client/v3/directory/room/"+url.PathEscape(alias), asUser, nil, nil, nil)
}

// SendMessage posts an m.room.message. Repeating a txnID does not post twice.
func (c *Client) SendMessage(ctx context.Context, roomID, asUser, txnID string, content messageContent) error {
	return c.do(ctx, http.MethodPut, roomPath(roomID, "/send/m.room.message/"+url.PathEscape(txnID)), asUser, nil, content, nil)
}

// MarkRead sends a read receipt.
func (c *Client) MarkRead(ctx context.Context, roomID, asUser, eventID string) error {
	return c.do(ctx, http.MethodPost, roomPath(roomID, "/receipt/m.read/"+url.PathEscape(eventID)), asUser, nil, struct{}{}, nil)
}

// SetTyping shows or clears a user's typing indicator.
func (c *Client) SetTyping(ctx context.Context, roomID, asUser string, typing bool, timeout time.Duration) error {
	body := map[string]any{"typing": typing}
	if typing {
		body["timeout"] = timeout.Milliseconds()
	}
	return c.do(ctx, http.MethodPut, roomPath(roomID, "/typing/"+url.PathEscape(asUser)), asUser, nil, body, nil)
}
