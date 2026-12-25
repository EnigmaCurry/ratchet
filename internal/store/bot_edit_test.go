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

func botRow(t *testing.T, s *SQLiteStore, id string) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT * FROM bots WHERE id = ?`, id)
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
		row[name] = fmt.Sprint(values[i])
	}
	return row
}

// TestEditBotWritesOnlyWhatIsNamed: each setting alone changes its own column, to the value
// named and to its empty value.
func TestEditBotWritesOnlyWhatIsNamed(t *testing.T) {
	ctx := context.Background()
	columns := map[string]string{"Env": "env_json", "DisabledSkills": "disabled_skills_json", "LLMModelID": "llm_model_id",
		"VisionLLMModelID": "vision_llm_model_id", "TaskLLMModelID": "task_llm_model_id",
		"TTSEnabled": "tts_enabled", "TTSVoice": "tts_voice", "TTSStyle": "tts_style", "TTSStylePrompt": "tts_style_prompt"}
	bothPods(t, func(t *testing.T, s *SQLiteStore, pod model.Pod) {
		bot := mustCreateBot(t, s, pod.ID, "b")
		kind := reflect.TypeFor[model.BotChange]()
		for i := range kind.NumField() {
			field := kind.Field(i)
			column := columns[field.Name]
			if column == "" { // DisplayName: display_name
				for j, r := range field.Name {
					if r >= 'A' && r <= 'Z' && j > 0 {
						column += "_"
					}
					column += strings.ToLower(string(r))
				}
			}
			for _, empty := range []bool{false, true} {
				value := reflect.New(field.Type.Elem())
				if !empty || field.Name == "Name" { // which cannot be empty
					switch v := value.Interface().(type) {
					case *string:
						*v = "new-" + fmt.Sprint(empty)
					case *bool:
						*v = true
					case *int:
						*v = 7
					case *float64:
						*v = 0.25
					case *map[string]string:
						*v = map[string]string{"A": "SECRET"}
					case *[]string:
						*v = []string{"x"}
					default:
						t.Fatalf("no value for %s", field.Name)
					}
				}
				var c model.BotChange
				reflect.ValueOf(&c).Elem().Field(i).Set(value)
				was, before := botRow(t, s, bot.ID), model.Bot{}
				before, _ = s.GetBot(ctx, bot.ID)
				got, after, err := s.EditBot(ctx, bot.ID, func(cur model.Bot) (model.BotChange, error) {
					if !reflect.DeepEqual(cur, before) {
						t.Errorf("edited %+v, stored is %+v", cur, before)
					}
					return c, nil
				})
				after.ArchiveNotes = nil
				now, gerr := s.GetBot(ctx, bot.ID)
				if err != nil || gerr != nil || !reflect.DeepEqual(got, before) || !reflect.DeepEqual(after, now) {
					t.Fatalf("%s: %v, %v\nbefore %+v\nafter %+v\nnow %+v", field.Name, err, gerr, got, after, now)
				}
				var changed []string
				for name, v := range botRow(t, s, bot.ID) {
					if was[name] != v {
						changed = append(changed, name)
					}
				}
				if !slices.Equal(changed, []string{column}) {
					t.Errorf("%s: changed %q", field.Name, changed)
				}
				stored := reflect.ValueOf(now).FieldByName(field.Name)
				if fmt.Sprint(stored.Interface()) != fmt.Sprint(value.Elem().Interface()) {
					t.Errorf("%s is %v, want %v", field.Name, stored, value.Elem())
				}
			}
		}
		if raw := botRow(t, s, bot.ID)["env_json"]; strings.Contains(raw, "SECRET") {
			t.Errorf("the environment is stored as %s", raw)
		}
	})
}

// TestEditBotRefuses: an edit that fails, or that the store cannot write, changes nothing.
func TestEditBotRefuses(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pod := mustCreatePod(t, s, "p")
	bot, _ := mustCreateBot(t, s, pod.ID, "b"), mustCreateBot(t, s, pod.ID, "taken")
	task := mustCreateTask(t, s, bot, "one")
	was, mine := botRow(t, s, bot.ID), errors.New("mine")
	for _, tc := range []struct {
		id, name string
		fail     error
		want     string
	}{
		{bot.ID, "new", mine, "mine"},
		{bot.ID, "taken", nil, "already exists"},
		{bot.ID, "not a name", nil, "bot name"},
		{task.ID, "new", nil, "task"},
		{"none", "new", nil, ErrNotFound.Error()},
		{"", "new", nil, ErrNotFound.Error()},
	} {
		_, _, err := s.EditBot(ctx, tc.id, func(model.Bot) (model.BotChange, error) {
			return model.BotChange{Name: &tc.name, Description: new("new")}, tc.fail
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q to %q: %v, want %s", tc.id, tc.name, err, tc.want)
		}
	}
	if now := botRow(t, s, bot.ID); !reflect.DeepEqual(now, was) {
		t.Errorf("changed %v\nwas %v", now, was)
	}
}

// TestEditBotsAtTheSameTime: no edit is lost that was made from what is stored, also not
// between two processes with the same database.
func TestEditBotsAtTheSameTime(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	var stores [2]*SQLiteStore
	for i := range stores {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.db.Exec(`PRAGMA synchronous = OFF`); err != nil {
			t.Fatal(err)
		}
		stores[i] = st
	}
	bot := mustCreateBot(t, stores[0], mustCreatePod(t, stores[0], "p").ID, "b")
	const each = 10
	var wg sync.WaitGroup
	for _, st := range stores {
		for range 2 {
			wg.Go(func() {
				for range each {
					if _, _, err := st.EditBot(ctx, bot.ID, func(cur model.Bot) (model.BotChange, error) {
						return model.BotChange{ContextWindow: new(cur.ContextWindow + 1)}, nil
					}); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	wg.Wait()
	if got, err := stores[0].GetBot(ctx, bot.ID); err != nil || got.ContextWindow != bot.ContextWindow+4*each {
		t.Errorf("%d, %v; want %d more than %d", got.ContextWindow, err, 4*each, bot.ContextWindow)
	}
}
