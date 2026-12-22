package model

import (
	"strings"
	"testing"
)

func TestIsToolResultError(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"error: file not found", true},
		{"error: timeout\nextra line", true},
		{"exit_code: 1\nfailed\n", true},
		{"exit_code: 127\njq: command not found\n", true},
		{"exit_code: -1", true},
		{"exit_code: 0\nall good\n", false},
		{"1: package main\n", false},
		{"", false},
		{"not an error: text", false},
	} {
		if got := IsToolResultError(tc.content); got != tc.want {
			t.Fatalf("IsToolResultError(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

func TestTaskEventPayloadFormatForPrompt(t *testing.T) {
	userPayload := TaskEventPayload{
		TaskID:    "task-1",
		TaskTitle: "Install jq",
		Action:    TaskActionCompleted,
		Summary:   "Installed jq 1.7",
		Output:    "/usr/bin/jq",
	}
	gotUser := userPayload.FormatForPrompt()
	if !strings.Contains(gotUser, "do NOT repeat, quote, or copy-paste the task's deliverable verbatim") {
		t.Fatalf("user completion prompt missing non-repeat guidance: %s", gotUser)
	}
	if strings.Contains(gotUser, "send_bot_message") {
		t.Fatalf("user completion prompt must not tell parent to send_bot_message: %s", gotUser)
	}

	peerPayload := TaskEventPayload{
		TaskID:         "task-2",
		TaskTitle:      "Render logo",
		Action:         TaskActionCompleted,
		Summary:        "Rendered logo.png",
		Output:         "/workspace/logo.png",
		RequesterBotID: "bot-admin",
		RequesterName:  "ops/admin",
	}
	gotPeer := peerPayload.FormatForPrompt()
	if !strings.Contains(gotPeer, `requested by peer bot "ops/admin"`) {
		t.Fatalf("peer completion prompt missing requester name: %s", gotPeer)
	}
	if !strings.Contains(gotPeer, `send_bot_message(to_bot="ops/admin", ...)`) {
		t.Fatalf("peer completion prompt missing send_bot_message instruction: %s", gotPeer)
	}
	if strings.Contains(gotPeer, "do NOT repeat") {
		t.Fatalf("peer completion prompt must NOT tell parent not to repeat deliverable: %s", gotPeer)
	}

	taskPeerPayload := peerPayload
	taskPeerPayload.RequesterTaskID = "admin-task-9"
	gotTaskPeer := taskPeerPayload.FormatForPrompt()
	if !strings.Contains(gotTaskPeer, `reply_to_task="admin-task-9"`) {
		t.Fatalf("task-initiated peer completion prompt missing reply_to_task hint: %s", gotTaskPeer)
	}

	unreachablePayload := TaskEventPayload{
		TaskID:               "task-3",
		TaskTitle:            "Archived requester job",
		Action:               TaskActionCompleted,
		Summary:              "Finished",
		RequesterUnreachable: true,
	}
	gotUnreachable := unreachablePayload.FormatForPrompt()
	if !strings.Contains(gotUnreachable, "do NOT repeat, quote, or copy-paste the task's deliverable verbatim") {
		t.Fatalf("unreachable requester prompt must fall back to user-requested wording: %s", gotUnreachable)
	}
	if !strings.Contains(gotUnreachable, "requesting peer bot is no longer reachable") {
		t.Fatalf("unreachable requester prompt missing unreachable note: %s", gotUnreachable)
	}
	if strings.Contains(gotUnreachable, "send_bot_message") {
		t.Fatalf("unreachable requester prompt must not instruct send_bot_message: %s", gotUnreachable)
	}
}
