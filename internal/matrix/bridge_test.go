package matrix

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const me = "@me:example.com"

// fakeHS is a small in-memory homeserver.
type fakeHS struct {
	*httptest.Server
	mu        sync.Mutex
	users     map[string]bool
	rooms     map[string]*fakeRoom
	aliases   map[string]string
	txns      map[string]bool
	names     map[string]string
	requests  int
	encrypts  bool             // encrypt new rooms by default
	fail      func(string) int // path -> status to answer with
	readCount int
	typing    map[string]bool
}

type fakeRoom struct {
	owner, name, kind, joinRule string
	members                     map[string]string
	messages                    []fakeMessage
	encrypted                   bool
	children                    map[string]bool
	create                      map[string]any
}

type fakeMessage struct {
	sender string
	messageContent
}

func newFakeHS(t *testing.T) *fakeHS {
	h := &fakeHS{users: map[string]bool{}, rooms: map[string]*fakeRoom{}, aliases: map[string]string{},
		txns: map[string]bool{}, names: map[string]string{}, typing: map[string]bool{}}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHS) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests++
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(status int, code string) { reply(status, map[string]string{"errcode": code, "error": code}) }
	if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 64) {
		fail(401, "M_UNKNOWN_TOKEN")
		return
	}
	var seg []string
	for _, s := range strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/_matrix/"), "/") {
		u, _ := url.PathUnescape(s)
		seg = append(seg, u)
	}
	path := strings.Join(seg, "/")
	if h.fail != nil {
		if s := h.fail(path); s != 0 {
			fail(s, "M_TEST")
			return
		}
	}
	as := r.URL.Query().Get("user_id")
	if as == "" {
		as = "@ratchet:example.com"
	}
	var body map[string]any
	if seg[0] != "media" {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	str := func(k string) string { s, _ := body[k].(string); return s }
	if path != "client/v3/register" && !h.users[as] {
		fail(403, "M_FORBIDDEN")
		return
	}
	switch {
	case path == "client/v3/register":
		id := "@" + str("username") + ":example.com"
		if body["inhibit_login"] != true {
			fail(400, "M_APPSERVICE_LOGIN_UNSUPPORTED")
			return
		}
		if h.users[id] {
			fail(400, "M_USER_IN_USE")
			return
		}
		h.users[id] = true
		reply(200, map[string]string{"user_id": id})
	case path == "client/v3/createRoom":
		if pl, _ := body["power_level_content_override"].(map[string]any); pl["users"] != nil {
			fail(400, "M_BAD_JSON")
			return
		}
		alias := ""
		if a := str("room_alias_name"); a != "" {
			alias = "#" + a + ":example.com"
			if h.aliases[alias] != "" {
				fail(400, "M_ROOM_IN_USE")
				return
			}
		}
		id := fmt.Sprintf("!room%d:example.com", len(h.rooms))
		room := &fakeRoom{owner: as, name: str("name"), joinRule: "invite", members: map[string]string{as: "join"}, encrypted: h.encrypts, children: map[string]bool{}, create: body}
		cc, _ := body["creation_content"].(map[string]any)
		room.kind, _ = cc["type"].(string)
		for _, inv := range body["invite"].([]any) {
			room.members[inv.(string)] = "invite"
		}
		h.rooms[id] = room
		if alias != "" {
			h.aliases[alias] = id
		}
		reply(200, map[string]string{"room_id": id})
	case strings.HasPrefix(path, "client/v3/directory/room/"):
		alias := seg[4]
		if h.aliases[alias] == "" {
			fail(404, "M_NOT_FOUND")
			return
		}
		if r.Method == "DELETE" {
			delete(h.aliases, alias)
			reply(200, struct{}{})
			return
		}
		reply(200, map[string]string{"room_id": h.aliases[alias]})
	case strings.HasPrefix(path, "client/v3/profile/"):
		if as != seg[3] {
			fail(403, "M_FORBIDDEN")
			return
		}
		if seg[4] == "displayname" {
			h.names[as] = str("displayname")
		}
		reply(200, struct{}{})
	case path == "media/v3/upload":
		reply(200, map[string]string{"content_uri": "mxc://example.com/icon"})
	case strings.HasPrefix(path, "client/v3/rooms/"):
		room := h.rooms[seg[3]]
		// Per Matrix spec, GET /state returns historical room state to a user
		// who has left the room; all other endpoints require current "join".
		isLeftStateRead := len(seg) == 5 && seg[4] == "state" && r.Method == http.MethodGet && room != nil && room.members[as] == "leave"
		if room == nil || (room.members[as] != "join" && !isLeftStateRead) {
			fail(403, "M_FORBIDDEN")
			return
		}
		switch seg[4] {
		case "state":
			if len(seg) == 5 && r.Method == http.MethodGet {
				cc, _ := room.create["creation_content"].(map[string]any)
				if cc == nil {
					cc = map[string]any{}
				}
				jr := room.joinRule
				if jr == "" {
					jr = "invite"
				}
				state := []map[string]any{
					{"type": "m.room.create", "state_key": "", "sender": room.owner, "content": cc},
					{"type": "m.room.join_rules", "state_key": "", "sender": room.owner, "content": map[string]string{"join_rule": jr}},
				}
				for uid, mem := range room.members {
					state = append(state, map[string]any{
						"type": "m.room.member", "state_key": uid, "sender": room.owner, "content": map[string]string{"membership": mem},
					})
				}
				reply(200, state)
				return
			}
			switch {
			case seg[5] == "m.room.encryption" && !room.encrypted:
				fail(404, "M_NOT_FOUND")
			case seg[5] == "m.room.member":
				if room.members[seg[6]] == "" {
					fail(404, "M_NOT_FOUND")
					return
				}
				reply(200, map[string]string{"membership": room.members[seg[6]]})
			case seg[5] == "m.space.child":
				room.children[seg[6]] = true
				reply(200, struct{}{})
			case seg[5] == "m.room.name":
				room.name = str("name")
				reply(200, struct{}{})
			default:
				reply(200, struct{}{})
			}
		case "invite":
			room.members[str("user_id")] = "invite"
			reply(200, struct{}{})
		case "kick":
			room.members[str("user_id")] = "leave"
			reply(200, struct{}{})
		case "leave":
			room.members[as] = "leave"
			reply(200, struct{}{})
		case "receipt":
			h.readCount++
			reply(200, struct{}{})
		case "typing":
			h.typing[seg[3]] = body["typing"] == true
			reply(200, struct{}{})
		case "send":
			if key := as + seg[6]; !h.txns[key] {
				h.txns[key] = true
				raw, _ := json.Marshal(body)
				m := fakeMessage{sender: as}
				_ = json.Unmarshal(raw, &m.messageContent)
				room.messages = append(room.messages, m)
			}
			reply(200, map[string]string{"event_id": "$x"})
		default:
			fail(404, "M_UNRECOGNIZED")
		}
	default:
		fail(404, "M_UNRECOGNIZED")
	}
}

func (h *fakeHS) bodies(roomID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	if room := h.rooms[roomID]; room != nil {
		for _, m := range room.messages {
			out = append(out, m.Body)
		}
	}
	return out
}

func (h *fakeHS) member(roomID, user string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rooms[roomID].members[user]
}

// fakeEngine stores messages the way the actor engine does.
type fakeEngine struct {
	st   *store.SQLiteStore
	hub  *actor.EventHub
	mu   sync.Mutex
	seen map[string]bool
	err  error
}

func (e *fakeEngine) SendUserMessageFrom(ctx context.Context, botID, sender, content, origin, requestID string) (model.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return model.Message{}, e.err
	}
	if requestID != "" && e.seen[botID+requestID] {
		return model.Message{}, nil
	}
	e.seen[botID+requestID] = true
	m, err := e.st.AppendMessage(ctx, model.Message{BotID: botID, Role: "user", EventType: model.EventUserMessage, Sender: sender, Origin: origin,
		Content: `<event type="user_message" from="me">` + strings.ReplaceAll(content, "<", "&lt;") + `</event>`})
	if err == nil {
		e.hub.Publish(model.SSEEvent{Type: "message_created", PodID: m.PodID, BotID: botID, Payload: m})
	}
	return m, err
}

