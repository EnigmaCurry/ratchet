package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// settingsOf is a record as the API has it, by field.
func settingsOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return m
}

// TestUpdateBotKeepsWhatIsLeftOut: a save that names one setting of a bot changes that one
// alone (#246). The page sends only what was changed in its dialog.
func TestUpdateBotKeepsWhatIsLeftOut(t *testing.T) {
	f := newSandboxImageFixture(t)
	pod := decodePod(t, f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "keep"}))
	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{"name": "keeper"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	path := "/api/bots/" + settingsOf(t, rec.Body.Bytes())["id"].(string)
	first := map[string]any{
		"name": "kept", "display_name": "Kept", "description": "old", "system_prompt": "Be kind.", "model": "m", "vision_model": "v",
		"reasoning_effort": "low", "temperature": 0.3, "tts_enabled": true, "tts_voice": "Harper", "tts_style": "prompt", "tts_style_prompt": "softly",
		"avatar_head": "goldeneye", "avatar_config": `{"a":1}`, "context_window": 9000.0, "default_cwd": "/workspace/a",
		"env": map[string]any{"GIT_SSH_COMMAND": "ssh -F $X"}, "disabled_skills": []any{"s1"}, "archived": false, "disable_auto_tasks": true,
	}
	second := map[string]any{
		"name": "kept2", "display_name": "Kept 2", "description": "", "system_prompt": "", "model": "m2", "vision_model": "",
		"reasoning_effort": "high", "temperature": 0.0, "tts_enabled": false, "tts_voice": "", "tts_style": "", "tts_style_prompt": "",
		"avatar_head": "ratchet", "avatar_config": "", "context_window": 0.0, "default_cwd": "/workspace/b",
		"env": map[string]any{}, "disabled_skills": []any{}, "archived": true, "disable_auto_tasks": false,
	}
	follows := map[string]string{"env": "bash_writes_note", "tts_style": "tts_style_prompt"}
	for name, value := range second {
		if rec := f.do(f.alice.ID, http.MethodPut, path, first); rec.Code != http.StatusOK {
			t.Fatalf("set all: %d %s", rec.Code, rec.Body.String())
		}
		before := settingsOf(t, f.do(f.alice.ID, http.MethodGet, path, nil).Body.Bytes())
		for key, want := range first {
			if !reflect.DeepEqual(before[key], want) {
				t.Fatalf("%s is %v, not %v", key, before[key], want)
			}
		}
		if rec := f.do(f.alice.ID, http.MethodPut, path, map[string]any{name: value}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		after := settingsOf(t, f.do(f.alice.ID, http.MethodGet, path, nil).Body.Bytes())
		for key := range before {
			if key != name && key != follows[name] && !reflect.DeepEqual(after[key], before[key]) {
				t.Errorf("a save of %s alone changed %s from %v to %v", name, key, before[key], after[key])
			}
		}
		if got := after[name]; !reflect.DeepEqual(got, value) && !(got == nil && value == "") && name != "tts_style_prompt" && name != "context_window" {
			t.Errorf("%s is %v, not %v", name, got, value)
		}
	}
}

// TestClearedBotSettings: an empty working directory and temperature 0 are the defaults, and
// null, like a field that is left out, changes nothing.
func TestClearedBotSettings(t *testing.T) {
	f := newSandboxImageFixture(t)
	pod := decodePod(t, f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "clear"}))
	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{"name": "b", "temperature": 0.3, "default_cwd": "/workspace/a", "description": "d"})
	path := "/api/bots/" + settingsOf(t, rec.Body.Bytes())["id"].(string)
	bot := settingsOf(t, f.do(f.alice.ID, http.MethodGet, path, nil).Body.Bytes())
	for _, tc := range []struct {
		body        map[string]any
		temperature float64
		cwd         string
	}{
		{map[string]any{"temperature": nil, "default_cwd": nil}, 0.3, "/workspace/a"},
		{map[string]any{"default_cwd": ""}, 0.3, "/workspace"},
		{map[string]any{"default_cwd": "/workspace/b"}, 0.3, "/workspace/b"},
		{map[string]any{"temperature": 0}, 0, "/workspace/b"},
		{map[string]any{"default_cwd": "  "}, 0, "/workspace"},
	} {
		answer := settingsOf(t, f.do(f.alice.ID, http.MethodPut, path, tc.body).Body.Bytes())
		for _, got := range []map[string]any{answer, settingsOf(t, f.do(f.alice.ID, http.MethodGet, path, nil).Body.Bytes())} {
			bot["temperature"], bot["default_cwd"] = tc.temperature, tc.cwd
			if !reflect.DeepEqual(got, bot) {
				t.Errorf("%v:\n%v, want\n%v", tc.body, got, bot)
			}
		}
	}
}

