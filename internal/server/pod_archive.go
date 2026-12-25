package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/google/uuid"
)

// podArchiveManifestVersion is the on-disk schema version of the Pod archive
// manifest embedded as model.PodArchiveManifestName inside the .7z
// stream (and therefore inside the WebAuthn-wrapped .7z.fido stream too).
const podArchiveManifestVersion = 1

// podArchiveManifest is the versioned Pod metadata & chat-history manifest packed
// into Pod backup archives so BOTH unencrypted .7z AND WebAuthn-encrypted .7z.fido
// backups round-trip Pod configuration, bots, messages, checkpoints, schedules,
// cached memory, and spilled blob/media files.
type podArchiveManifest struct {
	Version     int                   `json:"version"`
	ExportedAt  time.Time             `json:"exported_at"`
	SourcePodID string                `json:"source_pod_id"`
	Pod         podArchivePodMeta     `json:"pod"`
	Bots        []podArchiveBotBundle `json:"bots"`
	Tasks       []podArchiveBotBundle `json:"tasks,omitempty"`
	TaskChains  []model.TaskChain     `json:"task_chains,omitempty"`
	// PreviewBookmarks are the Pod's saved preview targets. The Pod's preview
	// key is deliberately not exported: a restored Pod gets a new one.
	PreviewBookmarks []model.PreviewBookmark `json:"preview_bookmarks,omitempty"`
	Blobs            map[string]string       `json:"blobs,omitempty"`
	Media            map[string][]byte       `json:"media,omitempty"`
}

// podArchivePodMeta carries the subset of Pod settings preserved by a backup.
type podArchivePodMeta struct {
	Name               string                       `json:"name"`
	ExtraPackages      []string                     `json:"extra_packages,omitempty"`
	EgressPolicy       *model.PodEgressPolicy       `json:"egress_policy,omitempty"`
	BashApprovalPolicy *model.PodBashApprovalPolicy `json:"bash_approval_policy,omitempty"`
	Env                map[string]string            `json:"env,omitempty"`
	DisabledSkills     []string                     `json:"disabled_skills,omitempty"`
	CPULimit           float64                      `json:"cpu_percent"`
	MemoryLimitMB      int64                        `json:"memory_mb"`
	AutoLockSeconds    int                          `json:"auto_lock_seconds"`
}

// podArchiveBotBundle is the full config + chat history of one bot or task.
type podArchiveBotBundle struct {
	Bot                 model.Bot          `json:"bot"`
	Messages            []model.Message    `json:"messages"`
	Checkpoints         []model.Checkpoint `json:"checkpoints"`
	ActiveCheckpointID  string             `json:"active_checkpoint_id,omitempty"`
	Schedules           []model.Schedule   `json:"schedules"`
	CachedMemory        string             `json:"cached_memory,omitempty"`
	TaskContextSnapshot string             `json:"task_context_snapshot,omitempty"`
}

// podArchiveDEK returns the Pod's 32-byte DEK when encrypted (ErrPodLocked while
// locked); a nil, non-encrypted result means "plaintext".
func (s *Server) podArchiveDEK(pod model.Pod) ([]byte, error) {
	if !pod.Encrypted {
		return nil, nil
	}
	if s.deps.Vault == nil {
		return nil, model.ErrPodLocked
	}
	dek, ok := s.deps.Vault.PeekPodDEK(pod.ID)
	if !ok || len(dek) != 32 {
		vault.ZeroBytes(dek)
		return nil, model.ErrPodLocked
	}
	return dek, nil
}

// exportablePodEnv is env without the names a Pod may not set
// (model.PodEnvKeyProblem), which a Pod stored before that rule may still
// hold: restore refuses them, and the sandbox never uses them.
func exportablePodEnv(env map[string]string) map[string]string {
	clean, _ := model.SanitizePodEnv(env)
	return clean
}

// buildPodArchiveManifest assembles and JSON-marshals the Pod archive manifest.
// Blobs/media are best-effort (skipped when the DEK is unavailable or a file
// cannot be read) so a locked/partial Pod still exports its workspace + config.
func (s *Server) buildPodArchiveManifest(ctx context.Context, pod model.Pod) ([]byte, error) {
	if pod.BashApprovalPolicyUnread {
		return nil, model.ErrPodLocked // no policy would say mode off
	}
	m := podArchiveManifest{
		Version:     podArchiveManifestVersion,
		ExportedAt:  time.Now().UTC(),
		SourcePodID: pod.ID,
		Pod: podArchivePodMeta{
			Name:               pod.Slug,
			ExtraPackages:      pod.ExtraPackages,
			EgressPolicy:       pod.EgressPolicy,
			BashApprovalPolicy: pod.BashApprovalPolicy,
			Env:                exportablePodEnv(pod.Env),
			DisabledSkills:     pod.DisabledSkills,
			CPULimit:           pod.CPULimit,
			MemoryLimitMB:      pod.MemoryLimitMB,
			AutoLockSeconds:    pod.AutoLockSeconds,
		},
		Blobs: map[string]string{},
		Media: map[string][]byte{},
	}

	dek, err := s.podArchiveDEK(pod)
	if err != nil {
		dek = nil
	}
	defer vault.ZeroBytes(dek)

	if bots, err := s.deps.Store.ListBotsByPod(ctx, pod.ID); err == nil {
		for _, b := range bots {
			m.Bots = append(m.Bots, s.collectBotBundle(ctx, b))
		}
	}
	// Task rows (kind == "task") are exported as a separate roster so restore can
	// recreate parents first, then remap parent_bot_id and task_chains.
	if tasks, err := s.deps.Store.ListTasksByPod(ctx, pod.ID); err == nil {
		for _, t := range tasks {
			m.Tasks = append(m.Tasks, s.collectBotBundle(ctx, t))
		}
	}
	if chains, err := s.deps.Store.ListTaskChainsByPod(ctx, pod.ID); err == nil {
		m.TaskChains = chains
	}
	// Best-effort like the rest: a locked Pod exports without its bookmarks.
	if st := s.previewBookmarks(); st != nil {
		if list, err := st.ListPreviewBookmarks(ctx, pod.ID); err == nil {
			m.PreviewBookmarks = list
		}
	}

	if blobs, err := s.collectPodBlobs(pod, dek); err == nil {
		m.Blobs = blobs
	}
	if media, err := s.collectPodMedia(pod, dek); err == nil {
		m.Media = media
	}

	return json.Marshal(m)
}