type env struct {
	t      *testing.T
	hs     *fakeHS
	st     *store.SQLiteStore
	hub    *actor.EventHub
	eng    *fakeEngine
	b      *Bridge
	stop   func()
	user   model.User
	pod    model.Pod
	bot    model.Bot
	events int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &env{t: t, hs: newFakeHS(t), st: st, hub: actor.NewEventHub()}
	e.eng = &fakeEngine{st: st, hub: e.hub, seen: map[string]bool{}}
	ctx := context.Background()
	if e.user, err = st.EnsureUser(ctx, "user-1", "me", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	if e.pod, err = st.CreatePod(ctx, model.Pod{Slug: "web", DisplayName: "Web", OwnerUserID: e.user.ID}); err != nil {
		t.Fatal(err)
	}
	e.bot = e.addBot("coder", "Coder")
	e.start()
	t.Cleanup(func() { e.stop() })
	return e
}

func (e *env) addBot(name, display string) model.Bot {
	e.t.Helper()
	bot, err := e.st.CreateBot(context.Background(), model.Bot{PodID: e.pod.ID, Name: name, DisplayName: display, Model: "m"})
	if err != nil {
		e.t.Fatal(err)
	}
	return bot
}

func (e *env) start() {
	cfg := testConfig()
	cfg.MatrixHomeserverURL = e.hs.URL
	ctx, cancel := context.WithCancel(context.Background())
	e.b = New(cfg, e.st, e.eng, e.hub)
	e.b.Start(ctx)
	b := e.b
	e.stop = func() { cancel(); b.Wait() }
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	e.t.Fatalf("timed out waiting for: %s", what)
}

var codeRe = regexp.MustCompile(`[A-Z2-7]{4}-[A-Z2-7]{4}`)

func (e *env) link() {
	e.t.Helper()
	ctx := context.Background()
	if err := e.b.StartLink(ctx, e.user.ID, me); err != nil {
		e.t.Fatal(err)
	}
	pending, err := e.st.GetMatrixLinkCode(ctx, e.user.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	msgs := e.hs.bodies(pending.DMRoomID)
	if err := e.b.VerifyLink(ctx, e.user.ID, strings.ToLower(codeRe.FindString(msgs[len(msgs)-1]))); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) room() model.MatrixRoom {
	r, _ := e.st.GetMatrixRoom(context.Background(), e.bot.ID)
	return r
}

func (e *env) enable() model.MatrixRoom {
	e.t.Helper()
	if err := e.b.SetPodEnabled(context.Background(), e.pod, true); err != nil {
		e.t.Fatal(err)
	}
	e.eventually("room active", func() bool { return e.room().State == model.MatrixRoomActive })
	return e.room()
}

func (e *env) say(m model.Message) model.Message {
	e.t.Helper()
	m.BotID = e.bot.ID
	saved, err := e.st.AppendMessage(context.Background(), m)
	if err != nil {
		e.t.Fatal(err)
	}
	e.hub.Publish(model.SSEEvent{Type: "message_created", PodID: e.pod.ID, BotID: e.bot.ID, Payload: saved})
	return saved
}

func (e *env) reply(text string) {
	e.t.Helper()
	e.say(model.Message{Role: "assistant", EventType: model.EventAssistant, Content: text})
}

func (e *env) event(sender, text string) Event {
	e.events++
	raw, _ := json.Marshal(map[string]string{"msgtype": "m.text", "body": text})
	return Event{ID: fmt.Sprintf("$ev%d", e.events), Type: "m.room.message", RoomID: e.room().RoomID, Sender: sender, Timestamp: time.Now().UnixMilli(), Content: raw}
}

func (e *env) handle(evs ...Event) {
	e.t.Helper()
	if err := e.b.HandleEvents(context.Background(), evs); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) prompts() []string {
	msgs, _ := e.st.ListMessages(context.Background(), e.bot.ID, 0, 1000)
	var out []string
	for _, m := range msgs {
		if m.Origin == model.MessageOriginMatrix {
			out = append(out, unwrapEnvelope(m.Content))
		}
	}
	return out
}

func (e *env) posted() string { return strings.Join(e.hs.bodies(e.room().RoomID), "|") }

func TestBridgeConversation(t *testing.T) {
	e := newEnv(t)
	e.reply("from before the bridge")
	e.link()
	room := e.enable()

	// Provisioning: a Space from the bridge bot, a room from the ghost.
	mp, _ := e.st.GetMatrixPod(context.Background(), e.pod.ID)
	e.hs.mu.Lock()
	space, chat := e.hs.rooms[mp.SpaceRoomID], e.hs.rooms[room.RoomID]
	ghost := "@ratchet_" + e.bot.ID + ":example.com"
	if space.kind != "m.space" || space.name != "Web" || !space.children[room.RoomID] || space.members[me] != "invite" {
		t.Errorf("space = %+v", space)
	}
	if chat.owner != ghost || chat.name != "Coder" || chat.members[me] != "invite" || e.hs.names[ghost] != "Coder" {
		t.Errorf("room = %+v", chat)
	}
	if cc := chat.create["creation_content"].(map[string]any); cc["m.federate"] != false {
		t.Error("rooms must not be federated")
	}
	e.hs.mu.Unlock()

	// Matrix -> Ratchet, exactly once, and not echoed.
	ev := e.event(me, "build <it>")
	e.handle(ev)
	e.handle(ev, ev)
	if got := e.prompts(); len(got) != 1 || got[0] != "build <it>" {
		t.Fatalf("prompts = %q", got)
	}
	e.eventually("read receipt", func() bool { e.hs.mu.Lock(); defer e.hs.mu.Unlock(); return e.hs.readCount > 0 })

	// Ratchet -> Matrix.
	e.say(model.Message{Role: "assistant", EventType: model.EventAssistant, Content: "calling", ToolCalls: []model.ToolCall{{ID: "1"}}})
	e.say(model.Message{Role: "tool", EventType: model.EventToolResult, Content: "secret tool output"})
	e.reply("<voice tone=\"happy\">Hi!</voice>It is **built**")
	e.say(model.Message{Role: "user", EventType: model.EventUserMessage, Content: `<event type="user_message">typed &amp; sent</event>`})
	e.eventually("messages posted", func() bool { return strings.Contains(e.posted(), "typed & sent") })
	if got, want := e.posted(), "It is **built**|You, in Ratchet:\n\ntyped & sent"; got != want {
		t.Fatalf("posted = %q, want %q", got, want)
	}
	e.hs.mu.Lock()
	first := chat.messages[0]
	e.hs.mu.Unlock()
	if first.sender != ghost || first.MsgType != "m.text" || !strings.Contains(first.FormattedBody, "<strong>built</strong>") {
		t.Fatalf("message = %+v", first)
	}
}

func TestBridgeRejectsEveryoneButTheOwner(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	other := e.event("@stranger:example.com", "rm -rf /")
	lookalike := e.event("@me:evil.example", "rm -rf /")
	elsewhere := e.event(me, "wrong room")
	elsewhere.RoomID = "!unknown:example.com"
	stale := e.event(me, "too old")
	stale.Timestamp = time.Now().Add(-time.Hour).UnixMilli()
	edit := e.event(me, "edited")
	edit.Content = json.RawMessage(`{"msgtype":"m.text","body":"* edited","m.relates_to":{"rel_type":"m.replace","event_id":"$1"}}`)
	image := e.event(me, "")
	image.Content = json.RawMessage(`{"msgtype":"m.image","body":"cat.png"}`)
	encrypted := e.event(me, "")
	encrypted.Type = "m.room.encrypted"
	redacted := e.event(me, "")
	redacted.Content = json.RawMessage(`{}`)
	e.handle(other, lookalike, elsewhere, stale, edit, image, encrypted, redacted)
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("delivered %q", got)
	}
	e.eventually("explanations", func() bool { return len(e.hs.bodies(e.room().RoomID)) == 3 })

	reply := e.event(me, "")
	reply.Content = json.RawMessage(`{"msgtype":"m.text","body":"> <@ratchet:example.com> quoted\n\nmy answer","m.relates_to":{"m.in_reply_to":{"event_id":"$1"}}}`)
	e.handle(reply)
	if got := e.prompts(); len(got) != 1 || got[0] != "my answer" {
		t.Fatalf("reply delivered as %q", got)
	}

	// A disabled account loses access at once.
	u, _ := e.st.GetUser(ctx, e.user.ID)
	u.Disabled = true
	if _, err := e.st.UpdateUserAdmin(ctx, u); err != nil {
		t.Fatal(err)
	}
	e.handle(e.event(me, "still me"))
	if got := e.prompts(); len(got) != 1 {
		t.Fatalf("disabled user delivered %q", got)
	}
}

func TestSwitchingOffDoesNotReplayButRestartCatchesUp(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// Restart: both directions catch up.
	e.stop()
	queued := e.event(me, "sent while Ratchet was down")
	e.reply("written while the bridge was down")
	e.start()
	e.handle(queued)
	e.eventually("catch-up", func() bool { return strings.Contains(e.posted(), "written while the bridge was down") })
	if got := e.prompts(); len(got) != 1 {
		t.Fatalf("prompts = %q", got)
	}

	// Pod switched off and on: nothing is replayed.
	if err := e.b.SetPodEnabled(ctx, e.pod, false); err != nil {
		t.Fatal(err)
	}
	if e.room().State != model.MatrixRoomIdle {
		t.Fatal("switching off must take effect immediately")
	}
	e.reply("private one")
	e.handle(e.event(me, "ignored"))
	e.enable()
	e.reply("public one")
	e.eventually("resumed", func() bool { return strings.Contains(e.posted(), "public one") })

	// Server setting off and on: the homeserver's queue is not replayed.
	e.stop()
	if err := e.st.SuspendMatrixRooms(ctx); err != nil {
		t.Fatal(err)
	}
	old := e.event(me, "stale prompt")
	old.Timestamp = time.Now().Add(-time.Minute).UnixMilli()
	e.reply("private two")
	e.start()
	e.eventually("active again", func() bool { return e.room().State == model.MatrixRoomActive })
	e.handle(old)
	e.reply("public two")
	e.eventually("resumed again", func() bool { return strings.Contains(e.posted(), "public two") })
	if strings.Contains(e.posted(), "private") {
		t.Fatalf("replayed: %q", e.posted())
	}
	if got := e.prompts(); len(got) != 1 {
		t.Fatalf("prompts = %q", got)
	}
}

func TestHomeserverOutageKeepsOrderAndLosesNothing(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.Contains(p, "/send/") {
			return 502
		}
		return 0
	}
	e.hs.mu.Unlock()
	e.reply("one")
	e.reply("two")
	e.eventually("error recorded", func() bool { return e.room().LastError != "" })
	e.hs.mu.Lock()
	e.hs.fail = nil
	e.hs.mu.Unlock()
	e.b.wakeNow(e.bot.ID)
	e.eventually("both posted", func() bool { return e.posted() == "one|two" })
	e.eventually("error cleared", func() bool { return e.room().LastError == "" })

	// A message the homeserver will never accept does not block the next.
	n := 0
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.Contains(p, "/send/") {
			if n++; n == 1 {
				return 413
			}
		}
		return 0
	}
	e.hs.mu.Unlock()
	e.reply("huge")
	e.reply("three")
	e.eventually("moved on", func() bool { return strings.HasSuffix(e.posted(), "|three") })
	if !strings.Contains(e.posted(), "could not be shown") {
		t.Fatalf("posted = %q", e.posted())
	}
}