// TestSettingsEventsAreWhole: the event for a saved bot or Pod has what the API derives, so
// that another window can take the whole record from it.
func TestSettingsEventsAreWhole(t *testing.T) {
	f := newSandboxImageFixture(t)
	pod := decodePod(t, f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "events"}))
	var bots []model.Bot
	if err := json.Unmarshal(f.do(f.alice.ID, http.MethodGet, "/api/pods/"+pod.ID+"/bots", nil).Body.Bytes(), &bots); err != nil || len(bots) == 0 {
		t.Fatalf("bots: %v, %d", err, len(bots))
	}
	web := httptest.NewServer(f.srv)
	defer web.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+"/api/events", nil)
	req.Header.Set("X-Forwarded-User", f.alice.ID)
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	lines := bufio.NewScanner(stream.Body)
	lines.Buffer(nil, 1<<20)
	event := func(kind string) map[string]any {
		t.Helper()
		for lines.Scan() {
			data, ok := strings.CutPrefix(lines.Text(), "data: ")
			if !ok {
				continue
			}
			if ev := settingsOf(t, []byte(data)); ev["type"] == kind {
				return ev["payload"].(map[string]any)
			}
		}
		t.Fatalf("no %s: %v", kind, lines.Err())
		return nil
	}
	env := map[string]string{"GIT_SSH_COMMAND": "ssh -F $X"}
	want := bashgate.SSHWriteNote(env)
	for path, kind := range map[string]string{"/api/bots/" + bots[0].ID: "bot_updated", "/api/pods/" + pod.ID: "pod_updated"} {
		if rec := f.do(f.alice.ID, http.MethodPut, path, map[string]any{"env": env}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		got := event(kind)
		if want == "" || got["bash_writes_note"] != want || got["env"].(map[string]any)["GIT_SSH_COMMAND"] != env["GIT_SSH_COMMAND"] || got["created_at"] == nil {
			t.Errorf("%s: %v", kind, got)
		}
	}
	// A saved bash policy sends the same record of the Pod as a save of the Pod.
	f.sb.mu.Lock()
	f.sb.quotaCPUs, f.sb.quotaMemMB = 1.5, 512
	f.sb.mu.Unlock()
	saves := []map[string]any{}
	for path, body := range map[string]map[string]any{"/bash-approval-policy": {"mode": "all"}, "": {"env": env, "bash_approval_policy": map[string]any{"mode": "all"}}} {
		if rec := f.do(f.alice.ID, http.MethodPut, "/api/pods/"+pod.ID+path, body); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		got := event("pod_updated")
		for got["created_at"] == nil { // a count of approvals alone
			got = event("pod_updated")
		}
		if got["quota_cpu_cap"] != 1.5 || got["quota_memory_cap_mb"] != 512.0 {
			t.Errorf("%q: %v", path, got)
		}
		delete(got, "updated_at")
		saves = append(saves, got)
	}
	if !reflect.DeepEqual(saves[0], saves[1]) {
		t.Errorf("not the same fields:\n%v\n%v", saves[0], saves[1])
	}
}