// collectBotBundle assembles the full export bundle for a single bot or task.
func (s *Server) collectBotBundle(ctx context.Context, b model.Bot) podArchiveBotBundle {
	bundle := podArchiveBotBundle{Bot: b, ActiveCheckpointID: b.ActiveCheckpointID}
	if msgs, err := s.collectAllMessages(ctx, b.ID); err == nil {
		bundle.Messages = msgs
	}
	if cps, err := s.deps.Store.ListCheckpoints(ctx, b.ID); err == nil {
		bundle.Checkpoints = cps
	}
	if scs, err := s.deps.Store.ListSchedulesByBot(ctx, b.ID); err == nil {
		bundle.Schedules = scs
	}
	if mem, err := s.deps.Store.GetCachedMemory(ctx, b.ID); err == nil {
		bundle.CachedMemory = mem
	}
	if b.IsTask() {
		bundle.TaskContextSnapshot = b.TaskContextSnapshot
	}
	return bundle
}

// collectAllMessages returns a bot's full message history in ascending Seq order.
func (s *Server) collectAllMessages(ctx context.Context, botID string) ([]model.Message, error) {
	var out []model.Message
	start := int64(1)
	for {
		page, err := s.deps.Store.ListMessagesRange(ctx, botID, start, 500)
		if err != nil {
			return out, err
		}
		if len(page) == 0 {
			break
		}
		out = append(out, page...)
		if len(page) < 500 {
			break
		}
		start = page[len(page)-1].Seq + 1
	}
	return out, nil
}

// collectPodBlobs reads and decrypts all spilled blob files for a Pod.
func (s *Server) collectPodBlobs(pod model.Pod, dek []byte) (map[string]string, error) {
	out := map[string]string{}
	if s.deps.Cfg.BlobsDir == "" {
		return out, nil
	}
	dir := filepath.Join(s.deps.Cfg.BlobsDir, pod.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if pod.Encrypted && dek != nil {
			dec, err := vault.OpenPodBytes(dek, pod.ID, "blob:"+strings.TrimSuffix(e.Name(), ".txt"), data)
			if err != nil {
				continue
			}
			data = dec
		}
		out[e.Name()] = string(data)
	}
	return out, nil
}

// collectPodMedia reads and decrypts all media files for a Pod.
func (s *Server) collectPodMedia(pod model.Pod, dek []byte) (map[string][]byte, error) {
	out := map[string][]byte{}
	if s.deps.Cfg.DataDir == "" {
		return out, nil
	}
	dir := filepath.Join(s.deps.Cfg.DataDir, "media", pod.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if pod.Encrypted && dek != nil {
			dec, err := vault.OpenPodBytes(dek, pod.ID, "media:"+e.Name(), data)
			if err != nil {
				continue
			}
			data = dec
		}
		out[e.Name()] = append([]byte(nil), data...)
	}
	return out, nil
}