func TestTemporaryInboundFailureIsRetriedThenDropped(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()
	ev := e.event(me, "hello")
	e.eng.err = errors.New("database is locked")
	if err := e.b.HandleEvents(ctx, []Event{ev}); err == nil {
		t.Fatal("a temporary failure must make the homeserver retry")
	}
	e.eng.err = nil
	e.handle(ev)
	if got := e.prompts(); len(got) != 1 {
		t.Fatalf("prompts = %q", got)
	}
	// One event that always fails transiently must not block the queue forever.
	e.eng.err = errors.New("database is locked")
	bad := e.event(me, "poison")
	tries := 0
	for e.b.HandleEvents(ctx, []Event{bad}) != nil {
		if tries++; tries > 20 {
			t.Fatal("event is retried forever")
		}
	}
	e.eventually("notice", func() bool { return strings.Contains(e.posted(), "send it again") })
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	ctx := context.Background()
	ghost := "@ratchet_" + e.bot.ID + ":example.com"

	// Rename.
	bot := e.bot
	bot.DisplayName = "Builder"
	if _, err := e.st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	e.hub.Publish(model.SSEEvent{Type: "bot_updated", BotID: bot.ID, PodID: e.pod.ID})
	e.eventually("renamed", func() bool { e.hs.mu.Lock(); defer e.hs.mu.Unlock(); return e.hs.names[ghost] == "Builder" })

	// A bot added later gets a room.
	second := e.addBot("tester", "Tester")
	e.hub.Publish(model.SSEEvent{Type: "bot_created", BotID: second.ID, PodID: e.pod.ID})
	e.eventually("second room", func() bool {
		r, err := e.st.GetMatrixRoom(ctx, second.ID)
		return err == nil && r.State == model.MatrixRoomActive
	})

	// The owner leaves, then asks to be invited back.
	left := e.event(me, "")
	left.Type, left.StateKey, left.Content = "m.room.member", new(string), json.RawMessage(`{"membership":"leave"}`)
	*left.StateKey = me
	e.hs.mu.Lock()
	e.hs.rooms[room.RoomID].members[me] = "leave"
	e.hs.mu.Unlock()
	e.handle(left)
	if e.room().State != model.MatrixRoomLeft {
		t.Fatalf("state = %s", e.room().State)
	}
	if st, _ := e.b.PodStatus(ctx, e.pod); st.Left != 1 || st.Active != 1 || st.Bots != 2 {
		t.Fatalf("status = %+v", st)
	}
	e.b.Reinvite(e.pod.ID)
	e.eventually("active after re-invite", func() bool { return e.room().State == model.MatrixRoomActive })
	if e.hs.member(room.RoomID, me) != "invite" {
		t.Fatal("not invited again")
	}

	// Archive and restore.
	bot.Archived = true
	_, _ = e.st.UpdateBot(ctx, bot)
	e.b.Kick()
	e.eventually("idle", func() bool { return e.room().State == model.MatrixRoomIdle })
	bot.Archived = false
	_, _ = e.st.UpdateBot(ctx, bot)
	e.b.Kick()
	e.eventually("restored", func() bool { return e.room().State == model.MatrixRoomActive })

	// Deleting a bot leaves its room; so does removing the Pod.
	r2, _ := e.st.GetMatrixRoom(ctx, second.ID)
	if err := e.st.DeleteBot(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	e.b.Kick()
	e.eventually("left deleted bot's room", func() bool { return e.hs.member(r2.RoomID, "@ratchet_"+second.ID+":example.com") == "leave" })
	if err := e.b.RemovePod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	e.eventually("left everything", func() bool {
		rows, _ := e.st.ListMatrixCleanup(ctx)
		return len(rows) == 0 && e.hs.member(room.RoomID, ghost) == "leave" && e.hs.member(room.RoomID, me) == "leave"
	})
	e.hs.mu.Lock()
	if len(e.hs.aliases) != 0 {
		t.Errorf("aliases left behind: %v", e.hs.aliases)
	}
	e.hs.mu.Unlock()
	// Enabling again makes new rooms.
	if again := e.enable(); again.RoomID == room.RoomID {
		t.Fatal("reused a removed room")
	}
}

func TestDeletingAPodQueuesCleanupEvenWithTheBridgeOff(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	e.stop()
	ctx := context.Background()
	if err := e.st.DeletePod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := e.st.ListMatrixCleanup(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("cleanup = %+v, %v; want the room and the Space", rows, err)
	}
}

func TestInterruptedProvisioningReusesTheRoom(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	e.stop()
	// As if Ratchet stopped after creating the room but before saving it.
	ctx := context.Background()
	if err := e.st.RemoveMatrixPod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	rows, _ := e.st.ListMatrixCleanup(ctx)
	for _, r := range rows {
		_ = e.st.DeleteMatrixCleanup(ctx, r.RoomID)
	}
	e.start()
	if again := e.enable(); again.RoomID != room.RoomID {
		t.Fatalf("created %s, want %s again", again.RoomID, room.RoomID)
	}
}

func TestEncryptedPodsAreNeverBridged(t *testing.T) {
	e := newEnv(t)
	e.link()
	ctx := context.Background()
	enc := e.pod
	enc.Encrypted = true
	var ue *UserError
	if err := e.b.SetPodEnabled(ctx, enc, true); !errors.As(err, &ue) || ue.Status != http.StatusConflict {
		t.Fatalf("err = %v", err)
	}
	if st, _ := e.b.PodStatus(ctx, enc); st.Unavailable == "" {
		t.Fatal("status must say why")
	}
	vaulted, err := e.st.CreatePod(ctx, model.Pod{Slug: "vault", OwnerUserID: e.user.ID, Encrypted: true, EncryptedDEK: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetMatrixPodEnabled(ctx, vaulted.ID, true); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("the store enabled an encrypted Pod: %v", err)
	}
}

func TestHomeserverThatForcesEncryption(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.hs.mu.Lock()
	e.hs.encrypts = true
	e.hs.mu.Unlock()
	if err := e.b.SetPodEnabled(context.Background(), e.pod, true); err != nil {
		t.Fatal(err)
	}
	e.eventually("explained", func() bool {
		st, _ := e.b.PodStatus(context.Background(), e.pod)
		return strings.Contains(st.Error, "encryption")
	})
	if e.room().State != model.MatrixRoomUnusable {
		t.Fatalf("state = %s", e.room().State)
	}
}

func TestLinking(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, bad := range []string{
		"", "me", "me:example.com", "@me:other.example",
		"@ratchet:example.com", "@ratchet_x:example.com",
		"@Ratchet:example.com", "@RATCHET_bot:example.com", "@rAtChEt_123:example.com",
		"@a b:example.com", "@a!b:example.com", "@a$b:example.com", "@a*b:example.com",
		"@" + strings.Repeat("a", 250) + ":example.com",
	} {
		if got, err := e.b.ParseMXID(bad); err == nil {
			t.Errorf("ParseMXID(%q) accepted as %q", bad, got)
		}
	}
	if id, err := e.b.ParseMXID(" @me:Example.com "); err != nil || id != me {
		t.Fatalf("ParseMXID = %q, %v", id, err)
	}
	// Localpart case variants must canonicalize to the same lowercase MXID.
	a, err := e.b.ParseMXID("@Alice:example.com")
	if err != nil {
		t.Fatalf("ParseMXID(@Alice): %v", err)
	}
	b, err := e.b.ParseMXID("@alice:example.com")
	if err != nil {
		t.Fatalf("ParseMXID(@alice): %v", err)
	}
	if a != "@alice:example.com" || a != b {
		t.Fatalf("case variants did not canonicalize identically: %q vs %q", a, b)
	}
	if err := e.b.SetPodEnabled(ctx, e.pod, true); err == nil {
		t.Fatal("a Pod needs a linked account")
	}

	status := func(err error) int {
		var ue *UserError
		if errors.As(err, &ue) {
			return ue.Status
		}
		return 0
	}
	if err := e.b.StartLink(ctx, e.user.ID, me); err != nil {
		t.Fatal(err)
	}
	pending, _ := e.st.GetMatrixLinkCode(ctx, e.user.ID)
	code := codeRe.FindString(e.hs.bodies(pending.DMRoomID)[0])
	if strings.Contains(pending.CodeHash, code) {
		t.Fatal("code stored in the clear")
	}
	for i := 0; i < maxLinkAttempts; i++ {
		if got := status(e.b.VerifyLink(ctx, e.user.ID, "AAAA-AAAA")); got != http.StatusForbidden {
			t.Fatalf("wrong code: %d", got)
		}
	}
	if got := status(e.b.VerifyLink(ctx, e.user.ID, code)); got != http.StatusTooManyRequests {
		t.Fatalf("after too many guesses the right code must fail too: %d", got)
	}
	// VerifyLink also lowercases any mixed-case pending MXID.
	if err := e.b.StartLink(ctx, e.user.ID, "@Me:Example.COM"); err != nil {
		t.Fatal(err)
	}
	pendingMixed, _ := e.st.GetMatrixLinkCode(ctx, e.user.ID)
	if pendingMixed.MXID != me {
		t.Fatalf("pending MXID = %q, want %q", pendingMixed.MXID, me)
	}
	msgsMixed := e.hs.bodies(pendingMixed.DMRoomID)
	if err := e.b.VerifyLink(ctx, e.user.ID, codeRe.FindString(msgsMixed[len(msgsMixed)-1])); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.st.GetMatrixLink(ctx, e.user.ID); l.MXID != me || l.DMRoomID != pending.DMRoomID {
		t.Fatalf("link = %+v", l)
	}

	other, _ := e.st.EnsureUser(ctx, "user-2", "other", model.UserRoleUser)
	if got := status(e.b.StartLink(ctx, other.ID, me)); got != http.StatusConflict {
		t.Fatalf("linking someone else's account: %d", got)
	}

	// Unlinking stops everything, and linking again does not resume it.
	e.enable()
	if err := e.b.Unlink(ctx, e.user.ID); err != nil {
		t.Fatal(err)
	}
	if e.room().State != model.MatrixRoomIdle {
		t.Fatal("unlinking must stop bridging immediately")
	}
	e.handle(e.event(me, "after unlinking"))
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("prompts = %q", got)
	}
	e.eventually("direct room left", func() bool { return e.hs.member(pending.DMRoomID, "@ratchet:example.com") == "leave" })
	e.link()
	if mp, _ := e.st.GetMatrixPod(ctx, e.pod.ID); mp.Enabled {
		t.Fatal("a new link must not re-enable Pods")
	}
}

func TestTypingIndicator(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	typing := func() bool { e.hs.mu.Lock(); defer e.hs.mu.Unlock(); return e.hs.typing[room.RoomID] }
	state := func(s string) {
		e.hub.Publish(model.SSEEvent{Type: "bot_state", BotID: e.bot.ID, PodID: e.pod.ID, Payload: map[string]string{"state": s}})
	}
	state(model.BotStateThinking)
	state(model.BotStateRunningTool)
	e.eventually("typing", typing)
	state(model.BotStateSleeping)
	e.eventually("stopped typing", func() bool { return !typing() })
}

func TestRoomsCreatedDuringRemovalAreNotAdopted(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	e.stop()
	ctx := context.Background()
	if err := e.st.RemoveMatrixPod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	// A pass that began before the removal tries to save what it found.
	if err := e.st.CreateMatrixRoom(ctx, model.MatrixRoom{BotID: e.bot.ID, RoomID: "!new:example.com", MXID: me, State: model.MatrixRoomIdle}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("saved a room for a removed Pod: %v", err)
	}
	if err := e.st.SetMatrixPodEnabled(ctx, e.pod.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateMatrixRoom(ctx, model.MatrixRoom{BotID: e.bot.ID, RoomID: room.RoomID, MXID: me, State: model.MatrixRoomIdle}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("adopted a room that is being left: %v", err)
	}
	if rows, _ := e.st.ListMatrixCleanup(ctx); len(rows) != 3 {
		t.Fatalf("cleanup = %+v; want the Space and both rooms", rows)
	}
}

func TestOutboundBlockedOnUserDisable(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// Admin disables the user: room must go idle immediately without waiting
	// for the periodic reconciler, and neither inbound nor outbound may flow.
	u, err := e.st.GetUser(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	u.Disabled = true
	if _, err := e.st.UpdateUserAdmin(ctx, u); err != nil {
		t.Fatal(err)
	}
	if got := e.room().State; got != model.MatrixRoomIdle {
		t.Fatalf("room state after disabling user = %q, want idle", got)
	}

	e.handle(e.event(me, "should be rejected"))
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("unexpected inbound delivery to disabled user: %q", got)
	}

	e.reply("confidential reply after user disabled")
	if err := e.b.drain(ctx, e.bot.ID); err != nil {
		t.Fatalf("drain for disabled user returned error (must drop, not retry): %v", err)
	}
	if strings.Contains(e.posted(), "confidential reply after user disabled") {
		t.Fatalf("outbound leaked to disabled user: %q", e.posted())
	}

	// Re-enabling the user and resuming must not replay messages written while disabled.
	u.Disabled = false
	if _, err := e.st.UpdateUserAdmin(ctx, u); err != nil {
		t.Fatal(err)
	}
	e.b.Kick()
	e.eventually("resumed after re-enable", func() bool { return e.room().State == model.MatrixRoomActive })
	e.reply("after re-enable")
	e.eventually("new reply delivered", func() bool { return strings.Contains(e.posted(), "after re-enable") })
	if strings.Contains(e.posted(), "confidential reply after user disabled") {
		t.Fatalf("disabled-period reply replayed after re-enable: %q", e.posted())
	}
}

func TestOutboundDrainChecksAuthzAndImmediateIdle(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// Bot archive idles the room immediately and blocks outbound.
	bot := e.bot
	bot.Archived = true
	if _, err := e.st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if got := e.room().State; got != model.MatrixRoomIdle {
		t.Fatalf("room state after archiving bot = %q, want idle", got)
	}
	e.reply("reply while archived")
	if err := e.b.drain(ctx, e.bot.ID); err != nil {
		t.Fatalf("drain for archived bot returned error: %v", err)
	}
	if strings.Contains(e.posted(), "reply while archived") {
		t.Fatalf("outbound leaked for archived bot: %q", e.posted())
	}

	// Restore and verify MXID mismatch blocks drain even if room state were forced active.
	bot.Archived = false
	if _, err := e.st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	e.b.Kick()
	e.eventually("active after unarchive", func() bool { return e.room().State == model.MatrixRoomActive })

	if err := e.st.SetMatrixRoomMXID(ctx, e.bot.ID, "@old-owner:example.com"); err != nil {
		t.Fatal(err)
	}
	e.reply("reply with mismatched mxid")
	if err := e.b.drain(ctx, e.bot.ID); err != nil {
		t.Fatalf("drain for mismatched mxid returned error: %v", err)
	}
	if strings.Contains(e.posted(), "reply with mismatched mxid") {
		t.Fatalf("outbound leaked with mismatched room MXID: %q", e.posted())
	}

	// Also verify ResumeMatrixRoom refuses to reactivate a room with mismatched MXID.
	if resumed, err := e.st.ResumeMatrixRoom(ctx, e.bot.ID, time.Now()); err != nil || resumed {
		t.Fatalf("ResumeMatrixRoom with mismatched MXID = (%v, %v), want (false, nil)", resumed, err)
	}
}

func TestKickOldMXIDBeforeInviteAndRetryOnFailure(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	ctx := context.Background()
	mp, err := e.st.GetMatrixPod(ctx, e.pod.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate @me:example.com joining both the Space and the bot room.
	e.hs.mu.Lock()
	e.hs.rooms[mp.SpaceRoomID].members[me] = "join"
	e.hs.rooms[room.RoomID].members[me] = "join"
	e.hs.mu.Unlock()

	// Unlink @me and link @newme:example.com.
	if err := e.b.Unlink(ctx, e.user.ID); err != nil {
		t.Fatal(err)
	}
	const newMe = "@newme:example.com"
	if err := e.b.StartLink(ctx, e.user.ID, newMe); err != nil {
		t.Fatal(err)
	}
	pending, err := e.st.GetMatrixLinkCode(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs := e.hs.bodies(pending.DMRoomID)
	if err := e.b.VerifyLink(ctx, e.user.ID, codeRe.FindString(msgs[len(msgs)-1])); err != nil {
		t.Fatal(err)
	}

	// Phase 1: transient 502 on Space /kick blocks Space AND bot room transition.
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.HasSuffix(p, "/kick") {
			return 502
		}
		return 0
	}
	e.hs.mu.Unlock()

	if err := e.b.SetPodEnabled(ctx, e.pod, true); err != nil {
		t.Fatal(err)
	}
	e.eventually("space kick error surfaced", func() bool {
		st, _ := e.b.PodStatus(ctx, e.pod)
		return st.Error != ""
	})
	// Neither Space nor bot room may have saved newMe or invited newMe.
	mpNow, _ := e.st.GetMatrixPod(ctx, e.pod.ID)
	if mpNow.MXID != me {
		t.Fatalf("space MXID = %q, want %q while kick failing", mpNow.MXID, me)
	}
	if got := e.hs.member(mp.SpaceRoomID, newMe); got != "" {
		t.Fatalf("new MXID invited to Space before old was kicked: %q", got)
	}
	if r := e.room(); r.State != model.MatrixRoomIdle || r.MXID != me {
		t.Fatalf("bot room = (%s, %q), want (idle, %q)", r.State, r.MXID, me)
	}
	if got := e.hs.member(room.RoomID, newMe); got != "" {
		t.Fatalf("new MXID invited to bot room before old was kicked: %q", got)
	}
	e.reply("secret while space kick failing")
	if err := e.b.drain(ctx, e.bot.ID); err != nil {
		t.Fatalf("drain while kick failing: %v", err)
	}
	if strings.Contains(e.posted(), "secret while space kick failing") {
		t.Fatalf("outbound leaked while Space kick failing: %q", e.posted())
	}

	// Phase 2: Space /kick succeeds, but bot room /kick returns persistent 403
	// while @me is still joined — must NOT swallow 403 or invite newMe.
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.Contains(p, room.RoomID) && strings.HasSuffix(p, "/kick") {
			return 403
		}
		return 0
	}
	e.hs.mu.Unlock()

	if err := e.b.reconcile(ctx); err == nil {
		t.Fatal("reconcile must fail when bot room /kick returns 403 while old MXID is still joined")
	}
	if got := e.hs.member(mp.SpaceRoomID, me); got != "leave" {
		t.Fatalf("Space old MXID = %q, want leave", got)
	}
	if got := e.hs.member(mp.SpaceRoomID, newMe); got != "invite" {
		t.Fatalf("Space new MXID = %q, want invite", got)
	}
	if r := e.room(); r.State != model.MatrixRoomIdle || r.MXID != me {
		t.Fatalf("bot room after 403 kick = (%s, %q), want (idle, %q)", r.State, r.MXID, me)
	}
	if got := e.hs.member(room.RoomID, newMe); got != "" {
		t.Fatalf("new MXID invited to bot room despite 403 kick while old joined: %q", got)
	}
	if st, _ := e.b.PodStatus(ctx, e.pod); st.Error == "" {
		t.Fatal("expected PodStatus.Error to surface persistent kick failure")
	}
	e.reply("secret while bot kick failing")
	if err := e.b.drain(ctx, e.bot.ID); err != nil {
		t.Fatalf("drain while bot kick failing: %v", err)
	}
	if strings.Contains(e.posted(), "secret while bot kick failing") {
		t.Fatalf("outbound leaked while bot kick failing: %q", e.posted())
	}

	// Phase 3: homeserver recovers -> reconcile kicks @me, invites @newme,
	// activates room, and only then posts new replies.
	e.hs.mu.Lock()
	e.hs.fail = nil
	e.hs.mu.Unlock()
	if err := e.b.reconcile(ctx); err != nil {
		t.Fatalf("reconcile after recovery: %v", err)
	}
	if got := e.hs.member(room.RoomID, me); got != "leave" {
		t.Fatalf("old MXID membership after recovery = %q, want leave", got)
	}
	if got := e.hs.member(room.RoomID, newMe); got != "invite" {
		t.Fatalf("new MXID membership after recovery = %q, want invite", got)
	}
	if r := e.room(); r.State != model.MatrixRoomActive || r.MXID != newMe {
		t.Fatalf("bot room after recovery = (%s, %q), want (active, %q)", r.State, r.MXID, newMe)
	}
	if st, _ := e.b.PodStatus(ctx, e.pod); st.Error != "" {
		t.Fatalf("PodStatus.Error after recovery = %q, want empty", st.Error)
	}
	e.reply("for new owner only")
	e.eventually("new owner reply delivered", func() bool {
		return strings.Contains(e.posted(), "for new owner only")
	})
	if strings.Contains(e.posted(), "secret while") {
		t.Fatalf("replies from before kick completed were replayed: %q", e.posted())
	}

	// Phase 4: if old MXID already left and /kick returns 403, Membership
	// confirms they are gone and transition succeeds.
	if err := e.b.Unlink(ctx, e.user.ID); err != nil {
		t.Fatal(err)
	}
	const thirdMe = "@thirdme:example.com"
	if err := e.b.StartLink(ctx, e.user.ID, thirdMe); err != nil {
		t.Fatal(err)
	}
	pending, _ = e.st.GetMatrixLinkCode(ctx, e.user.ID)
	msgs = e.hs.bodies(pending.DMRoomID)
	if err := e.b.VerifyLink(ctx, e.user.ID, codeRe.FindString(msgs[len(msgs)-1])); err != nil {
		t.Fatal(err)
	}
	e.hs.mu.Lock()
	e.hs.rooms[mp.SpaceRoomID].members[newMe] = "leave"
	e.hs.rooms[room.RoomID].members[newMe] = "leave"
	e.hs.fail = func(p string) int {
		if strings.HasSuffix(p, "/kick") {
			return 403
		}
		return 0
	}
	e.hs.mu.Unlock()
	if err := e.b.SetPodEnabled(ctx, e.pod, true); err != nil {
		t.Fatal(err)
	}
	e.eventually("transitioned when old account already left", func() bool {
		r := e.room()
		return r.State == model.MatrixRoomActive && r.MXID == thirdMe
	})
}

func TestInboundTemporalReplayAndResetHistory(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// 1. Stale event (1 hour old) and m.notice in an idle room must NOT post
	// "isn't connected to Matrix right now".
	if err := e.b.SetPodEnabled(ctx, e.pod, false); err != nil {
		t.Fatal(err)
	}
	oldEv := e.event(me, "ancient message")
	oldEv.Timestamp = time.Now().Add(-time.Hour).UnixMilli()
	noticeEv := e.event(me, "bot notice")
	noticeEv.Content = json.RawMessage(`{"msgtype":"m.notice","body":"bot notice"}`)
	e.handle(oldEv, noticeEv)
	// Also verify empty event ID is silently ignored.
	emptyID := e.event(me, "no id")
	emptyID.ID = ""
	e.handle(emptyID)
	// Drain background spawns by restarting or checking after a short pause;
	// verify no notice was sent.
	e.stop()
	if got := e.posted(); strings.Contains(got, "isn't connected to Matrix right now") {
		t.Fatalf("stale or notice event triggered idle-room reply: %q", got)
	}
	e.start()

	// 2. Message sent 2 seconds BEFORE turning Pod back ON must NOT be
	// delivered (no backward clockSkew allowance), and posts one rate-limited
	// notice in the active room asking the owner to resend.
	sentWhileOff := e.event(me, "typed while bridge was off")
	sentWhileOff.Timestamp = time.Now().Add(-2 * time.Second).UnixMilli()
	e.enable()
	e.handle(sentWhileOff)
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("message predating bridge_from was delivered: %q", got)
	}
	e.eventually("stale notice posted", func() bool {
		return strings.Contains(e.posted(), "before the bridge was ready")
	})

	// 3. Delayed leave event older than the latest invite/enable must NOT flip
	// the room back to left.
	leaveEv := e.event(me, "")
	leaveEv.Type = "m.room.member"
	sk := me
	leaveEv.StateKey = &sk
	leaveEv.Content = json.RawMessage(`{"membership":"leave"}`)
	leaveEv.Timestamp = time.Now().Add(-2 * time.Second).UnixMilli()
	e.handle(leaveEv)
	if st := e.room().State; st != model.MatrixRoomActive {
		t.Fatalf("delayed pre-reinvite leave event changed room state to %s, want active", st)
	}

	// 4. Retrying a batch [imageEv, textEv] after textEv fails transiently must
	// not post duplicate notices for imageEv.
	beforeNotices := len(e.hs.bodies(e.room().RoomID))
	imgEv := e.event(me, "")
	imgEv.Content = json.RawMessage(`{"msgtype":"m.image","body":"pic.png"}`)
	txtEv := e.event(me, "retry me")
	e.eng.err = errors.New("database is locked")
	if err := e.b.HandleEvents(ctx, []Event{imgEv, txtEv}); err == nil {
		t.Fatal("expected error for transient textEv failure")
	}
	e.eng.err = nil
	e.handle(imgEv, txtEv)
	e.eventually("single notice posted", func() bool {
		return len(e.hs.bodies(e.room().RoomID)) == beforeNotices+1
	})
	e.stop()
	if got := len(e.hs.bodies(e.room().RoomID)); got != beforeNotices+1 {
		t.Fatalf("expected exactly 1 notice for retried batch, got %d", got-beforeNotices)
	}
	e.start()

	// 5. ResetPodHistory must not reopen the dedup window: neither replaying
	// a previously delivered event (even from the same millisecond) nor
	// delivering an unseen pre-reset event may execute, while a new post-reset
	// event is delivered normally.
	preResetDelivered := e.event(me, "before reset")
	e.handle(preResetDelivered)
	preResetUnseen := e.event(me, "unseen before reset")
	preResetUnseen.Timestamp = time.Now().Add(-50 * time.Millisecond).UnixMilli()
	if err := e.st.ResetPodHistory(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate mailbox_events being wiped (fakeEngine.seen is cleared to match).
	e.eng.mu.Lock()
	e.eng.seen = map[string]bool{}
	e.eng.mu.Unlock()

	e.handle(preResetDelivered, preResetUnseen)
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("ResetPodHistory reopened replay window: %q", got)
	}
	postReset := e.event(me, "after reset")
	e.handle(postReset)
	if got := e.prompts(); len(got) != 1 || got[0] != "after reset" {
		t.Fatalf("post-reset prompt = %q, want [after reset]", got)
	}
}

func TestHomeserverTransportErrorsDoNotLeakInternalURL(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()
	e.stop()

	// Point bridge at an unreachable internal URL and verify StartLink,
	// reconcile (PodStatus.Error), and outbound runSender (room.LastError)
	// never expose the internal URL, IP/port, or raw *url.Error text.
	const internalURL = "http://127.0.0.1:1"
	cfg := testConfig()
	cfg.MatrixHomeserverURL = internalURL
	runCtx, cancel := context.WithCancel(ctx)
	e.b = New(cfg, e.st, e.eng, e.hub)
	e.b.Start(runCtx)
	e.stop = func() { cancel(); e.b.Wait() }

	checkNoLeak := func(where, msg string) {
		t.Helper()
		if msg == "" {
			t.Fatalf("%s: expected non-empty sanitized error", where)
		}
		for _, bad := range []string{internalURL, "127.0.0.1", "dial tcp", "connection refused", "_matrix/client"} {
			if strings.Contains(msg, bad) {
				t.Fatalf("%s leaked %q in %q", where, bad, msg)
			}
		}
	}

	// 1. StartLink UserError (non-admin tenant).
	other, err := e.st.EnsureUser(ctx, "user-2", "other", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	err = e.b.StartLink(ctx, other.ID, "@other:example.com")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("StartLink expected UserError, got %v", err)
	}
	checkNoLeak("StartLink", ue.Message)

	// 2. PodStatus.Error from reconcile when homeserver is unreachable.
	// Trigger a rename so reconcile tries to reach the homeserver.
	bot := e.bot
	bot.DisplayName = "Renamed"
	if _, err := e.st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	_ = e.b.reconcile(ctx)
	st, err := e.b.PodStatus(ctx, e.pod)
	if err != nil {
		t.Fatal(err)
	}
	checkNoLeak("PodStatus.Error", st.Error)

	// 3. room.LastError from outbound runSender when homeserver is unreachable.
	e.reply("outbound during outage")
	e.eventually("room error recorded", func() bool { return e.room().LastError != "" })
	checkNoLeak("room.LastError", e.room().LastError)
}

func TestTypingIndicatorCleanupOnDeleteDisableTimeoutAndShutdown(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()
	ctx := context.Background()

	typingEntry := func(botID string) bool {
		e.b.mu.Lock()
		defer e.b.mu.Unlock()
		return e.b.typing[botID] != nil
	}
	hsTyping := func(roomID string) bool {
		e.hs.mu.Lock()
		defer e.hs.mu.Unlock()
		return e.hs.typing[roomID]
	}
	startThinking := func(botID string) {
		e.hub.Publish(model.SSEEvent{
			Type:    "bot_state",
			BotID:   botID,
			PodID:   e.pod.ID,
			Payload: map[string]string{"state": model.BotStateThinking},
		})
		e.eventually("typing started", func() bool { return typingEntry(botID) })
	}

	// 1. Disabling the Pod bridge clears active typing immediately.
	startThinking(e.bot.ID)
	e.eventually("hs typing on", func() bool { return hsTyping(room.RoomID) })
	if err := e.b.SetPodEnabled(ctx, e.pod, false); err != nil {
		t.Fatal(err)
	}
	e.eventually("typing map cleared on disable", func() bool { return !typingEntry(e.bot.ID) })
	e.eventually("hs typing cleared on disable", func() bool { return !hsTyping(room.RoomID) })

	// 2. Bounded lifetime: typing expires automatically if sleeping SSE is missed.
	e.enable()
	origLifetime := typingMaxLifetime
	typingMaxLifetime = 80 * time.Millisecond
	t.Cleanup(func() { typingMaxLifetime = origLifetime })

	startThinking(e.bot.ID)
	e.eventually("hs typing on before timeout", func() bool { return hsTyping(room.RoomID) })
	e.eventually("typing map cleared on timeout", func() bool { return !typingEntry(e.bot.ID) })
	e.eventually("hs typing cleared on timeout", func() bool { return !hsTyping(room.RoomID) })
	typingMaxLifetime = origLifetime

	// 3. Deleting a bot while thinking cleans up its typing goroutine and map entry.
	second := e.addBot("temp", "Temp")
	e.hub.Publish(model.SSEEvent{Type: "bot_created", BotID: second.ID, PodID: e.pod.ID})
	e.eventually("second room active", func() bool {
		r, err := e.st.GetMatrixRoom(ctx, second.ID)
		return err == nil && r.State == model.MatrixRoomActive
	})
	startThinking(second.ID)
	if err := e.st.DeleteBot(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	e.hub.Publish(model.SSEEvent{Type: "bot_deleted", BotID: second.ID, PodID: e.pod.ID})
	e.eventually("typing cleared on bot delete", func() bool { return !typingEntry(second.ID) })

	// 4. Bridge shutdown while thinking clears b.typing and Wait() returns cleanly.
	startThinking(e.bot.ID)
	e.stop()
	if typingEntry(e.bot.ID) {
		t.Fatal("b.typing entry survived bridge shutdown")
	}
}

func TestTransactionIDPersistedAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// Failed transaction must NOT be persisted as seen.
	ev1 := e.event(me, "transient first")
	e.eng.err = errors.New("database is locked")
	if err := e.b.HandleTransaction(ctx, "txn-retry", []Event{ev1}); err == nil {
		t.Fatal("expected error for transient failure")
	}
	e.eng.err = nil
	if err := e.b.HandleTransaction(ctx, "txn-retry", []Event{ev1}); err != nil {
		t.Fatalf("retry after recovery: %v", err)
	}
	if got := e.prompts(); len(got) != 1 || got[0] != "transient first" {
		t.Fatalf("prompts = %q", got)
	}

	// Restart bridge: re-sending the acknowledged txnID (even with a new event
	// ID to prove txn-level short-circuiting) must acknowledge without
	// reprocessing.
	e.stop()
	e.start()
	ev2 := e.event(me, "should not run under already-seen txn")
	if err := e.b.HandleTransaction(ctx, "txn-retry", []Event{ev2}); err != nil {
		t.Fatalf("replayed txn after restart: %v", err)
	}
	if got := e.prompts(); len(got) != 1 {
		t.Fatalf("replayed txn after restart was reprocessed: %q", got)
	}
}

func TestNonTransientEngineRefusalHandledWithNotice(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// Allowlisted permanent refusals are acknowledged immediately (200) with a
	// visible sanitized notice and recorded as seen.
	refusals := []struct {
		err      error
		wantText string
	}{
		{model.ErrPodLocked, "could not accept this message"},
		{model.ErrUserDisabled, "could not accept this message"},
		{model.ErrUserQuotaExceeded, "could not accept this message"},
		{model.ErrPodImageNotApproved, "could not accept this message"},
		{model.ErrBotArchived, "this bot is archived"},
		{model.ErrNoLLMConfigured, "no working LLM model is configured"},
		{model.ErrBotModelUnavailable, "selected LLM model is unavailable"},
		{&model.BotModelUnavailableError{
			BotID:            e.bot.ID,
			ModelRowID:       "m-pinned",
			ModelLabel:       "Private Secret Model",
			Purpose:          "chat",
			Reason:           "endpoint http://10.99.0.1:8000/v1 is disabled",
			IsAccountDefault: false,
		}, "selected LLM model is unavailable"},
		{&model.BotModelUnavailableError{
			BotID:            e.bot.ID,
			ModelRowID:       "m-default",
			ModelLabel:       "Shared Admin Model",
			Purpose:          "chat",
			Reason:           "its endpoint http://10.99.0.2:8000/v1 is disabled",
			IsAccountDefault: true,
		}, "no working LLM model is configured"},
	}
	for i, tc := range refusals {
		before := len(e.hs.bodies(e.room().RoomID))
		e.eng.err = tc.err
		ev := e.event(me, fmt.Sprintf("prompt %d", i))
		if err := e.b.HandleTransaction(ctx, fmt.Sprintf("txn-refuse-%d", i), []Event{ev}); err != nil {
			t.Fatalf("allowlisted refusal %v returned error (must not 503-retry): %v", tc.err, err)
		}
		e.eventually("refusal notice posted", func() bool {
			return len(e.hs.bodies(e.room().RoomID)) == before+1
		})
		bodies := e.hs.bodies(e.room().RoomID)
		last := bodies[len(bodies)-1]
		if !strings.Contains(last, tc.wantText) || !strings.Contains(last, e.b.deepLink(e.bot.ID)) {
			t.Fatalf("refusal notice for %v = %q, want %q and link to Ratchet", tc.err, last, tc.wantText)
		}
		if strings.Contains(last, "10.99.0.") || strings.Contains(last, "Private Secret Model") {
			t.Fatalf("refusal notice leaked internal model/endpoint details: %q", last)
		}
		if seen, err := e.st.HasMatrixSeenEvent(ctx, ev.ID); err != nil || !seen {
			t.Fatalf("allowlisted refusal event %s seen=(%v,%v), want (true,nil)", ev.ID, seen, err)
		}
	}
	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("refused prompts unexpectedly delivered: %q", got)
	}

	// Non-allowlisted errors (closed DB on shutdown, unknown errors) MUST be
	// treated as transient: not acknowledged, not recorded as seen, and
	// delivered once the homeserver retries after recovery.
	for _, errCase := range []error{
		sql.ErrConnDone,
		errors.New("sql: database is closed"),
		errors.New("unexpected transient store failure"),
	} {
		e.eng.err = errCase
		ev := e.event(me, "prompt during "+errCase.Error())
		txnID := "txn-" + ev.ID
		if err := e.b.HandleTransaction(ctx, txnID, []Event{ev}); err == nil {
			t.Fatalf("expected %v to be treated as transient (503 retry), got nil", errCase)
		}
		if seen, err := e.st.HasMatrixSeenEvent(ctx, ev.ID); err != nil || seen {
			t.Fatalf("transient error %v must not mark event %s seen (seen=%v, err=%v)", errCase, ev.ID, seen, err)
		}
		if seenTxn, err := e.st.HasMatrixTransaction(ctx, txnID); err != nil || seenTxn {
			t.Fatalf("transient error %v must not mark txn %s seen (seen=%v, err=%v)", errCase, txnID, seenTxn, err)
		}
		// Homeserver retries after recovery -> prompt is delivered cleanly.
		e.eng.err = nil
		if err := e.b.HandleTransaction(ctx, txnID, []Event{ev}); err != nil {
			t.Fatalf("retry after %v failed: %v", errCase, err)
		}
	}
	if got := e.prompts(); len(got) != 3 {
		t.Fatalf("expected all 3 retried prompts to be delivered, got %q", got)
	}

	// While the bridge is stopping, never acknowledge or record undelivered
	// events as seen (even if retried > maxAdmitAttempts or allowlisted).
	e.eng.err = model.ErrPodLocked
	evStop := e.event(me, "arrived during shutdown")
	e.stop()
	if err := e.b.HandleTransaction(ctx, "txn-stopping", []Event{evStop}); err == nil {
		t.Fatal("expected HandleTransaction while stopping to return error")
	}
	if seen, err := e.st.HasMatrixSeenEvent(ctx, evStop.ID); err != nil || seen {
		t.Fatalf("event handled while stopping must not be recorded as seen: (%v, %v)", seen, err)
	}
	if seenTxn, err := e.st.HasMatrixTransaction(ctx, "txn-stopping"); err != nil || seenTxn {
		t.Fatalf("txn handled while stopping must not be recorded as seen: (%v, %v)", seenTxn, err)
	}
}