// TestBashPolicySaveWithHungSandbox: a sandbox that does not say the quota caps holds neither
// the answer up for long nor another save, and the policy is stored before it is asked.
func TestBashPolicySaveWithHungSandbox(t *testing.T) {
	env := newStaleEnv(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	asked, hung := make(chan struct{}, 10), make(chan struct{})
	defer close(hung)
	env.sb.quotaCPUs = 1.5
	env.sb.onStatus = func() { asked <- struct{}{}; <-hung }
	old := len(env.hub.events())
	answers := make(chan *httptest.ResponseRecorder, 2)
	for i, mode := range []string{"all", "off"} { // the second while the first waits
		go func() {
			answers <- env.put("/api/pods/"+pod.ID+"/bash-approval-policy", `{"mode":"`+mode+`"}`)
		}()
		if i == 0 {
			select {
			case <-asked:
			case rec := <-answers:
				t.Fatalf("answered before the sandbox was asked: %d %s", rec.Code, rec.Body)
			case <-time.After(20 * time.Second):
				t.Fatal("the sandbox is not asked")
			}
		}
		stored := func() bool {
			p, err := env.st.GetPod(t.Context(), pod.ID)
			return err == nil && p.BashApprovalPolicy != nil && p.BashApprovalPolicy.Mode == mode
		}
		for wait := 0; !stored(); wait++ {
			if i == 0 || wait > 1000 || len(answers) > 0 {
				t.Fatalf("%s is not stored while the sandbox is asked", mode)
			}
			time.Sleep(time.Millisecond)
		}
	}
	for range 2 {
		select {
		case rec := <-answers:
			if rec.Code != http.StatusOK {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		case <-time.After(20 * time.Second): // the limit is 2 s
			t.Fatal("the answer waits for the sandbox")
		}
	}
	saved := 0
	for _, ev := range env.hub.events()[old:] {
		if p, ok := ev.Payload.(model.Pod); ok && ev.Type == "pod_updated" {
			saved++
			if p.QuotaCPUCap != 0 || p.BashApprovalPolicy == nil {
				t.Errorf("event: %v CPUs, %+v", p.QuotaCPUCap, p.BashApprovalPolicy)
			}
		}
	}
	if saved != 2 {
		t.Errorf("%d events with the Pod, want 2", saved)
	}
}

// TestSlowSaveSendsNoOlderPod: of two saves, the first waits longer for the sandbox and sends
// its event last. That has the newer settings too.
func TestSlowSaveSendsNoOlderPod(t *testing.T) {
	for path, body := range map[string]string{"/bash-approval-policy": `{"mode":"all"}`, "": `{"bash_approval_policy":{"mode":"all"}}`} {
		env := newStaleEnv(t)
		pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
		if err != nil {
			t.Fatal(err)
		}
		path = "/api/pods/" + pod.ID + path
		asked, release := make(chan struct{}), make(chan struct{})
		var first sync.Once
		env.sb.quotaCPUs = 1.5
		env.sb.onStatus = func() { first.Do(func() { close(asked); <-release }) }
		old := len(env.hub.events())
		slow := make(chan *httptest.ResponseRecorder, 1)
		go func() { slow <- env.put(path, body) }()
		select {
		case <-asked:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: the sandbox is not asked", path)
		}
		// By the store, as a request would wait for the same sync.Once.
		newer := &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff}
		_, saved, err := env.st.EditPod(t.Context(), pod.ID, func(model.Pod) (model.PodChange, error) {
			return model.PodChange{BashApprovalPolicy: &newer}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		env.hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: pod.ID, Payload: saved})
		close(release)
		if rec := <-slow; rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mode":"all"`) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
		var modes []string
		var last model.Pod
		for _, ev := range env.hub.events()[old:] {
			if p, ok := ev.Payload.(model.Pod); ok && ev.Type == "pod_updated" {
				modes, last = append(modes, p.BashApprovalPolicy.Mode), p
			}
		}
		if !slices.Equal(modes, []string{"off", "off"}) || last.QuotaCPUCap != 1.5 {
			t.Errorf("%s: events with %v, %v CPUs", path, modes, last.QuotaCPUCap)
		}
	}
}

// TestImageSettingsKeepWhatIsLeftOut: as for a bot; only the model of another server goes.
func TestImageSettingsKeepWhatIsLeftOut(t *testing.T) {
	f := newSandboxImageFixture(t)
	sealer, err := secrets.NewFromKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.st.SetSealer(sealer)
	put := func(body map[string]any) model.AccountImageSettingsResponse {
		t.Helper()
		rec := f.do(f.alice.ID, http.MethodPut, "/api/account/image-settings", body)
		var got model.AccountImageSettingsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%v: %d %s", body, rec.Code, rec.Body.String())
		}
		return got
	}
	const at = "http://127.0.0.1:1/v1"
	for _, tc := range []struct {
		body       map[string]any
		url, model string
		key        bool
	}{
		{map[string]any{"image_base_url": at, "image_model": "one", "image_api_key": "sk-aaaaaaaa1111"}, at, "one", true},
		{map[string]any{"image_model": "two"}, at, "two", true},
		{map[string]any{"image_api_key": "sk-aaaaaaaa2222"}, at, "two", true},
		{map[string]any{"image_base_url": at + "/x"}, at + "/x", "two", true},
		{map[string]any{"clear_api_key": true}, at + "/x", "two", false},
		{map[string]any{"image_base_url": "http://127.0.0.1:2/v1"}, "http://127.0.0.1:2/v1", "", false},
	} {
		if got := put(tc.body); got.ImageBaseURL != tc.url || got.ImageModel != tc.model || got.HasAPIKey != tc.key {
			t.Errorf("%v: %+v", tc.body, got)
		}
	}
}

