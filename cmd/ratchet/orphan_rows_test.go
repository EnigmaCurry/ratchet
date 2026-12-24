package main

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestDoctorOrphanRows(t *testing.T) {
	ctx := context.Background()
	cfg, st := orphanDB(t)
	defer st.Close()
	kr := vault.New()
	st.SetKeyring(kr)
	check := func(status string, parts ...string) {
		t.Helper()
		lines := orphanRowsDoctorChecks(ctx, cfg)
		for _, l := range lines {
			t.Logf("[%s] %-22s %s", l.Status, l.Name, l.Detail)
			for _, secret := range []string{"SECRET", "id-", "k1", "kkkk"} {
				if strings.Contains(l.Detail, secret) {
					t.Errorf("doctor prints %q", secret)
				}
			}
		}
		if lines[0].Status != status {
			t.Errorf("status %s, want %s", lines[0].Status, status)
		}
		for i, p := range parts {
			if i >= len(lines) || !strings.Contains(lines[i].Detail, p) {
				t.Errorf("line %d lacks %q: %+v", i, p, lines)
			}
		}
	}
	check("PASS", "no rows left over")

	for _, id := range []string{"id-plain", "id-sealed"} {
		pod, err := st.CreatePod(ctx, model.Pod{ID: id, Slug: "secret-" + id[3:], DisplayName: "SECRET", Encrypted: id == "id-sealed", EncryptedDEK: "SECRET", AutoLockSeconds: 3600})
		if err != nil {
			t.Fatal(err)
		}
		if pod.Encrypted {
			kr.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
		}
		bot, err := st.CreateBot(ctx, model.Bot{ID: id + "-bot", PodID: id, Name: "b", DisplayName: "SECRET"})
		if err != nil {
			t.Fatal(err)
		}
		for range 6 {
			if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: id, Role: "user", Content: "SECRET"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", Prompt: "SECRET", NextRunAt: time.Now().Add(time.Hour), Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := st.CreateBot(ctx, model.Bot{PodID: "p1", Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: kept.ID, PodID: "p1", Role: "user", Content: "SECRET", SenderPodID: "id-plain"}); err != nil {
		t.Fatal(err)
	}
	check("PASS")

	db, err := sql.Open("sqlite", cfg.DBPath) // without foreign keys
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	remove := func(id string) {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM pods WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	remove("id-sealed")
	check("WARN", "bots: 1 row of 1 deleted Pod; messages: 6 rows of 1 deleted Pod; schedules: 1 row of 1 deleted Pod. ")
	remove("id-plain")

	// Another process is in the middle of a write.
	if _, err := db.Exec(`BEGIN IMMEDIATE; UPDATE bots SET archived = 1`); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	check("WARN", "bots: 2 rows of 2 deleted Pods; messages: 12 rows of 2 deleted Pods; schedules: 2 rows of 2 deleted Pods. ", "messages: 1 row of 1 deleted Pod. These are in use")
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("doctor waited %v for a writer", d)
	}
	if _, err := db.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if status, _ := doctorStatus(t, cfg, orphanRowsCheck); status == "" {
		t.Error("doctor does not run the check")
	}
	if _, err := db.Exec(`CREATE TABLE odd (a TEXT, b TEXT, FOREIGN KEY (a, b) REFERENCES bots(id, name))`); err != nil {
		t.Fatal(err)
	}
	check("WARN", "", "", "not checked in full: odd. ")
	n := 0
	if err := db.QueryRow(`SELECT count(*) FROM messages`).Scan(&n); err != nil || n != 13 {
		t.Errorf("%d messages after doctor, %v; want all 13", n, err)
	}

	defer func(d time.Duration) { orphanRowsTimeout = d }(orphanRowsTimeout)
	orphanRowsTimeout = time.Nanosecond
	check("INFO", "not done after")
	cfg.DBPath += "-none"
	check("INFO", "no database yet")
	if _, err := os.Stat(cfg.DBPath); err == nil {
		t.Error("doctor made a database")
	}
}