func TestSpawnWakeShutdownNoRaceAndCancelsRetryTimers(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()

	// Trigger an outbound retry timer.
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.Contains(p, "/send/") {
			return 502
		}
		return 0
	}
	e.hs.mu.Unlock()
	e.reply("triggers retry timer")
	e.eventually("retry timer armed", func() bool {
		e.b.mu.Lock()
		defer e.b.mu.Unlock()
		s := e.b.senders[e.bot.ID]
		return s != nil && s.retry != nil
	})

	// Hammer spawn and wake concurrently with shutdown under -race.
	var hammerWG sync.WaitGroup
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		hammerWG.Add(1)
		go func() {
			defer hammerWG.Done()
			for {
				select {
				case <-done:
					return
				default:
					e.b.spawn(time.Second, func(ctx context.Context) {
						select {
						case <-ctx.Done():
						case <-time.After(time.Millisecond):
						}
					})
					e.b.wake(e.bot.ID)
				}
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	e.stop()
	close(done)
	hammerWG.Wait()

	// All retry timers must have been stopped on shutdown.
	e.b.mu.Lock()
	for id, s := range e.b.senders {
		if s.retry != nil {
			t.Errorf("sender %s still has active retry timer after shutdown", id)
		}
	}
	e.b.mu.Unlock()
}

func TestRoomInUseAdoptionVerification(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		setup func(ghost, alias string, hs *fakeHS)
	}{
		{
			name: "federated room refused",
			setup: func(ghost, alias string, hs *fakeHS) {
				hs.rooms["!bad:example.com"] = &fakeRoom{
					owner: ghost, joinRule: "invite",
					members: map[string]string{ghost: "join", me: "invite"},
					create:  map[string]any{"creation_content": map[string]any{"m.federate": true}},
				}
				hs.aliases[alias] = "!bad:example.com"
			},
		},
		{
			name: "wrong creator refused",
			setup: func(ghost, alias string, hs *fakeHS) {
				hs.rooms["!bad:example.com"] = &fakeRoom{
					owner: "@attacker:example.com", joinRule: "invite",
					members: map[string]string{ghost: "join", "@attacker:example.com": "join"},
					create:  map[string]any{"creation_content": map[string]any{"m.federate": false}},
				}
				hs.aliases[alias] = "!bad:example.com"
			},
		},
		{
			name: "public join_rule refused",
			setup: func(ghost, alias string, hs *fakeHS) {
				hs.rooms["!bad:example.com"] = &fakeRoom{
					owner: ghost, joinRule: "public",
					members: map[string]string{ghost: "join", me: "invite"},
					create:  map[string]any{"creation_content": map[string]any{"m.federate": false}},
				}
				hs.aliases[alias] = "!bad:example.com"
			},
		},
		{
			name: "unexpected member refused",
			setup: func(ghost, alias string, hs *fakeHS) {
				hs.rooms["!bad:example.com"] = &fakeRoom{
					owner: ghost, joinRule: "invite",
					members: map[string]string{ghost: "join", me: "invite", "@eve:example.com": "join"},
					create:  map[string]any{"creation_content": map[string]any{"m.federate": false}},
				}
				hs.aliases[alias] = "!bad:example.com"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.link()
			ghost := e.b.ghostID(e.bot.ID)
			alias := "#" + e.b.aliasLocalpart(model.MatrixCleanupBot, e.bot.ID) + ":example.com"
			e.hs.mu.Lock()
			e.hs.users[ghost] = true
			tc.setup(ghost, alias, e.hs)
			e.hs.mu.Unlock()

			if err := e.b.SetPodEnabled(ctx, e.pod, true); err != nil {
				t.Fatal(err)
			}
			e.eventually("adoption refused with error", func() bool {
				st, _ := e.b.PodStatus(ctx, e.pod)
				return strings.Contains(st.Error, "could not be verified")
			})
			if r := e.room(); r.RoomID != "" {
				t.Fatalf("unsafe room was adopted: %+v", r)
			}
		})
	}
}

