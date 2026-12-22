package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestRealHomeserver runs the bridge against a real homeserver, as an ordinary
// client would use it. It needs a disposable one: see scripts/matrix-test.sh.
func TestRealHomeserver(t *testing.T) {
	if os.Getenv("RATCHET_MATRIX_TEST") == "" {
		t.Skip("run scripts/matrix-test.sh")
	}
	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/ratchet.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := &env{t: t, st: st, hub: actor.NewEventHub()}
	e.eng = &fakeEngine{st: st, hub: e.hub, seen: map[string]bool{}}
	if e.user, err = st.EnsureUser(ctx, "user-1", "me", model.UserRoleUser); err != nil {
		t.Fatal(err)
	}
	if e.pod, err = st.CreatePod(ctx, model.Pod{Slug: "web", DisplayName: "Web", OwnerUserID: e.user.ID}); err != nil {
		t.Fatal(err)
	}
	e.bot = e.addBot("coder", "Coder")
	e.b = New(cfg, st, e.eng, e.hub)

	u, _ := url.Parse(cfg.MatrixAppserviceURL)
	ln, err := net.Listen("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: NewAppserviceHandler(cfg.MatrixHSToken, e.b)}
	go func() { _ = hs.Serve(ln) }()
	defer hs.Close()
	runCtx, cancel := context.WithCancel(ctx)
	e.b.Start(runCtx)
	defer func() { cancel(); e.b.Wait() }()

	if _, err := e.b.client.Ping(ctx, "test"); err != nil {
		t.Fatalf("ping: %v", err)
	}

	owner := &realUser{t: t, base: cfg.MatrixHomeserverURL}
	owner.call("POST", "/login", map[string]any{"type": "m.login.password", "password": os.Getenv("RATCHET_MATRIX_TEST_PASSWORD"),
		"identifier": map[string]string{"type": "m.id.user", "user": os.Getenv("RATCHET_MATRIX_TEST_USER")}}, &owner.login)
	mxid := owner.login.UserID

	// Link.
	if err := e.b.StartLink(ctx, e.user.ID, mxid); err != nil {
		t.Fatal(err)
	}
	pending, _ := st.GetMatrixLinkCode(ctx, e.user.ID)
	owner.call("POST", "/join/"+url.PathEscape(pending.DMRoomID), struct{}{}, nil)
	code := ""
	owner.eventually("code", func() bool { code = codeRe.FindString(owner.timeline(pending.DMRoomID)); return code != "" })
	if err := e.b.VerifyLink(ctx, e.user.ID, code); err != nil {
		t.Fatal(err)
	}

	// Provision.
	if err := e.b.SetPodEnabled(ctx, e.pod, true); err != nil {
		t.Fatal(err)
	}
	owner.eventually("room active", func() bool { return e.room().State == model.MatrixRoomActive })
	room := e.room()
	mp, _ := st.GetMatrixPod(ctx, e.pod.ID)
	if mp.LastError != "" {
		t.Errorf("Pod error: %s", mp.LastError)
	}
	for _, id := range []string{mp.SpaceRoomID, room.RoomID} {
		owner.call("POST", "/join/"+url.PathEscape(id), struct{}{}, nil)
	}
	var child map[string]any
	owner.call("GET", "/rooms/"+url.PathEscape(mp.SpaceRoomID)+"/state/m.space.child/"+url.PathEscape(room.RoomID), nil, &child)
	var profile map[string]string
	owner.call("GET", "/profile/"+url.PathEscape(e.b.ghostID(e.bot.ID)), nil, &profile)
	if profile["displayname"] != "Coder" || !strings.HasPrefix(profile["avatar_url"], "mxc://") || child["via"] == nil {
		t.Errorf("profile = %v, child = %v", profile, child)
	}
	// The owner must not be able to switch on encryption or invite others.
	for path, body := range map[string]any{
		"/state/m.room.encryption/": map[string]string{"algorithm": "m.megolm.v1.aes-sha2"},
		"/state/m.room.name/":       map[string]string{"name": "mine now"},
	} {
		if status := owner.try("PUT", "/rooms/"+url.PathEscape(room.RoomID)+path, body, nil); status != http.StatusForbidden {
			t.Errorf("PUT %s = %d, want 403", path, status)
		}
	}

	// Messages both ways.
	send := func(txn, text string) {
		owner.call("PUT", "/rooms/"+url.PathEscape(room.RoomID)+"/send/m.room.message/"+txn, map[string]string{"msgtype": "m.text", "body": text}, nil)
	}
	send("t1", "build it")
	owner.eventually("prompt delivered", func() bool { return strings.Join(e.prompts(), "|") == "build it" })
	e.reply("It is **built**")
	e.reply(strings.Repeat("A long paragraph with \"quotes\" & <tags>.\n\n", 3000))
	e.reply("last")
	owner.eventually("replies", func() bool { return strings.Contains(owner.timeline(room.RoomID), "|last") })
	if got := owner.timeline(room.RoomID); strings.Count(got, "It is **built**") != 1 || strings.Contains(got, "could not be shown") {
		t.Errorf("timeline is wrong: %.300q", got)
	}

	// Leaving pauses the room; a re-invitation resumes it.
	owner.call("POST", "/rooms/"+url.PathEscape(room.RoomID)+"/leave", struct{}{}, nil)
	owner.eventually("left", func() bool { return e.room().State == model.MatrixRoomLeft })
	e.b.Reinvite(e.pod.ID)
	owner.eventually("re-invited", func() bool { return e.room().State == model.MatrixRoomActive })
	owner.call("POST", "/join/"+url.PathEscape(room.RoomID), struct{}{}, nil)
	send("t2", "back again")
	owner.eventually("second prompt", func() bool { return strings.HasSuffix(strings.Join(e.prompts(), "|"), "|back again") })

	// Remove everything, then start over: the aliases must be free again.
	if err := e.b.RemovePod(ctx, e.pod.ID); err != nil {
		t.Fatal(err)
	}
	owner.eventually("cleaned up", func() bool { rows, _ := st.ListMatrixCleanup(ctx); return len(rows) == 0 })
	if status := owner.try("PUT", "/rooms/"+url.PathEscape(room.RoomID)+"/send/m.room.message/t3", map[string]string{"msgtype": "m.text", "body": "x"}, nil); status != http.StatusForbidden {
		t.Errorf("the owner is still in a removed room: %d", status)
	}
	if err := e.b.SetPodEnabled(ctx, e.pod, true); err != nil {
		t.Fatal(err)
	}
	owner.eventually("new room", func() bool { r := e.room(); return r.State == model.MatrixRoomActive && r.RoomID != room.RoomID })
}

// realUser is a minimal Matrix client.
type realUser struct {
	t     *testing.T
	base  string
	login struct {
		UserID string `json:"user_id"`
		Token  string `json:"access_token"`
	}
}

func (u *realUser) try(method, path string, body, out any) int {
	u.t.Helper()
	for {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, u.base+"/_matrix/client/v3"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+u.login.Token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			u.t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests {
			time.Sleep(time.Second)
			continue
		}
		if res.StatusCode == http.StatusOK && out != nil {
			_ = json.Unmarshal(buf.Bytes(), out)
		} else if res.StatusCode != http.StatusOK {
			u.t.Logf("%s %s = %d %s", method, path, res.StatusCode, buf.String())
		}
		return res.StatusCode
	}
}

func (u *realUser) call(method, path string, body, out any) {
	u.t.Helper()
	if status := u.try(method, path, body, out); status != http.StatusOK {
		u.t.Fatalf("%s %s = %d", method, path, status)
	}
}

// timeline returns a room's message bodies, oldest first, joined with "|".
func (u *realUser) timeline(roomID string) string {
	var page struct {
		Chunk []struct {
			Type    string         `json:"type"`
			Content map[string]any `json:"content"`
		} `json:"chunk"`
	}
	u.call("GET", "/rooms/"+url.PathEscape(roomID)+"/messages?dir=b&limit=100", nil, &page)
	s := ""
	for _, ev := range page.Chunk {
		if ev.Type == "m.room.message" {
			s = fmt.Sprintf("|%v", ev.Content["body"]) + s
		}
	}
	return s
}

func (u *realUser) eventually(what string, ok func() bool) {
	u.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if ok() {
			return
		}
	}
	u.t.Fatalf("timed out waiting for: %s", what)
}
