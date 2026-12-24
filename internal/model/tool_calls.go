package model

import "strings"

// UnansweredToolCalls inspects a bot's recent ascending messages, locates the
// latest assistant message, and returns any of its ToolCalls that lack a
// matching role=="tool" result row after that assistant message, along with the
// assistant message pointer and its index in recent.
func UnansweredToolCalls(recent []Message) ([]ToolCall, *Message, int) {
	asstIdx := -1
	for i := len(recent) - 1; i >= 0; i-- {
		if recent[i].Role == "assistant" {
			asstIdx = i
			break
		}
	}
	if asstIdx < 0 {
		return nil, nil, -1
	}
	if len(recent[asstIdx].ToolCalls) == 0 {
		asst := recent[asstIdx]
		return nil, &asst, asstIdx
	}
	asst := recent[asstIdx]
	answered := make(map[string]bool, len(asst.ToolCalls))
	succeeded := make(map[string]bool, len(asst.ToolCalls))
	// Only scan tool results strictly AFTER asstIdx so sequential tool-call IDs
	// ("call_0", "0", ...) from earlier completed turns never mask a dangling
	// tool call on the crashed turn.
	for i := asstIdx + 1; i < len(recent); i++ {
		if recent[i].Role != "tool" {
			continue
		}
		id := strings.TrimSpace(recent[i].ToolCallID)
		if id == "" {
			continue
		}
		answered[id] = true
		if !IsToolResultError(recent[i].Content) {
			succeeded[id] = true
		}
	}
	// complete_task is only terminal in runTurn when it succeeded (!IsToolResultError).
	// If complete_task failed with an error, runTurn kept executing trailing
	// sibling tool calls, so any unanswered sibling must still be synthesized.
	for _, tc := range asst.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if tc.Function.Name == "complete_task" && id != "" && succeeded[id] {
			return nil, &asst, asstIdx
		}
	}
	var dangling []ToolCall
	for _, tc := range asst.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if id == "" || answered[id] {
			continue
		}
		answered[id] = true
		dangling = append(dangling, tc)
	}
	return dangling, &asst, asstIdx
}
