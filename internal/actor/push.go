package actor

import (
	"context"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/tone"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

// notifyPush forwards a push event to the optional PushNotifier, no-oping when
// push is not configured for this engine.
func (e *Engine) notifyPush(ctx context.Context, pod model.Pod, bot model.Bot, ev model.PushEvent) {
	if e.deps.PushNotifier == nil {
		return
	}
	ev.Pod = pod
	ev.Bot = bot
	e.deps.PushNotifier.NotifyBotEvent(ctx, ev)
}

// notifyToolPush maps interview_prompt / secret_prompt / user_alert tool
// results to their push kinds, building a concise, never-secret-leaking body.
func (e *Engine) notifyToolPush(ctx context.Context, pod model.Pod, bot model.Bot, savedTool model.Message, eventType string, tc toolCtx) {
	spokenFor := func(body string) (string, string) {
		if !bot.TTSEnabled {
			return "", ""
		}
		style := voiceStyleFor(bot)
		if style.Renderer == voicestyle.RendererChime {
			// Every tool prompt handled here needs the user's attention.
			return tone.ChimeAsk, e.ttsVoiceFor(bot)
		}
		return style.Finalize(cleanVoiceTagText(body)), e.ttsVoiceFor(bot)
	}
	switch eventType {
	case model.EventInterviewPrompt:
		body := "The bot is asking you some questions."
		if tc.interviewOut != nil && strings.TrimSpace(tc.interviewOut.Title) != "" {
			body = "Question: " + strings.TrimSpace(tc.interviewOut.Title)
		}
		spoken, voice := spokenFor(body)
		e.notifyPush(ctx, pod, bot, model.PushEvent{
			Kind: "interview", MessageSeq: savedTool.Seq, Body: body,
			SpokenText: spoken, TTSVoice: voice, TriggerEventType: eventType,
		})
	case model.EventSecretPrompt:
		body := "The bot needs you to provide a secret."
		if tc.secretOut != nil && strings.TrimSpace(tc.secretOut.Name) != "" {
			body = "Secret requested: " + strings.TrimSpace(tc.secretOut.Name)
		}
		spoken, voice := spokenFor(body)
		e.notifyPush(ctx, pod, bot, model.PushEvent{
			Kind: "secret", MessageSeq: savedTool.Seq, Body: body,
			SpokenText: spoken, TTSVoice: voice, TriggerEventType: eventType,
		})
	case model.EventBashApprovalPrompt:
		body := "Command approval required."
		if tc.approvalOut != nil {
			cmd := strings.TrimSpace(tc.approvalOut.Command)
			if len(cmd) > 120 {
				cmd = cmd[:120] + "…"
			}
			if cmd != "" {
				body = "Approve command: " + cmd
			}
		}
		spoken, voice := spokenFor("A bot is waiting for command approval.")
		e.notifyPush(ctx, pod, bot, model.PushEvent{
			Kind: "approval", MessageSeq: savedTool.Seq, Body: body,
			SpokenText: spoken, TTSVoice: voice, TriggerEventType: eventType,
		})
	case model.EventUserAlert:
		body := "The bot raised an alert."
		if tc.alertOut != nil {
			switch {
			case strings.TrimSpace(tc.alertOut.Title) != "" && strings.TrimSpace(tc.alertOut.Message) != "":
				body = strings.TrimSpace(tc.alertOut.Title) + ": " + strings.TrimSpace(tc.alertOut.Message)
			case strings.TrimSpace(tc.alertOut.Title) != "":
				body = strings.TrimSpace(tc.alertOut.Title)
			case strings.TrimSpace(tc.alertOut.Message) != "":
				body = strings.TrimSpace(tc.alertOut.Message)
			}
		}
		spoken, voice := spokenFor(body)
		e.notifyPush(ctx, pod, bot, model.PushEvent{
			Kind: "alert", MessageSeq: savedTool.Seq, Body: body,
			SpokenText: spoken, TTSVoice: voice, TriggerEventType: eventType,
		})
	}
}
