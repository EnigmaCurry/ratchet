package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// podRow returns the row of the Pod as it is in the database, by column.
func podRow(t *testing.T, st *SQLiteStore, id string) map[string]string {
	t.Helper()
	rows, err := st.db.Query(`SELECT * FROM pods WHERE id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	values, into := make([]any, len(names)), make([]any, len(names))
	for i := range values {
		into[i] = &values[i]
	}
	if !rows.Next() || rows.Scan(into...) != nil {
		t.Fatalf("no row of %s", id)
	}
	row := map[string]string{}
	for i, name := range names {
		row[name] = fmt.Sprintf("%s|%v", values[i], values[i])
	}
	return row
}

// TestEditPodWritesOnlyWhatIsNamed: each setting alone, to a value and to its empty value,
// changes its own columns.
func TestEditPodWritesOnlyWhatIsNamed(t *testing.T) {
	ctx := context.Background()
	egress, policy := &model.PodEgressPolicy{Mode: "offline"}, &model.PodBashApprovalPolicy{Mode: "all"}
	var noEgress *model.PodEgressPolicy
	var noPolicy *model.PodBashApprovalPolicy
	for _, encrypted := range []bool{false, true} {
		st := newTestStore(t)
		kr := &staticKeyring{keys: map[string][]byte{}}
		kr.unlock("p", make([]byte, 32))
		st.SetKeyring(kr)
		if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", DisplayName: "One", Encrypted: encrypted,
			ExtraPackages: []string{"jq"}, EgressPolicy: &model.PodEgressPolicy{Mode: "strict"}, BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "rules"},
			Env: map[string]string{"A": "1"}, DisabledSkills: []string{"x"}, Privileged: true, AllowPrivilegedMessages: true, AllowedPrivilegedPods: []string{"y"},
			IdleReapSeconds: 60, CPULimit: 1, MemoryLimitMB: 512, SSHEnabled: true, SpeechEnabled: true, AutoLockSeconds: 600, SortOrder: 3}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.SetPodSandboxImage(ctx, "p", "example.org/a:1", "u-admin"); err != nil {
			t.Fatal(err)
		}
		named := map[string]bool{}
		for _, tc := range []struct {
			change  model.PodChange
			columns string
		}{
			{model.PodChange{}, ""},
			{model.PodChange{DisplayName: new("Two")}, "display_name"},
			{model.PodChange{SandboxImage: new("example.org/a:1"), SandboxImageSetBy: new("u-other")}, ""}, // it has it
			{model.PodChange{SandboxImageSetBy: new("u-other")}, "sandbox_image_set_by"},
			{model.PodChange{SandboxImage: new("example.org/b:1"), SandboxImageSetBy: new("u-admin")}, "sandbox_image,sandbox_image_set_by"},
			{model.PodChange{SandboxImage: new("example.org/c:1")}, "sandbox_image,sandbox_image_set_by"},
			{model.PodChange{ExtraPackages: &[]string{"git"}}, "extra_packages"},
			{model.PodChange{ExtraPackages: new([]string)}, "extra_packages"},
			{model.PodChange{EgressPolicy: &egress}, "egress_policy"},
			{model.PodChange{EgressPolicy: &noEgress}, "egress_policy"},
			{model.PodChange{BashApprovalPolicy: &policy}, "bash_approval_policy"},
			{model.PodChange{BashApprovalPolicy: &noPolicy}, "bash_approval_policy"},
			{model.PodChange{Env: &map[string]string{"B": "2"}}, "env_json"},
			{model.PodChange{Env: new(map[string]string)}, "env_json"},
			{model.PodChange{DisabledSkills: &[]string{"z"}}, "disabled_skills_json"},
			{model.PodChange{DisabledSkills: new([]string)}, "disabled_skills_json"},
			{model.PodChange{Privileged: new(false)}, "privileged"},
			{model.PodChange{AllowPrivilegedMessages: new(false)}, "allow_privileged_messages"},
			{model.PodChange{AllowedPrivilegedPods: new([]string)}, "allowed_privileged_pods_json"},
			{model.PodChange{IdleReapSeconds: new(90)}, "idle_reap_seconds"},
			{model.PodChange{CPULimit: new(0.0)}, "cpu_limit"},
			{model.PodChange{MemoryLimitMB: new(int64(0))}, "memory_limit_mb"},
			{model.PodChange{SSHEnabled: new(false)}, "ssh_enabled"},
			{model.PodChange{SpeechEnabled: new(false)}, "speech_enabled"},
			{model.PodChange{AutoLockSeconds: new(700)}, "auto_lock_seconds"},
			{model.PodChange{SortOrder: new(9)}, "sort_order"},
		} {
			was, want := podRow(t, st, "p"), tc.columns
			stored, err := st.GetPod(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			before, after, err := st.EditPod(ctx, "p", func(current model.Pod) (model.PodChange, error) {
				if !reflect.DeepEqual(current, stored) {
					t.Errorf("edited %+v, stored is %+v", current, stored)
				}
				return tc.change, nil
			})
			now, gerr := st.GetPod(ctx, "p")
			if err != nil || gerr != nil || !reflect.DeepEqual(before, stored) || !reflect.DeepEqual(after, now) {
				t.Fatalf("%s: %v, %v\nbefore %+v\nstored %+v\nafter %+v\nnow %+v", want, err, gerr, before, stored, after, now)
			}
			var changed []string
			for column, value := range podRow(t, st, "p") {
				if was[column] != value {
					changed = append(changed, column)
				}
			}
			slices.Sort(changed)
			if got := strings.Join(changed, ","); got != want {
				t.Errorf("encrypted %v: changed %q, want %q", encrypted, got, want)
			}
			// The value is the one named.
			c, pod := reflect.ValueOf(tc.change), reflect.ValueOf(now)
			for i := range c.NumField() {
				name := c.Type().Field(i).Name
				if c.Field(i).IsNil() || want == "" {
					continue
				}
				named[name] = true
				got, value := pod.FieldByName(name), c.Field(i).Elem()
				if empty := (value.Kind() == reflect.Slice || value.Kind() == reflect.Map) && value.Len() == 0; empty && got.Len() == 0 {
					continue
				}
				if !reflect.DeepEqual(got.Interface(), value.Interface()) && !(name == "EgressPolicy" && !value.IsNil() && now.EgressPolicy.Mode == egress.Mode) {
					t.Errorf("%s is %+v, want %+v", name, got, value)
				}
			}
		}
		if n := reflect.TypeFor[model.PodChange]().NumField(); len(named) != n {
			t.Errorf("tried %d of %d settings", len(named), n)
		}
		if pod, _ := st.GetPod(ctx, "p"); pod.SandboxImageSetBy != "" {
			t.Errorf("a new image is approved by %q", pod.SandboxImageSetBy)
		}
	}
}

// TestEditPodRefuses: an edit that fails, or that the store cannot write, changes nothing.
func TestEditPodRefuses(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	kr := &staticKeyring{keys: map[string][]byte{}}
	kr.unlock("p", make([]byte, 32))
	st.SetKeyring(kr)
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", Encrypted: true, Env: map[string]string{"A": "1"},
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: "rules"}}); err != nil {
		t.Fatal(err)
	}
	edit := func(id string, c model.PodChange, fail error) error {
		_, _, err := st.EditPod(ctx, id, func(model.Pod) (model.PodChange, error) { return c, fail })
		return err
	}
	was, mine := podRow(t, st, "p"), errors.New("mine")
	if err := edit("p", model.PodChange{DisplayName: new("Two")}, mine); err != mine {
		t.Error(err)
	}
	if err := edit("p", model.PodChange{DisplayName: new("Two"), ExtraPackages: &[]string{"not a package"}}, nil); err == nil {
		t.Error("took a bad package")
	}
	bad := &model.PodEgressPolicy{Mode: "none such"}
	if err := edit("p", model.PodChange{DisplayName: new("Two"), EgressPolicy: &bad}, nil); err == nil {
		t.Error("took a bad policy")
	}
	for _, id := range []string{"none", " "} {
		if err := edit(id, model.PodChange{DisplayName: new("Two")}, nil); err == nil || id == "none" && !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", id, err)
		}
	}
	kr.lock("p")
	all := &model.PodBashApprovalPolicy{Mode: "all"}
	if err := edit("p", model.PodChange{DisplayName: new("Two"), Env: &map[string]string{"A": "2"}}, nil); !errors.Is(err, model.ErrPodLocked) {
		t.Error(err)
	}
	if err := edit("p", model.PodChange{DisplayName: new("Two"), BashApprovalPolicy: &all}, nil); !errors.Is(err, model.ErrPodLocked) {
		t.Error(err)
	}
	if now := podRow(t, st, "p"); !reflect.DeepEqual(now, was) {
		t.Errorf("changed %v\nwas %v", now, was)
	}
}

// TestEditPodsAtTheSameTime: no edit is lost that was made from what is stored, also not
// between two processes with the same database.
func TestEditPodsAtTheSameTime(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	var stores [2]*SQLiteStore
	for i := range stores {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		stores[i] = st
	}
	if _, err := stores[0].CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", IdleReapSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	const each = 25
	var wg sync.WaitGroup
	for _, st := range stores {
		for range 2 {
			wg.Go(func() {
				for range each {
					if _, _, err := st.EditPod(ctx, "p", func(current model.Pod) (model.PodChange, error) {
						return model.PodChange{IdleReapSeconds: new(current.IdleReapSeconds + 1)}, nil
					}); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	wg.Wait()
	if pod, err := stores[0].GetPod(ctx, "p"); err != nil || pod.IdleReapSeconds != 1+4*each {
		t.Errorf("%d, %v; want %d", pod.IdleReapSeconds, err, 1+4*each)
	}
}

// nthDone is a context that calls then when it is asked for its channel for the nth time,
// which the database does before each step.
type nthDone struct {
	context.Context
	mu   sync.Mutex
	n    int
	then func()
}

func (c *nthDone) Done() <-chan struct{} {
	c.mu.Lock()
	c.n--
	now := c.n == 0
	c.mu.Unlock()
	if now {
		c.then()
	}
	return c.Context.Done()
}

// TestUnlockKeepsWhatIsStoredMeanwhile: the unlock of a Pod seals plaintext of old versions,
// but whenever another value is stored while it does so, that stays.
func TestUnlockKeepsWhatIsStoredMeanwhile(t *testing.T) {
	ctx := context.Background()
	path, dek := filepath.Join(t.TempDir(), "r.db"), make([]byte, 32)
	kr := &staticKeyring{keys: map[string][]byte{}}
	kr.unlock("p", dek)
	var stores [2]*SQLiteStore // the second stores: the first has one connection
	for i := range stores {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		st.SetKeyring(kr)
		stores[i] = st
	}
	st := stores[0]
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", Encrypted: true}); err != nil {
		t.Fatal(err)
	}
	policy := &model.PodBashApprovalPolicy{Mode: "all"}
	for _, tc := range []struct {
		column, plain string
		seal          func(context.Context, string, []byte) error
		change        model.PodChange
		value         func(pod model.Pod) string
		old, new      string
	}{
		{"env_json", `{"A":"old"}`, st.migrateEnvConfigs, model.PodChange{Env: &map[string]string{"A": "new"}},
			func(pod model.Pod) string { return pod.Env["A"] }, "old", "new"},
		{"bash_approval_policy", `{"mode":"rules"}`, st.migrateBashApprovalPolicy, model.PodChange{BashApprovalPolicy: &policy},
			func(pod model.Pod) string { return pod.BashApprovalPolicy.Mode }, "rules", "all"},
	} {
		// stored returns the value after an unlock, with another stored at its nth step.
		stored := func(nth int) (value string, meanwhile bool) {
			t.Helper()
			if _, err := st.db.Exec(`UPDATE pods SET `+tc.column+` = ? WHERE id = 'p'`, tc.plain); err != nil {
				t.Fatal(err)
			}
			if err := tc.seal(&nthDone{Context: ctx, n: nth, then: func() {
				meanwhile = true
				if _, _, err := stores[1].EditPod(ctx, "p", func(model.Pod) (model.PodChange, error) { return tc.change, nil }); err != nil {
					t.Error(err)
				}
			}}, "p", dek); err != nil {
				t.Fatal(err)
			}
			if raw := podRow(t, st, "p")[tc.column]; !strings.HasPrefix(raw, "enc:") {
				t.Errorf("%s: not sealed: %s", tc.column, raw)
			}
			pod, err := st.GetPod(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			return tc.value(pod), meanwhile
		}
		if got, _ := stored(0); got != tc.old {
			t.Errorf("%s: %q after an unlock, want %q", tc.column, got, tc.old)
		}
		steps := 0
		for {
			got, meanwhile := stored(steps + 1)
			if !meanwhile {
				break
			}
			if steps++; got != tc.new {
				t.Errorf("%s: another value stored at step %d of the unlock: now %q, want %q", tc.column, steps, got, tc.new)
			}
		}
		if steps < 2 {
			t.Errorf("%s: only %d steps", tc.column, steps)
		}
	}
}

// TestUnlockKeepsWhatIsStoredOfBots: the same for the environment and the task of a bot, each
// column by itself.
func TestUnlockKeepsWhatIsStoredOfBots(t *testing.T) {
	ctx := context.Background()
	path, dek := filepath.Join(t.TempDir(), "r.db"), make([]byte, 32)
	kr := &staticKeyring{keys: map[string][]byte{}}
	kr.unlock("p", dek)
	var stores [2]*SQLiteStore
	for i := range stores {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		st.SetKeyring(kr)
		stores[i] = st
	}
	st, other := stores[0], stores[1]
	if _, err := other.db.Exec(`PRAGMA busy_timeout = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u", Encrypted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b", PodID: "p", Name: "b"}); err != nil {
		t.Fatal(err)
	}
	const plain, now = `{"A":"old"}`, "enc:v1:stored meanwhile"
	for column, seal := range map[string]func(context.Context, string, []byte) error{"env_json": st.migrateEnvConfigs,
		"task_title": st.migrateTaskFields, "task_description": st.migrateTaskFields, "task_result": st.migrateTaskFields, "task_context_snapshot": st.migrateTaskFields} {
		steps := 0
		for nth := 1; ; nth++ {
			if _, err := st.db.Exec(`UPDATE bots SET env_json = ?1, task_title = ?1, task_description = ?1, task_result = ?1, task_context_snapshot = ?1 WHERE id = 'b'`, plain); err != nil {
				t.Fatal(err)
			}
			meanwhile := false
			if err := seal(&nthDone{Context: ctx, n: nth, then: func() {
				// Not once the unlock writes: then it has to wait.
				_, err := other.db.Exec(`UPDATE bots SET `+column+` = ? WHERE id = 'b'`, now)
				meanwhile = err == nil
			}}, "p", dek); err != nil {
				t.Fatal(err)
			}
			if !meanwhile {
				break
			}
			steps++
			var raw [5]string
			if err := st.db.QueryRow(`SELECT `+column+`, task_title, task_description, task_result, task_context_snapshot FROM bots WHERE id = 'b'`).Scan(&raw[0], &raw[1], &raw[2], &raw[3], &raw[4]); err != nil {
				t.Fatal(err)
			}
			if raw[0] != now {
				t.Errorf("%s stored at step %d of the unlock: now %q", column, nth, raw[0])
			}
			if column != "env_json" && slices.ContainsFunc(raw[:], func(v string) bool { return !strings.HasPrefix(v, "enc:v1:") }) {
				t.Errorf("%s stored at step %d of the unlock: not all sealed: %q", column, nth, raw)
			}
		}
		if steps < 3 {
			t.Errorf("%s: only %d steps", column, steps)
		}
	}
}