func TestStaleAliasRecoveryAfterFailedDeleteAlias(t *testing.T) {
	e := newEnv(t)
	e.link()
	oldRoom := e.enable()
	ctx := context.Background()

	// Simulate DeleteAlias returning 403 during RemovePod so the ghost leaves
	// the old room with the alias still pointing to it.
	e.hs.mu.Lock()
	e.hs.fail = func(p string) int {
		if strings.HasPrefix(p, "client/v3/directory/room/") {
			return 403
		}
		return 0
	}
	e.hs.mu.Unlock()
	if err := e.b.RemovePod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	e.eventually("cleanup finished despite 403 DeleteAlias", func() bool {
		rows, _ := e.st.ListMatrixCleanup(ctx)
		return len(rows) == 0
	})
	e.hs.mu.Lock()
	staleAliases := len(e.hs.aliases)
	e.hs.fail = nil
	e.hs.mu.Unlock()
	if staleAliases == 0 {
		t.Fatal("expected stale aliases to remain after 403 DeleteAlias")
	}

	// Re-enabling must clear the stale alias and create a brand-new room
	// instead of wedging with M_ROOM_IN_USE -> 403 M_FORBIDDEN.
	newRoom := e.enable()
	if newRoom.RoomID == "" || newRoom.RoomID == oldRoom.RoomID {
		t.Fatalf("expected fresh room after stale alias recovery, got %q (old %q)", newRoom.RoomID, oldRoom.RoomID)
	}
}