// TestPodLockedDuringSaveIsShownLocked: a Pod that is locked while its save waits for the
// sandbox is not shown unlocked again by the event.
func TestPodLockedDuringSaveIsShownLocked(t *testing.T) {
	for path, body := range map[string]string{"/bash-approval-policy": `{"mode":"all"}`, "": `{"display_name":"Two"}`} {
		b := newBootAPI(t)
		pod := b.newPod(model.Pod{ID: "enc", Encrypted: true})
		b.vt.UnlockPodWithDEK(pod, make([]byte, 32))
		b.do("owner", http.MethodPut, "/api/pods/enc", `{"env":{"KEY":"sesame"}}`, http.StatusOK)
		b.sb.onStatus = func() { b.vt.LockPod("enc") }
		events, stop := b.hub.Subscribe()
		b.do("owner", http.MethodPut, "/api/pods/enc"+path, body, http.StatusOK)
		seen := false
		for len(events) > 0 {
			if p, ok := (<-events).Payload.(model.Pod); ok {
				seen = true
				if !p.Locked || p.Env["KEY"] == "sesame" {
					t.Errorf("%q: locked %v, env %v", path, p.Locked, p.Env)
				}
			}
		}
		stop()
		if !seen {
			t.Errorf("%q: no event with the Pod", path)
		}
	}
}

// TestTemperatureRange: a temperature that no server of models takes is refused, 0 is the
// model's default, and one that an older version stored keeps no other setting from being saved.
func TestTemperatureRange(t *testing.T) {
	env := newStaleEnv(t)
	pod := env.makePod(t, "p")
	bot := env.makeBot(t, pod, "b")
	path := "/api/bots/" + bot.ID
	stored := func() float64 {
		b, err := env.st.GetBot(t.Context(), bot.ID)
		if err != nil {
			t.Fatal(err)
		}
		return b.Temperature
	}
	for i, c := range []struct {
		sent string
		ok   bool
	}{{"0.4", true}, {"-0.1", false}, {"2.01", false}, {"1e300", false}, {"2", true}, {"0", true}} {
		before := stored()
		put := env.put(path, `{"temperature":`+c.sent+`}`)
		post := env.do(t, http.MethodPost, "/api/pods/"+pod.ID+"/bots", fmt.Sprintf(`{"name":"n%d","temperature":%s}`, i, c.sent))
		want := before
		if c.ok {
			want, _ = strconv.ParseFloat(c.sent, 64)
		}
		if (put.Code == http.StatusOK) != c.ok || (post.Code == http.StatusCreated) != c.ok || stored() != want {
			t.Errorf("%s: %d, %d, stored %v", c.sent, put.Code, post.Code, stored())
		}
		if !c.ok && (put.Code != http.StatusBadRequest || post.Code != http.StatusBadRequest || !strings.Contains(put.Body.String(), "from 0 to 2, and 0 means")) {
			t.Errorf("%s: %d %s, %d", c.sent, put.Code, put.Body, post.Code)
		}
	}
	old := 5.0
	if _, _, err := env.st.EditBot(t.Context(), bot.ID, func(model.Bot) (model.BotChange, error) { return model.BotChange{Temperature: &old}, nil }); err != nil {
		t.Fatal(err)
	}
	if rec := env.put(path, `{"temperature":5,"description":"x"}`); rec.Code != http.StatusOK || stored() != 5 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}