// safeArchiveName reports whether a manifest file key is a plain basename (no
// path separators, no traversal).
func safeArchiveName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\`)
}

// restorePodBlobs writes (and seals, for encrypted Pods) spilled blob files.
func (s *Server) restorePodBlobs(pod model.Pod, dek []byte, blobs map[string]string) error {
	if len(blobs) == 0 || s.deps.Cfg.BlobsDir == "" {
		return nil
	}
	dir := filepath.Join(s.deps.Cfg.BlobsDir, pod.ID)
	fileMode := os.FileMode(0o644)
	if pod.Encrypted {
		fileMode = 0o600
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, content := range blobs {
		if !safeArchiveName(name) {
			continue
		}
		data := []byte(content)
		if pod.Encrypted && dek != nil {
			sealed, err := vault.SealPodBytes(dek, pod.ID, "blob:"+strings.TrimSuffix(name, ".txt"), data)
			if err != nil {
				return err
			}
			data = sealed
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, fileMode); err != nil {
			return err
		}
	}
	return nil
}

// restorePodMedia writes (and seals, for encrypted Pods) media files.
func (s *Server) restorePodMedia(pod model.Pod, dek []byte, media map[string][]byte) error {
	if len(media) == 0 || s.deps.Cfg.DataDir == "" {
		return nil
	}
	dir := filepath.Join(s.deps.Cfg.DataDir, "media", pod.ID)
	fileMode := os.FileMode(0o644)
	dirMode := os.FileMode(0o755)
	if pod.Encrypted {
		fileMode = 0o600
		dirMode = 0o700
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	for name, raw := range media {
		if !safeArchiveName(name) {
			continue
		}
		data := raw
		if pod.Encrypted && dek != nil {
			sealed, err := vault.SealPodBytes(dek, pod.ID, "media:"+name, data)
			if err != nil {
				return err
			}
			data = sealed
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, fileMode); err != nil {
			return err
		}
	}
	return nil
}

// rewritePodArchiveSource rewrites references to the source Pod ID inside
// avatar configs, message content, and checkpoint summaries so a restored Pod's
// asset URLs point at its own ID.
func (s *Server) rewritePodArchiveSource(m *podArchiveManifest, pod model.Pod) {
	if m.SourcePodID == "" || m.SourcePodID == pod.ID {
		return
	}
	rewrite := func(v *string) {
		*v = strings.ReplaceAll(*v, "/api/pods/"+m.SourcePodID+"/", "/api/pods/"+pod.ID+"/")
		*v = strings.ReplaceAll(*v, "pods/"+m.SourcePodID+"/", "pods/"+pod.ID+"/")
	}
	for i := range m.Bots {
		b := &m.Bots[i]
		av := b.Bot.AvatarConfig
		rewrite(&av)
		b.Bot.AvatarConfig = av
		for j := range b.Messages {
			c := b.Messages[j].Content
			rewrite(&c)
			b.Messages[j].Content = c
			res := b.Messages[j].ToolErrorResolution
			rewrite(&res)
			b.Messages[j].ToolErrorResolution = res
		}
		for j := range b.Checkpoints {
			sm := b.Checkpoints[j].SummaryMarkdown
			rewrite(&sm)
			b.Checkpoints[j].SummaryMarkdown = sm
		}
	}
	for i := range m.Tasks {
		b := &m.Tasks[i]
		for j := range b.Messages {
			c := b.Messages[j].Content
			rewrite(&c)
			b.Messages[j].Content = c
			res := b.Messages[j].ToolErrorResolution
			rewrite(&res)
			b.Messages[j].ToolErrorResolution = res
		}
		for j := range b.Checkpoints {
			sm := b.Checkpoints[j].SummaryMarkdown
			rewrite(&sm)
			b.Checkpoints[j].SummaryMarkdown = sm
		}
	}
}

// podArchiveImport is one import of a workspace archive. Its beforeExtract is
// the apply function of SandboxManager.ImportWorkspace7z.
type podArchiveImport struct {
	s        *Server
	podID    string
	manifest *podArchiveManifest // nil: the archive has none that can be read
	problem  string              // why
	held     bool                // this import set mode "all" because the settings are unknown
	heldGen  int64               // podPolicyState.changes after that
	invalid  error               // the manifest was refused, or could not be restored
	stored   []string            // the settings this import has stored
	bots     []string            // when it failed: the bots it had restored
	deadline time.Time           // of all that follows the reading of the manifest
	run      *userRun            // nil: the request has no import id
	user     string              // who began it
}

// stillOwner fails if who began the import does not own the Pod any more. The import checks
// it after each wait for a lock.
func (im *podArchiveImport) stillOwner(ctx context.Context) error {
	return im.s.stillOwner(ctx, im.user, im.podID)
}

// beforeExtract gives the Pod the archive's approval mode, firewall, env and
// packages while nothing of the archive is in its workspace: no start-up file may
// run in a mode the archive did not have, or without its firewall, however the
// import ends. A container made without them goes. What the Pod has stays.
func (im *podArchiveImport) beforeExtract(ctx context.Context, found model.ArchiveManifest) (model.PodReader, error) {
	var ok bool
	if im.deadline, ok = ctx.Deadline(); !ok {
		im.deadline = time.Now().Add(model.PodImportLimit)
	}
	before, after, err := im.applySettings(ctx, found)
	if err != nil {
		return nil, err
	}
	if podContainerRuntimeChanged(before, after) && im.s.deps.Sandbox != nil {
		if err := im.s.deps.Sandbox.ResetPodVM(ctx, after); err != nil {
			return nil, fmt.Errorf("apply the settings of the backup: %w", err)
		}
	}
	return func(ctx context.Context) (model.Pod, error) { // called when the wait for the Pod is over
		if err := im.stillOwner(ctx); err != nil {
			return model.Pod{}, err
		}
		return im.s.deps.Store.GetPod(ctx, im.podID)
	}, nil
}

// ended remembers how the import went, for a request that is repeated or a page that
// asks, and tells the Pod's owner, and who began it: it can have gone on without its
// client, or the client may not get the answer, because a proxy has given up while the
// connection from it is still open. rctx is the request's. Who is not in readers gets no
// texts.
func (im *podArchiveImport) ended(rctx context.Context, pod model.Pod, status int, end model.PodImportPayload, readers map[string]textAccess) {
	end.State, end.PodID, end.Name, end.ClientLeft = "ended", pod.ID, pod.DisplayName, rctx.Err() != nil
	if end.Name == "" {
		end.Name = pod.Slug
	}
	to := []string{pod.OwnerUserID}
	if im.run != nil {
		end.ImportID = im.run.id
		gone := end.Removed || status == http.StatusConflict
		kept := readers[im.run.user]
		if kept.unknown && !gone {
			kept.may = true // the check is made again when it is asked for
		}
		im.s.importRuns.finish(im.run.importRun, status, kept.of(end), gone)
		if im.run.user != pod.OwnerUserID {
			to = append(to, im.run.user)
		}
	}
	if !end.Restored {
		// Not a warning: the pages of admins would show that beside the event.
		im.s.logBoot("info", pod, "a backup could not be restored", "")
	}
	if im.s.deps.Hub == nil {
		return
	}
	for _, user := range to {
		// By user, not by Pod: that can be gone.
		if user != "" {
			im.s.deps.Hub.Publish(model.SSEEvent{Type: "pod_import", UserID: user, Payload: readers[user].of(end)})
		}
	}
}

// kept is what the error of an import that failed says of the settings and bots it
// has stored: they stay.
func (im *podArchiveImport) kept() (text string) {
	if len(im.stored) > 0 {
		text = " (These settings of the Pod were set by the import before that, and stay: " + strings.Join(im.stored, ", ") + ".)"
	}
	if len(im.bots) > 0 {
		text += " (These bots of the backup are in the Pod already, the last one perhaps without all of its chat, and stay: " + strings.Join(im.bots, ", ") + ".)"
	}
	return text
}

// applySettings stores what beforeExtract applies and returns the Pod before and
// after. When the archive does not say its approval mode, that is "all".
func (im *podArchiveImport) applySettings(ctx context.Context, found model.ArchiveManifest) (before, after model.Pod, err error) {
	policy := &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	var clean podArchiveSettings
	if found.Data == nil {
		im.problem = found.Problem
	} else {
		var m podArchiveManifest
		if err := json.Unmarshal(found.Data, &m); err != nil {
			im.invalid = fmt.Errorf("invalid pod archive manifest: %w", err)
			return before, after, im.invalid
		}
		if clean, err = checkPodArchive(m); err != nil {
			im.invalid = err
			return before, after, err
		}
		im.manifest, policy = &m, clean.bashPolicy
	}
	if im.manifest == nil {
		p, err := model.NormalizeAndValidateBashApprovalPolicy(policy)
		if err != nil {
			return before, after, err
		}
		policy = &p
	}
	unlock := im.s.lockPodPolicy(im.podID)
	defer unlock()
	if err = im.stillOwner(ctx); err != nil {
		return before, after, err
	}
	if before, err = im.s.deps.Store.GetPod(ctx, im.podID); err != nil {
		return before, after, err
	}
	switch {
	case policy == nil: // mode off
	case before.BashApprovalPolicyUnread:
		return before, after, model.ErrPodLocked
	case before.BashApprovalPolicy != nil:
		// This import relies on it: nobody takes it back (afterExtract).
		im.s.podPolicy(im.podID).changes.Add(1)
	default:
		if err := im.s.setPodPolicyLocked(ctx, im.podID, policy); err != nil {
			return before, after, err
		}
		im.held, im.heldGen = im.manifest == nil, im.s.podPolicy(im.podID).changes.Load()
		im.stored = append(im.stored, fmt.Sprintf("approval mode %q", policy.EffectiveMode()))
	}
	if im.manifest != nil {
		var filled []string
		if _, _, err := im.s.deps.Store.EditPod(ctx, im.podID, func(pod model.Pod) (c model.PodChange, _ error) {
			if len(pod.ExtraPackages) == 0 && len(clean.extraPackages) > 0 {
				c.ExtraPackages = &clean.extraPackages
				filled = append(filled, "extra packages")
			}
			if pod.EgressPolicy == nil && clean.egress != nil {
				c.EgressPolicy = &clean.egress
				filled = append(filled, "firewall")
			}
			if len(pod.Env) == 0 && len(im.manifest.Pod.Env) > 0 {
				c.Env = &im.manifest.Pod.Env
				filled = append(filled, "environment variables")
			}
			return c, nil
		}); err != nil {
			return before, after, err
		}
		im.stored = append(im.stored, filled...)
	}
	after, err = im.s.deps.Store.GetPod(ctx, im.podID)
	return before, after, err
}

// afterExtract asks the owner about the archive's services.toml in mode "all",
// as the bootstrap at the end of the import did about its bootstrap.sh. When the
// mode was set only because the archive does not say its own, and there is no
// start-up file to hold, the mode goes back. It returns warnings for the owner,
// and an error only if the import may not go on.
func (im *podArchiveImport) afterExtract(ctx context.Context, pod model.Pod) (warnings []string, err error) {
	unlock := im.s.lockPodPolicy(im.podID)
	defer unlock()
	if err := im.stillOwner(ctx); err != nil {
		return nil, err
	}
	now, err := im.s.deps.Store.GetPod(ctx, im.podID)
	if err != nil {
		return nil, nil
	}
	if !gatesBoot(now.BashApprovalPolicy) {
		if now.BashApprovalPolicyUnread || (im.manifest != nil && !gatesBoot(im.manifest.Pod.BashApprovalPolicy)) {
			return nil, nil
		}
		// An unknown mode counts as "all" here too.
		made := "This backup was made in approval mode \"all\""
		if im.manifest == nil {
			made = fmt.Sprintf("The approval mode of this backup is not known (%s)", im.problem)
		}
		mode := model.BashApprovalModeOff
		if p := now.BashApprovalPolicy; p != nil {
			mode = p.EffectiveMode()
		}
		return []string{fmt.Sprintf("%s, but the Pod is in mode %q and keeps it: the startup files of the backup (etc/bootstrap.sh, and the services in etc/services.toml) run without your approval. You can change the mode in the Pod's settings.", made, mode)}, nil
	}
	// Said also when the Pod had the mode already: that can be from an earlier
	// import that was cut off.
	const all = "The Pod is in approval mode \"all\": its startup files run once you approve them, and every bot command asks. You can change the mode in the Pod's settings."
	if im.manifest == nil {
		warnings = []string{fmt.Sprintf("The approval mode of this backup is not known (%s). %s", im.problem, all)}
	} else if p := im.manifest.Pod.BashApprovalPolicy; !gatesBoot(p) {
		mode := model.BashApprovalModeOff
		if p != nil {
			mode = p.EffectiveMode()
		}
		warnings = []string{fmt.Sprintf("This backup was made in approval mode %q, but the Pod already had another one when this import began, and keeps it. %s", mode, all)}
	}
	sb, ok := im.s.deps.Sandbox.(bootSandbox)
	if !ok {
		return warnings, nil
	}
	rctx, cancel := context.WithTimeout(ctx, bootAskReadTimeout)
	defer cancel()
	files, cid, err := sb.ReadBootFiles(rctx, pod)
	if err != nil || cid == "" {
		return warnings, nil // the next start asks
	}
	runs := false
	for _, f := range files {
		runs = runs || f.Runs || f.Problem != ""
	}
	if im.held && !runs && im.s.podPolicy(im.podID).changes.Load() == im.heldGen {
		if err := im.s.setPodPolicyLocked(ctx, im.podID, nil); err != nil {
			log.Printf("ratchet [WARN] pod %s: approval mode after an import: %v", pod.Slug, err)
			return warnings, nil
		}
		return nil, nil
	}
	for _, f := range files {
		if f.Kind != model.BootFileServices || im.s.bootFileAsked(ctx, im.podID, f) {
			continue
		}
		if _, err := im.s.CheckBoot(ctx, pod, cid, f); err != nil {
			im.s.logBoot("warn", pod, model.BootFilePath(f.Kind)+" could not be put up for approval: the next start asks about it", err.Error())
		}
	}
	return warnings, nil
}

// bootFileAsked reports whether there is a card for this very content. Asking
// again would say that the running container held it back.
func (s *Server) bootFileAsked(ctx context.Context, podID string, f model.BootFile) bool {
	st := s.bootStore()
	if st == nil {
		return false
	}
	asks, _, err := st.ListPodBootFiles(ctx, podID)
	if err != nil {
		return false
	}
	for _, a := range asks {
		if a.Kind == f.Kind && a.SHA256 == f.SHA256() {
			return true
		}
	}
	return false
}

// setPodPolicyLocked stores only the policy. The caller holds
// lockPodPolicy.
func (s *Server) setPodPolicyLocked(ctx context.Context, podID string, policy *model.PodBashApprovalPolicy) error {
	_, err := s.changePodPolicyLocked(ctx, podID, policy, func(ctx context.Context) (model.Pod, error) {
		return s.changePod(ctx, podID, model.PodChange{BashApprovalPolicy: &policy})
	})
	return err
}

// mergePodArchiveSettings fills the empty settings that beforeExtract does not.
// The limits wait until the files are there: with them the Pod can be over its
// owner's quota, and that must not keep a backup from being restored. may is asked
// after the wait for the locks; nil: whoever calls this may.
func (s *Server) mergePodArchiveSettings(ctx context.Context, podID string, from podArchivePodMeta, may func(context.Context) error) (model.Pod, error) {
	// restorePodArchive says so if they are not valid.
	limits := (from.CPULimit > 0 || from.MemoryLimitMB > 0) && model.CheckPodLimits(from.CPULimit, from.MemoryLimitMB) == nil
	if limits {
		defer s.lockPodLimits(podID)()
	}
	unlock := s.lockPodPolicy(podID)
	defer unlock()
	if may != nil {
		if err := may(ctx); err != nil {
			return model.Pod{}, err
		}
	}
	_, after, err := s.deps.Store.EditPod(ctx, podID, func(pod model.Pod) (c model.PodChange, _ error) {
		if len(pod.DisabledSkills) == 0 && len(from.DisabledSkills) > 0 {
			c.DisabledSkills = &from.DisabledSkills
		}
		if limits && pod.CPULimit == 0 && from.CPULimit > 0 {
			c.CPULimit = &from.CPULimit
		}
		if limits && pod.MemoryLimitMB == 0 && from.MemoryLimitMB > 0 {
			c.MemoryLimitMB = &from.MemoryLimitMB
		}
		return c, nil
	})
	return after, err
}

// podArchiveSettings are the archive's settings that need a check, checked.
type podArchiveSettings struct {
	extraPackages []string
	egress        *model.PodEgressPolicy
	bashPolicy    *model.PodBashApprovalPolicy
}

// checkPodArchive refuses an archive with settings that are not valid, such as
// tampered package names.
func checkPodArchive(m podArchiveManifest) (out podArchiveSettings, err error) {
	if out.extraPackages, err = model.ValidateAptPackages(m.Pod.ExtraPackages); err != nil {
		return out, fmt.Errorf("invalid pod archive extra_packages: %w", err)
	}
	if m.Pod.EgressPolicy != nil {
		clean, err := model.NormalizeAndValidateEgressPolicy(m.Pod.EgressPolicy)
		if err != nil {
			return out, fmt.Errorf("invalid pod archive egress_policy: %w", err)
		}
		out.egress = &clean
	}
	if m.Pod.BashApprovalPolicy != nil {
		clean, err := model.NormalizeAndValidateBashApprovalPolicy(m.Pod.BashApprovalPolicy)
		if err != nil {
			return out, fmt.Errorf("invalid pod archive bash_approval_policy: %w", err)
		}
		out.bashPolicy = &clean
	}
	if err := model.ValidatePodEnv(m.Pod.Env); err != nil {
		return out, fmt.Errorf("invalid pod archive env: %w", err)
	}
	return out, nil
}

// restorePodArchive restores Pod settings, blobs, media, and the full bot roster. may is
// mergePodArchiveSettings's.
func (s *Server) restorePodArchive(ctx context.Context, pod model.Pod, m podArchiveManifest, may func(context.Context) error) ([]string, []string, error) {
	s.rewritePodArchiveSource(&m, pod)

	// 1. Validate the settings and restore those that beforeExtract did not
	// (merge only into empty fields).
	_, err := checkPodArchive(m)
	if err != nil {
		return nil, nil, err
	}
	if pod, err = s.mergePodArchiveSettings(ctx, pod.ID, m.Pod, may); err != nil {
		return nil, nil, err
	}

	// 2. Restore blobs & media with the exact SealPodBytes AAD used at rest.
	dek, err := s.podArchiveDEK(pod)
	if err != nil {
		return nil, nil, err
	}
	defer vault.ZeroBytes(dek)
	if err := s.restorePodBlobs(pod, dek, m.Blobs); err != nil {
		return nil, nil, err
	}
	if err := s.restorePodMedia(pod, dek, m.Media); err != nil {
		return nil, nil, err
	}

	restoredBots := []string{}
	warnings := []string{}
	if err := model.CheckPodLimits(m.Pod.CPULimit, m.Pod.MemoryLimitMB); err != nil {
		warnings = append(warnings, "The CPU and memory limits of the backup are not valid and were not restored: "+err.Error()+".")
	}
	importOwnerID := s.botOwnerUserIDForLLM(ctx, pod)

	// 3. Placeholder bot cleanup: on a fresh Pod restore, drop empty bots (e.g.
	// the auto-created default assistant) so the archive's roster is exact.
	if len(m.Bots) > 0 {
		if existingBots, lerr := s.deps.Store.ListBotsByPod(ctx, pod.ID); lerr == nil {
			for _, eb := range existingBots {
				if msgs, merr := s.deps.Store.ListMessages(ctx, eb.ID, 0, 1); merr == nil && len(msgs) == 0 {
					_ = s.deps.Store.DeleteBot(ctx, eb.ID)
				}
			}
		}
	}

	// 4. Pre-allocate restored bot, task, and fresh task-chain IDs so persisted
	// task_event message payloads (including RequesterBotID across bots in any
	// SortOrder), message chain_ids, and task_chains can be remapped while
	// parents restore. Fresh chain IDs keep a restored Pod's chain→task routing
	// independent of the (possibly still live) source Pod.
	parentID := map[string]string{}
	for _, bundle := range m.Bots {
		if bundle.Bot.Name != "" && bundle.Bot.ID != "" {
			parentID[bundle.Bot.ID] = uuid.NewString()
		}
	}
	newTaskID := map[string]string{}
	for _, tb := range m.Tasks {
		if tb.Bot.ID != "" {
			newTaskID[tb.Bot.ID] = uuid.NewString()
		}
	}
	newChainID := map[string]string{}
	for _, c := range m.TaskChains {
		if c.ChainID != "" {
			newChainID[c.ChainID] = uuid.NewString()
		}
	}

	// 5. Restore each real bot in SortOrder order (parents before child tasks).
	parentChatModel := map[string]string{}
	for _, bundle := range m.Bots {
		name := bundle.Bot.Name
		if name == "" {
			continue
		}
		// Deduplicate the slug when a non-empty bot with this name already exists.
		if _, err := s.deps.Store.GetBotByPodAndName(ctx, pod.ID, name); err == nil {
			base := name
			for i := 2; ; i++ {
				candidate := fmt.Sprintf("%s-restored-%d", base, i)
				if _, err := s.deps.Store.GetBotByPodAndName(ctx, pod.ID, candidate); err != nil {
					name = candidate
					break
				}
			}
		}

		llmModelID := strings.TrimSpace(bundle.Bot.LLMModelID)
		if llmModelID != "" {
			if importOwnerID == "" || s.deps.Store == nil {
				llmModelID = ""
			} else if _, merr := s.deps.Store.GetAccessibleLLMModel(ctx, importOwnerID, llmModelID); merr != nil {
				log.Printf("ratchet [WARN] pod archive import (pod=%s bot=%s): archived llm_model_id %q is unavailable to owner %q; falling back to Account Default", pod.Slug, name, llmModelID, importOwnerID)
				warnings = append(warnings, fmt.Sprintf("bot %q: archived LLM model (%s) is not available to this account; reset to Account Default", name, llmModelID))
				llmModelID = ""
			}
		}
		visionLLMModelID := strings.TrimSpace(bundle.Bot.VisionLLMModelID)
		if visionLLMModelID != "" {
			if importOwnerID == "" || s.deps.Store == nil {
				visionLLMModelID = ""
			} else if _, merr := s.deps.Store.GetAccessibleLLMModel(ctx, importOwnerID, visionLLMModelID); merr != nil {
				log.Printf("ratchet [WARN] pod archive import (pod=%s bot=%s): archived vision_llm_model_id %q is unavailable to owner %q; falling back to Account Default", pod.Slug, name, visionLLMModelID, importOwnerID)
				warnings = append(warnings, fmt.Sprintf("bot %q: archived vision LLM model (%s) is not available to this account; reset to Account Default", name, visionLLMModelID))
				visionLLMModelID = ""
			}
		}
		taskLLMModelID := strings.TrimSpace(bundle.Bot.TaskLLMModelID)
		if taskLLMModelID != "" {
			if importOwnerID == "" || s.deps.Store == nil {
				taskLLMModelID = ""
			} else if acc, merr := s.deps.Store.GetAccessibleLLMModel(ctx, importOwnerID, taskLLMModelID); merr != nil || !acc.Model.Enabled || !acc.Endpoint.Enabled || !acc.Model.SupportsTools {
				log.Printf("ratchet [WARN] pod archive import (pod=%s bot=%s): archived task_llm_model_id %q is unavailable or lacks tool support for owner %q; resetting to inherit", pod.Slug, name, taskLLMModelID, importOwnerID)
				warnings = append(warnings, fmt.Sprintf("bot %q: archived task model is not available or lacks tool support for this account; reset to inherit bot model", name))
				taskLLMModelID = ""
			} else if evaluateCrossEndpointPolicy(ctx, s.deps.Store, crossEndpointPolicyInput{
				OwnerUserID:  importOwnerID,
				PodEncrypted: pod.Encrypted,
				ActorIsOwner: true,
				After: crossEndpointState{
					ParentChatModelID: llmModelID,
					BotTaskModelID:    taskLLMModelID,
				},
			}).NeedsConfirm {
				log.Printf("ratchet [WARN] pod archive import (pod=%s bot=%s): clearing cross-endpoint task_llm_model_id %q on encrypted Pod restore", pod.Slug, name, taskLLMModelID)
				warnings = append(warnings, fmt.Sprintf("bot %q: cross-endpoint task model cleared on encrypted Pod restore; re-select in bot settings if intended", name))
				taskLLMModelID = ""
			}
		}
		taskShareParentContext := bundle.Bot.TaskShareParentContext
		if evaluateCrossEndpointPolicy(ctx, s.deps.Store, crossEndpointPolicyInput{
			OwnerUserID:  importOwnerID,
			PodEncrypted: pod.Encrypted,
			ActorIsOwner: true,
			After: crossEndpointState{
				ParentChatModelID: llmModelID,
				Share:             taskShareParentContext,
			},
		}).NeedsConfirm {
			taskShareParentContext = false
			warnings = append(warnings, fmt.Sprintf("bot %q: cross-endpoint parent context sharing cleared on encrypted Pod restore; re-enable in bot settings if intended", name))
		}

		temperature := bundle.Bot.Temperature
		if checkTemperature(temperature) != nil {
			warnings = append(warnings, fmt.Sprintf("bot %q: archived temperature (%g) is not from 0 to 2; reset to the model's default", name, temperature))
			temperature = 0
		}

		newID := parentID[bundle.Bot.ID]
		if newID == "" {
			newID = uuid.NewString()
		}
		newBot := model.Bot{
			ID:                     newID,
			PodID:                  pod.ID,
			Name:                   name,
			DisplayName:            bundle.Bot.DisplayName,
			Description:            bundle.Bot.Description,
			SystemPrompt:           bundle.Bot.SystemPrompt,
			Model:                  bundle.Bot.Model,
			VisionModel:            bundle.Bot.VisionModel,
			LLMModelID:             llmModelID,
			VisionLLMModelID:       visionLLMModelID,
			TaskLLMModelID:         taskLLMModelID,
			TaskShareParentContext: taskShareParentContext,
			ReasoningEffort:        bundle.Bot.ReasoningEffort,
			Temperature:            temperature,
			TTSEnabled:             bundle.Bot.TTSEnabled,
			TTSVoice:               bundle.Bot.TTSVoice,
			TTSStyle:               bundle.Bot.TTSStyle,
			TTSStylePrompt:         bundle.Bot.TTSStylePrompt,
			AvatarHead:             bundle.Bot.AvatarHead,
			AvatarConfig:           bundle.Bot.AvatarConfig,
			ContextWindow:          bundle.Bot.ContextWindow,
			DefaultCwd:             bundle.Bot.DefaultCwd,
			Env:                    bundle.Bot.Env,
			DisabledSkills:         bundle.Bot.DisabledSkills,
			State:                  model.BotStateSleeping,
			CurrentActivity:        "",
			SortOrder:              bundle.Bot.SortOrder,
			Archived:               bundle.Bot.Archived,
			DisableAutoTasks:       bundle.Bot.DisableAutoTasks,
		}
		created, err := s.deps.Store.CreateBot(ctx, newBot)
		if err != nil {
			return restoredBots, nil, err
		}
		restoredBots = append(restoredBots, name)
		if bundle.Bot.ID != "" {
			parentID[bundle.Bot.ID] = created.ID
		}
		parentChatModel[created.ID] = created.LLMModelID
		if err := s.restoreBundleData(ctx, pod, created, bundle, parentID, newTaskID, newChainID); err != nil {
			return restoredBots, nil, err
		}
	}

	// 6. Restore child tasks, remapping parent_bot_id and preserving task_seq,
	// status, closed_at, result and snapshot. RestoreTask derives the internal
	// "<deduped-parent>--t<N>" name from the parent's deduped name.
	for _, tb := range m.Tasks {
		if tb.Bot.ID == "" {
			continue
		}
		parent := parentID[tb.Bot.ParentBotID]
		if parent == "" {
			continue
		}
		// Only retain requester correlation when it maps to a bot inside this
		// same archive; foreign/cross-pod/unmapped requester IDs are cleared so
		// archives can never carry dangling or cross-tenant references.
		var reqBotID, reqPodID, reqChainID, reqTaskID string
		var reqHop int
		if remapped := parentID[tb.Bot.TaskRequesterBotID]; remapped != "" {
			reqBotID = remapped
			reqPodID = pod.ID
			reqHop = tb.Bot.TaskRequesterHop
			if remappedTask := newTaskID[tb.Bot.TaskRequesterTaskID]; remappedTask != "" {
				reqTaskID = remappedTask
			}
			if remappedChain := newChainID[tb.Bot.TaskRequesterChainID]; remappedChain != "" {
				reqChainID = remappedChain
			}
		}
		taskModelID := strings.TrimSpace(tb.Bot.LLMModelID)
		if taskModelID != "" {
			if importOwnerID == "" || s.deps.Store == nil {
				taskModelID = ""
			} else if acc, merr := s.deps.Store.GetAccessibleLLMModel(ctx, importOwnerID, taskModelID); merr != nil || !acc.Model.Enabled || !acc.Endpoint.Enabled || !acc.Model.SupportsTools {
				log.Printf("ratchet [WARN] pod archive import (pod=%s task=%s): archived llm_model_id %q is unavailable or lacks tool support for owner %q; resetting to inherit", pod.Slug, tb.Bot.TaskTitle, taskModelID, importOwnerID)
				warnings = append(warnings, fmt.Sprintf("task %q: archived LLM model is not available or lacks tool support for this account; reset to inherit parent model", tb.Bot.TaskTitle))
				taskModelID = ""
			} else if evaluateCrossEndpointPolicy(ctx, s.deps.Store, crossEndpointPolicyInput{
				OwnerUserID:  importOwnerID,
				PodEncrypted: pod.Encrypted,
				ActorIsOwner: true,
				After: crossEndpointState{
					ParentChatModelID: parentChatModel[parent],
					OpenPinnedTasks:   []pinnedTaskModel{{TaskID: tb.Bot.ID, ModelID: taskModelID}},
				},
			}).NeedsConfirm {
				log.Printf("ratchet [WARN] pod archive import (pod=%s task=%s): clearing cross-endpoint task llm_model_id %q on encrypted Pod restore", pod.Slug, tb.Bot.TaskTitle, taskModelID)
				warnings = append(warnings, fmt.Sprintf("task %q: cross-endpoint task model cleared on encrypted Pod restore; reset to inherit parent model", tb.Bot.TaskTitle))
				taskModelID = ""
			}
		}
		task := model.Bot{
			ID:                    newTaskID[tb.Bot.ID],
			PodID:                 pod.ID,
			ParentBotID:           parent,
			LLMModelID:            taskModelID,
			TaskTitle:             tb.Bot.TaskTitle,
			TaskTitleManual:       tb.Bot.TaskTitleManual,
			TaskDescription:       tb.Bot.TaskDescription,
			TaskDescriptionManual: tb.Bot.TaskDescriptionManual,
			TaskStatus:            tb.Bot.TaskStatus,
			TaskSeq:               tb.Bot.TaskSeq,
			TaskClosedAt:          tb.Bot.TaskClosedAt,
			TaskResult:            tb.Bot.TaskResult,
			TaskContextSnapshot:   tb.TaskContextSnapshot,
			TaskOrigin:            tb.Bot.TaskOrigin,
			TaskMode:              tb.Bot.TaskMode,
			TaskReportedToParent:  tb.Bot.TaskReportedToParent,
			TaskRequesterBotID:    reqBotID,
			TaskRequesterPodID:    reqPodID,
			TaskRequesterChainID:  reqChainID,
			TaskRequesterHop:      reqHop,
			TaskRequesterTaskID:   reqTaskID,
			HoldsParentContext:    tb.Bot.HoldsParentContext || (strings.TrimSpace(tb.TaskContextSnapshot) != "" && (len(tb.Messages) > 0 || len(tb.Checkpoints) > 0)),
			CreatedAt:             tb.Bot.CreatedAt,
		}
		created, err := s.deps.Store.RestoreTask(ctx, task)
		if err != nil {
			return restoredBots, nil, err
		}
		if err := s.restoreBundleData(ctx, pod, created, tb, parentID, newTaskID, newChainID); err != nil {
			return restoredBots, nil, err
		}
	}

	// 7. Restore task_chains with remapped task_id, pod_id and chain_id.
	for _, c := range m.TaskChains {
		if newID := newTaskID[c.TaskID]; newID != "" {
			chainID := c.ChainID
			if n := newChainID[c.ChainID]; n != "" {
				chainID = n
			}
			if err := s.deps.Store.RecordTaskChain(ctx, chainID, newID, pod.ID); err != nil {
				return restoredBots, nil, err
			}
		}
	}

	// Preview bookmarks come back under new IDs on the target Pod (sealed
	// under its DEK when it is encrypted). Entries that would not pass the
	// bookmark API are dropped rather than trusted from the archive.
	if st := s.previewBookmarks(); st != nil {
		for i, b := range m.PreviewBookmarks {
			if i >= previewBookmarkMaxPerPod {
				break
			}
			name := strings.TrimSpace(b.Name)
			if name == "" || utf8.RuneCountInString(name) > previewBookmarkMaxNameLen || hasPreviewBookmarkControlChar(name) ||
				b.Port < 1 || b.Port > 65535 ||
				len(b.Path) > previewBookmarkMaxPathLen || !validPreviewPath(b.Path) || strings.HasPrefix(b.Path, previewReservedPrefix) {
				continue
			}
			if _, err := st.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: pod.ID, Name: name, Port: b.Port, Path: b.Path, CreatedAt: b.CreatedAt}); err != nil {
				return restoredBots, nil, err
			}
		}
	}

	return restoredBots, warnings, nil
}

// restoreBundleData replays a bot/task bundle's messages (remapping persisted
// task_event TaskIDs and task-owned chain IDs), checkpoints, schedules and
// cached memory against a newly restored bot record.
func (s *Server) restoreBundleData(ctx context.Context, pod model.Pod, created model.Bot, bundle podArchiveBotBundle, parentID, newTaskID, newChainID map[string]string) error {
	seqMap := map[int64]int64{}
	for _, msg := range bundle.Messages {
		m := msg
		m.Seq = 0
		m.BotID = created.ID
		m.PodID = pod.ID
		if n := newChainID[m.ChainID]; n != "" {
			m.ChainID = n
		}
		if m.EventType == model.EventTaskEvent {
			m.Content = remapTaskEventContent(m.Content, parentID, newTaskID)
		}
		appended, err := s.deps.Store.AppendMessage(ctx, m)
		if err != nil {
			return err
		}
		seqMap[msg.Seq] = appended.Seq
	}

	for _, cp := range bundle.Checkpoints {
		covered := remapSeq(seqMap, cp.CoveredThroughSeq)
		saved, err := s.deps.Store.CreateCheckpoint(ctx, model.Checkpoint{
			ID:                uuid.NewString(),
			BotID:             created.ID,
			CoveredThroughSeq: covered,
			SummaryMarkdown:   cp.SummaryMarkdown,
			TokenEstimate:     cp.TokenEstimate,
			CreatedAt:         cp.CreatedAt,
		})
		if err != nil {
			return err
		}
		if cp.ID == bundle.ActiveCheckpointID {
			_ = s.deps.Store.SetBotActiveCheckpoint(ctx, created.ID, saved.ID)
		}
	}

	for _, sc := range bundle.Schedules {
		if _, err := s.deps.Store.CreateSchedule(ctx, model.Schedule{
			ID:        uuid.NewString(),
			BotID:     created.ID,
			Kind:      sc.Kind,
			Spec:      sc.Spec,
			Prompt:    sc.Prompt,
			NextRunAt: sc.NextRunAt,
			Enabled:   sc.Enabled,
			CreatedAt: sc.CreatedAt,
		}); err != nil {
			return err
		}
	}

	if bundle.CachedMemory != "" {
		_ = s.deps.Store.SaveCachedMemory(ctx, created.ID, bundle.CachedMemory)
	}
	return nil
}

// remapTaskEventContent rewrites a persisted task_event message's TaskID and
// same-archive requester IDs to their restored IDs, clearing any foreign or
// unmapped requester references so archives never carry cross-pod/cross-tenant IDs.
func remapTaskEventContent(content string, parentID, newTaskID map[string]string) string {
	var p model.TaskEventPayload
	if err := json.Unmarshal([]byte(content), &p); err != nil || p.TaskID == "" {
		return content
	}
	changed := false
	if newID := newTaskID[p.TaskID]; newID != "" {
		p.TaskID = newID
		changed = true
	}
	if p.RequesterBotID != "" {
		if remapped := parentID[p.RequesterBotID]; remapped != "" {
			p.RequesterBotID = remapped
			changed = true
		} else {
			p.RequesterBotID = ""
			p.RequesterName = ""
			p.RequesterTaskID = ""
			changed = true
		}
	} else if p.RequesterName != "" {
		p.RequesterName = ""
		changed = true
	}
	if p.RequesterTaskID != "" {
		if remapped := newTaskID[p.RequesterTaskID]; remapped != "" {
			p.RequesterTaskID = remapped
			changed = true
		} else {
			p.RequesterTaskID = ""
			changed = true
		}
	}
	if changed {
		if out, err := json.Marshal(p); err == nil {
			return string(out)
		}
	}
	return content
}

// remapSeq maps an old message seq to its replayed seq, falling back to the
// nearest covered old seq (0 when nothing maps).
func remapSeq(seqMap map[int64]int64, oldSeq int64) int64 {
	if v, ok := seqMap[oldSeq]; ok {
		return v
	}
	var bestOld int64 = -1
	var bestNew int64
	for old, newSeq := range seqMap {
		if old <= oldSeq && old > bestOld {
			bestOld = old
			bestNew = newSeq
		}
	}
	if bestOld < 0 {
		return 0
	}
	return bestNew
}