func TestVerifyAdoptedRoomLeftSnapshotAndForeignRoomAliasProtection(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.link()
	ghost := e.b.ghostID(e.bot.ID)
	if err := e.b.ensureUser(ctx, e.b.cfg.MatrixPrefix+"_"+e.bot.ID); err != nil {
		t.Fatal(err)
	}
	alias := "#" + e.b.aliasLocalpart(model.MatrixCleanupBot, e.bot.ID) + ":" + e.b.cfg.MatrixServerName

	// 1. Historical Synapse GET /state snapshot for a room the ghost created
	// and later left, where another member (@former) still appears as joined:
	// verifyAdoptedRoom must return (false, nil) so stale-alias recovery works.
	e.hs.mu.Lock()
	e.hs.rooms["!abandoned:example.com"] = &fakeRoom{
		owner:    ghost,
		name:     "Old",
		joinRule: "invite",
		members:  map[string]string{ghost: "leave", "@former:example.com": "join"},
		create:   map[string]any{"creation_content": map[string]any{"m.federate": false}},
	}
	e.hs.aliases[alias] = "!abandoned:example.com"
	e.hs.mu.Unlock()

	joined, err := e.b.client.verifyAdoptedRoom(ctx, "!abandoned:example.com", ghost, createRoomOptions{Invite: me})
	if err != nil || joined {
		t.Fatalf("left-member historical state of own room = (joined=%v, err=%v), want (false, nil)", joined, err)
	}
	// End-to-end: CreateRoom clears the stale alias and creates a fresh room.
	createdID, err := e.b.client.CreateRoom(ctx, ghost, e.b.cfg.MatrixServerName, createRoomOptions{
		Name: "Fresh", Alias: e.b.aliasLocalpart(model.MatrixCleanupBot, e.bot.ID), Invite: me, Direct: true,
	})
	if err != nil || createdID == "" || createdID == "!abandoned:example.com" {
		t.Fatalf("CreateRoom after left snapshot = (%q, %v), want fresh room", createdID, err)
	}

	// 2. Room NOT created by the bridge where ghost left (historical state) or
	// was never a member (403): MUST refuse and MUST NOT delete the alias.
	for _, tc := range []struct {
		name    string
		roomID  string
		members map[string]string
	}{
		{
			name:    "foreign room ghost left",
			roomID:  "!foreign-left:example.com",
			members: map[string]string{ghost: "leave", "@attacker:example.com": "join"},
		},
		{
			name:    "foreign room ghost never joined",
			roomID:  "!foreign-403:example.com",
			members: map[string]string{"@attacker:example.com": "join"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foreignAliasLocal := e.b.cfg.MatrixPrefix + "_bot_foreign-" + tc.roomID[1:8]
			foreignAlias := "#" + foreignAliasLocal + ":" + e.b.cfg.MatrixServerName
			e.hs.mu.Lock()
			e.hs.rooms[tc.roomID] = &fakeRoom{
				owner:    "@attacker:example.com",
				joinRule: "invite",
				members:  tc.members,
				create:   map[string]any{"creation_content": map[string]any{"m.federate": false}},
			}
			e.hs.aliases[foreignAlias] = tc.roomID
			e.hs.mu.Unlock()

			_, err := e.b.client.CreateRoom(ctx, ghost, e.b.cfg.MatrixServerName, createRoomOptions{
				Name: "Mine", Alias: foreignAliasLocal, Invite: me, Direct: true,
			})
			if !errors.Is(err, errRoomNotOwned) {
				t.Fatalf("expected errRoomNotOwned, got %v", err)
			}
			e.hs.mu.Lock()
			kept := e.hs.aliases[foreignAlias]
			e.hs.mu.Unlock()
			if kept != tc.roomID {
				t.Fatalf("foreign room alias was deleted or modified: got %q, want %q", kept, tc.roomID)
			}
		})
	}
}

