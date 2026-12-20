package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/tts"
)

// PodPronunciationsPath is where a Pod finds its owner's TTS pronunciation
// guide. Programs in the Pod that speak to a TTS server themselves (the avatar
// video tool, for one) read it so that they say words the way Ratchet does;
// nothing in the Pod can reach the account API. Ratchet writes the file and
// never reads it back.
const PodPronunciationsPath = "/workspace/.ratchet/tts-pronunciations.json"

// podPronunciationsFile is the file's JSON. Rules are the owner's effective
// guide: their own list, or the built-in defaults when they have none.
type podPronunciationsFile struct {
	Rules     []model.TTSPronunciationRule `json:"rules"`
	IsCustom  bool                         `json:"is_custom"`
	UpdatedAt time.Time                    `json:"updated_at"`
}

// writePodPronunciations writes the owner's guide into one Pod, if its
// container is running. It never starts a container: a sleeping or locked Pod
// gets the file when it next boots (see NotePodVMStatus).
func (s *Server) writePodPronunciations(ctx context.Context, pod model.Pod) (bool, error) {
	if s.deps.Sandbox == nil || s.deps.Store == nil {
		return false, nil
	}
	var raw string
	if pod.OwnerUserID != "" {
		us, err := s.deps.Store.GetUserSettings(ctx, pod.OwnerUserID)
		if err != nil {
			return false, err
		}
		if us != nil {
			raw = us.TTSPronunciationsJSON
		}
	}
	rules, isCustom := tts.ParsePronunciationsJSON(raw)
	data, err := json.MarshalIndent(podPronunciationsFile{Rules: rules, IsCustom: isCustom, UpdatedAt: time.Now().UTC()}, "", " ")
	if err != nil {
		return false, err
	}
	return s.deps.Sandbox.WriteFileBytesIfActive(ctx, pod, PodPronunciationsPath, append(data, '\n'))
}

// syncUserPodPronunciations rewrites the file in every running Pod the user
// owns. It is called after the user saves their guide.
func (s *Server) syncUserPodPronunciations(ctx context.Context, user string) {
	if s.deps.Sandbox == nil || s.deps.Store == nil || user == "" {
		return
	}
	pods, err := s.deps.Store.ListPodsForUser(ctx, user)
	if err != nil {
		slog.Warn("pod pronunciations: list pods", "user", user, "err", err)
		return
	}
	for _, pod := range pods {
		if pod.OwnerUserID != user {
			continue
		}
		if _, err := s.writePodPronunciations(ctx, pod); err != nil {
			slog.Warn("pod pronunciations: write", "pod", pod.Slug, "err", err)
		}
	}
}

// NotePodVMStatus is told every Pod container status change. The first status
// seen for a new container means the Pod has just booted (or been unlocked):
// its pronunciation file is written then, and its speech relay started if the
// Pod allows speech (pod_speech.go). Later statuses only restart a relay that
// has died. The work happens on its own goroutine: the sandbox manager may
// publish a status while it holds the Pod's lock, which the work needs.
func (s *Server) NotePodVMStatus(st model.PodVMStatus) {
	if st.PodID == "" {
		return
	}
	if st.State == "reaped" || st.ContainerID == "" {
		s.podPronMu.Lock()
		delete(s.podPronSynced, st.PodID)
		s.podPronMu.Unlock()
		s.closePodSpeech(st.PodID)
		return
	}
	s.podPronMu.Lock()
	fresh := s.podPronSynced[st.PodID] != st.ContainerID
	if fresh {
		if s.podPronSynced == nil {
			s.podPronSynced = map[string]string{}
		}
		s.podPronSynced[st.PodID] = st.ContainerID
	}
	s.podPronMu.Unlock()
	if s.deps.Sandbox == nil || s.deps.Store == nil {
		return
	}
	if !fresh && !s.podSpeechNeedsStart(st.PodID, st.ContainerID) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pod, err := s.deps.Store.GetPod(ctx, st.PodID)
		if err != nil {
			if fresh {
				s.podPronMu.Lock()
				if s.podPronSynced[st.PodID] == st.ContainerID {
					delete(s.podPronSynced, st.PodID)
				}
				s.podPronMu.Unlock()
			}
			return
		}
		if !s.syncPodSpeech(ctx, pod, st.ContainerID) {
			s.podPronMu.Lock()
			if s.podPronSynced[st.PodID] == st.ContainerID {
				delete(s.podPronSynced, st.PodID)
			}
			s.podPronMu.Unlock()
			return
		}
		if !fresh {
			return
		}
		if ok, err := s.writePodPronunciations(ctx, pod); err != nil || !ok {
			// Not written (the container went away, or the write failed): try
			// again at the next status for this container.
			s.podPronMu.Lock()
			if s.podPronSynced[st.PodID] == st.ContainerID {
				delete(s.podPronSynced, st.PodID)
			}
			s.podPronMu.Unlock()
			if err != nil {
				slog.Warn("pod pronunciations: write on boot", "pod", pod.Slug, "err", err)
			}
		}
	}()
}
