package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// botChange returns what makes want of the bot as a request found it. A setting that is as
// it was found is not named: a page sends such ones along, and by the time that this is
// saved someone else can have stored another value.
func botChange(found, want model.Bot) (c model.BotChange) {
	named(&c.Name, found.Name, want.Name)
	named(&c.DisplayName, found.DisplayName, want.DisplayName)
	named(&c.Description, found.Description, want.Description)
	named(&c.SystemPrompt, found.SystemPrompt, want.SystemPrompt)
	named(&c.Model, found.Model, want.Model)
	named(&c.VisionModel, found.VisionModel, want.VisionModel)
	named(&c.LLMModelID, found.LLMModelID, want.LLMModelID)
	named(&c.VisionLLMModelID, found.VisionLLMModelID, want.VisionLLMModelID)
	named(&c.TaskLLMModelID, found.TaskLLMModelID, want.TaskLLMModelID)
	named(&c.TaskShareParentContext, found.TaskShareParentContext, want.TaskShareParentContext)
	named(&c.ReasoningEffort, found.ReasoningEffort, want.ReasoningEffort)
	named(&c.Temperature, found.Temperature, want.Temperature)
	named(&c.TTSEnabled, found.TTSEnabled, want.TTSEnabled)
	named(&c.TTSVoice, found.TTSVoice, want.TTSVoice)
	named(&c.TTSStyle, found.TTSStyle, want.TTSStyle)
	named(&c.TTSStylePrompt, found.TTSStylePrompt, want.TTSStylePrompt)
	named(&c.AvatarHead, found.AvatarHead, want.AvatarHead)
	named(&c.AvatarConfig, found.AvatarConfig, want.AvatarConfig)
	named(&c.ContextWindow, found.ContextWindow, want.ContextWindow)
	named(&c.DefaultCwd, found.DefaultCwd, want.DefaultCwd)
	if !maps.Equal(found.Env, want.Env) {
		c.Env = &want.Env
	}
	if !slices.Equal(found.DisabledSkills, want.DisabledSkills) {
		c.DisabledSkills = &want.DisabledSkills
	}
	named(&c.State, found.State, want.State)
	named(&c.Archived, found.Archived, want.Archived)
	if want.SortOrder != 0 { // which it cannot be set to
		named(&c.SortOrder, found.SortOrder, want.SortOrder)
	}
	named(&c.DisableAutoTasks, found.DisableAutoTasks, want.DisableAutoTasks)
	return c
}

func named[T comparable](change **T, found, want T) {
	if want != found {
		*change = &want
	}
}

// errChangedMeanwhile: of two settings that belong together, such as an address and its key,
// a request changes one, and someone else has stored another value of the other since the
// request found it. Together they would be a pair that nobody asked for.
var errChangedMeanwhile = errors.New("the settings were changed meanwhile; load them again and retry")

// checkTogether is for settings that belong together, such as an address and its key. A
// request found them as found, and they are cur now; change makes the request's changes, and
// says whether the result holds a secret at all. The error is errChangedMeanwhile if the
// result is neither what is stored already nor what the request asked for when it came.
func checkTogether[T comparable](found, cur T, change func(*T) (secret bool)) error {
	asked, after := found, cur
	change(&asked)
	if change(&after) && after != cur && after != asked {
		return errChangedMeanwhile
	}
	return nil
}

// botModels are the settings of a bot that evaluateCrossEndpointPolicy judges together.
type botModels struct {
	llm, task string
	share     bool
}

func modelsOf(b model.Bot) botModels {
	return botModels{b.LLMModelID, b.TaskLLMModelID, b.TaskShareParentContext}
}

// errBotModelsChanged: someone else has stored other botModels since a change of them was
// judged.
var errBotModelsChanged = errors.New("the bot's models were changed since")

// saveBot stores change. If it changes the models, and they are no longer those that it
// was judged by, it returns the bot as it is with errBotModelsChanged.
func (s *Server) saveBot(ctx context.Context, botID string, judged botModels, change model.BotChange) (before, after model.Bot, err error) {
	var found model.Bot
	_, after, err = s.deps.Store.EditBot(ctx, botID, func(cur model.Bot) (model.BotChange, error) {
		found = cur
		if (change.LLMModelID != nil || change.TaskLLMModelID != nil || change.TaskShareParentContext != nil) && modelsOf(cur) != judged {
			return model.BotChange{}, errBotModelsChanged
		}
		return change, nil
	})
	return found, after, err
}

// publishBot shows bot, which was just saved, to the other windows, as it is stored by now.
func (s *Server) publishBot(ctx context.Context, event string, bot model.Bot) {
	if s.deps.Hub == nil {
		return
	}
	pod, _ := s.deps.Store.GetPod(context.WithoutCancel(ctx), bot.PodID)
	actor.PublishBot(ctx, s.deps.Hub, s.deps.Store, event, bot, func(b *model.Bot) {
		s.applyBotLiveState(b)
		if s.isPodLocked(pod) {
			b.LatestReplySeq = 0
		}
	})
}

// publishPod shows pod, which was just saved, to the other windows, as it is stored by now.
func (s *Server) publishPod(ctx context.Context, pod model.Pod) {
	actor.PublishPod(ctx, s.deps.Hub, s.deps.Store, pod, func(p *model.Pod) {
		p.Locked = s.isPodLocked(*p)
		s.decoratePod(p)
	})
}

// saveAvatarConfig stores what edit makes of a bot's avatar_config, and the Goldeneye head
// if goldeneye is set, and shows the bot. An error of edit answers the request with 400.
func (s *Server) saveAvatarConfig(w http.ResponseWriter, r *http.Request, botID string, goldeneye bool, edit func(config string) (string, error)) (updated model.Bot, ok bool) {
	var refused error
	_, updated, err := s.deps.Store.EditBot(r.Context(), botID, func(cur model.Bot) (c model.BotChange, _ error) {
		cfg, err := edit(cur.AvatarConfig)
		if refused = err; err != nil {
			return c, err
		}
		c.AvatarConfig = &cfg
		if goldeneye {
			head := model.AvatarHeadGoldeneye
			c.AvatarHead = &head
		}
		return c, nil
	})
	if refused != nil {
		writeError(w, http.StatusBadRequest, refused.Error())
		return updated, false
	}
	if err != nil {
		s.writeStoreError(w, err)
		return updated, false
	}
	s.applyBotLiveState(&updated)
	s.publishBot(r.Context(), "bot_updated", updated)
	return updated, true
}