func TestCancelledLinkDMKicksInvitedUserAndLinkMuSerializes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	if err := e.b.StartLink(ctx, e.user.ID, me); err != nil {
		t.Fatal(err)
	}
	pending, err := e.st.GetMatrixLinkCode(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.b.Unlink(ctx, e.user.ID); err != nil {
		t.Fatal(err)
	}
	e.eventually("cancelled DM cleaned up and target kicked", func() bool {
		rows, _ := e.st.ListMatrixCleanup(ctx)
		return len(rows) == 0 && e.hs.member(pending.DMRoomID, me) == "leave" && e.hs.member(pending.DMRoomID, "@ratchet:example.com") == "leave"
	})

	// Concurrent StartLink / VerifyLink / Unlink must not race or leave orphan state.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); _ = e.b.StartLink(ctx, e.user.ID, me) }()
		go func() { defer wg.Done(); _ = e.b.VerifyLink(ctx, e.user.ID, "AAAA-AAAA") }()
		go func() { defer wg.Done(); _ = e.b.Unlink(ctx, e.user.ID) }()
	}
	wg.Wait()
}

func TestPodRenameAndDeleteKickReconciler(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()
	mp, _ := e.st.GetMatrixPod(ctx, e.pod.ID)

	// Pod rename + pod_updated kicks reconciler immediately to update Space name.
	pod := e.pod
	pod.DisplayName = "Renamed Pod"
	if _, err := e.st.UpdatePod(ctx, pod); err != nil {
		t.Fatal(err)
	}
	e.hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: pod.ID})
	e.eventually("Space renamed promptly", func() bool {
		e.hs.mu.Lock()
		defer e.hs.mu.Unlock()
		return e.hs.rooms[mp.SpaceRoomID].name == "Renamed Pod"
	})

	// Pod delete + OnPodDeleted triggers cleanup immediately.
	if err := e.st.DeletePod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	e.b.OnPodDeleted(e.pod.ID)
	e.eventually("deleted Pod rooms cleaned up promptly", func() bool {
		rows, _ := e.st.ListMatrixCleanup(ctx)
		return len(rows) == 0
	})
}

func TestStaleOwnerMessageLogsAndPostsRateLimitedNotice(t *testing.T) {
	e := newEnv(t)
	e.link()
	room := e.enable()

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	// Homeserver clock trails Ratchet's by 50ms: message must still be dropped
	// (strict bridge_from), logged with IDs/timestamps (no content), and
	// trigger one rate-limited notice asking the user to resend.
	const secretBody = "super-secret-prompt-text-never-logged"
	ev1 := e.event(me, secretBody)
	ev1.Timestamp = room.BridgeFrom.UnixMilli() - 50
	ev2 := e.event(me, "second-secret-prompt")
	ev2.Timestamp = room.BridgeFrom.UnixMilli() - 25
	e.handle(ev1, ev2)

	if got := e.prompts(); len(got) != 0 {
		t.Fatalf("stale messages must not be delivered: %q", got)
	}
	e.eventually("rate-limited stale notice posted", func() bool {
		return strings.Contains(e.posted(), "before the bridge was ready")
	})
	e.stop()
	if got := len(e.hs.bodies(room.RoomID)); got != 1 {
		t.Fatalf("expected exactly 1 rate-limited stale notice for 2 stale messages, got %d: %q", got, e.posted())
	}
	logged := logBuf.String()
	for _, want := range []string{ev1.ID, ev2.ID, room.RoomID, "origin_server_ts=", "bridge_from_ms="} {
		if !strings.Contains(logged, want) {
			t.Errorf("log missing %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, secretBody) || strings.Contains(logged, "second-secret-prompt") {
		t.Fatalf("log leaked message content:\n%s", logged)
	}
}

func TestHistoryResetUsesCanSendAndArchiveSkipsUnusableRoom(t *testing.T) {
	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	// 1. onHistoryReset must check canSend(): if room MXID no longer matches
	// the owner's current link, no reset notice may be posted.
	if err := e.st.SetMatrixRoomMXID(ctx, e.bot.ID, "@former:example.com"); err != nil {
		t.Fatal(err)
	}
	e.b.onHistoryReset(e.pod.ID)
	e.stop()
	if got := e.posted(); got != "" {
		t.Fatalf("onHistoryReset posted notice despite canSend=false: %q", got)
	}

	// 2. OnBotArchived must skip unusable (homeserver-encrypted) rooms.
	e.start()
	if err := e.st.SetMatrixRoomMXID(ctx, e.bot.ID, me); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SetMatrixRoomState(ctx, e.bot.ID, model.MatrixRoomActive, model.MatrixRoomUnusable); err != nil {
		t.Fatal(err)
	}
	e.b.OnBotArchived(ctx, e.bot.ID)
	e.stop()
	if got := e.posted(); got != "" {
		t.Fatalf("OnBotArchived posted notice to unusable room: %q", got)
	}
}
