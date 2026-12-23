package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// Approval of a Pod's start-up files (bootstrap.sh and the autostart services)
// in bash approval mode "all": the server is the sandbox's BootGate, and the
// Pod owner answers through the routes below. See docs/design.md section 4.3.

var _ sandbox.BootGate = (*Server)(nil)

// bootSandbox is the slice of SandboxManager this file needs.
type bootSandbox interface {
	ReadBootFiles(ctx context.Context, pod model.Pod) (files []model.BootFile, running bool, err error)
	BootContainerRunning(ctx context.Context, pod model.Pod, containerID string) bool
	RunApprovedBoot(ctx context.Context, pod model.Pod, containerID string, f model.BootFile) error
	NoteBootDenied(containerID, kind string)
}

// bootPinReadTimeout bounds reading a running Pod's start-up files when mode
// "all" is turned on.
const bootPinReadTimeout = 20 * time.Second

// approvedBootRunTimeout bounds running an approved file: longer than
// bootstrap.sh's own limit in the sandbox.
const approvedBootRunTimeout = 20 * time.Minute

var errNoBootStore = errors.New("startup approvals are not supported by this store")

func (s *Server) bootStore() model.PodBootStore {
	st, _ := s.deps.Store.(model.PodBootStore)
	return st
}

// BootGated implements sandbox.BootGate. It reads the Pod afresh: the
// sandbox's copy may be older than the policy.
func (s *Server) BootGated(ctx context.Context, pod model.Pod) (bool, error) {
	fresh, err := s.deps.Store.GetPod(ctx, pod.ID)
	if err != nil {
		return false, err
	}
	if fresh.BashApprovalPolicyUnread {
		return false, model.ErrPodLocked
	}
	return gatesBoot(fresh.BashApprovalPolicy), nil
}

func gatesBoot(p *model.PodBashApprovalPolicy) bool {
	return p != nil && p.EffectiveMode() == model.BashApprovalModeAll
}

// CheckBoot implements sandbox.BootGate.
func (s *Server) CheckBoot(ctx context.Context, pod model.Pod, containerID string, f model.BootFile) (model.BootVerdict, error) {
	st := s.bootStore()
	if st == nil {
		return model.BootVerdict{}, errNoBootStore
	}
	v, err := st.CheckPodBootFile(ctx, pod.ID, containerID, f, time.Now().UTC())
	if err != nil {
		return v, err
	}
	if v.Held != "" {
		why := "waiting for the Pod owner's approval"
		switch v.Held {
		case model.BootHeldDenied:
			why = "the Pod owner denied it"
		case model.BootHeldProblem:
			why = f.Problem
		}
		s.logBoot("warn", pod, fmt.Sprintf("%s did not run at Pod start: %s (approval mode \"all\")", model.BootFilePath(f.Kind), why), "sha256 "+f.SHA256())
	}
	if v.Changed {
		s.publishBootApprovalCount(ctx, pod.ID)
	}
	return v, nil
}

// BootApproved implements sandbox.BootGate.
func (s *Server) BootApproved(ctx context.Context, pod model.Pod, f model.BootFile) (bool, error) {
	st := s.bootStore()
	if st == nil {
		return false, errNoBootStore
	}
	return st.PodBootFileApproved(ctx, pod.ID, f)
}

func (s *Server) logBoot(level string, pod model.Pod, msg, details string) {
	log.Printf("ratchet [%s] pod %s: %s (%q)", strings.ToUpper(level), pod.Slug, msg, details)
	if s.deps.Logs != nil {
		s.deps.Logs.Record(model.LogEntry{Level: level, Source: "sandbox", PodID: pod.ID, PodSlug: pod.Slug, Message: msg, Details: details})
	}
}

func (s *Server) pendingBootApprovalCounts(ctx context.Context) map[string]int {
	st := s.bootStore()
	if st == nil {
		return nil
	}
	m, err := st.CountPendingPodBootAsks(ctx)
	if err != nil {
		return nil
	}
	return m
}

type podBootApprovalCountPayload struct {
	ID                       string `json:"id"`
	PendingBootApprovalCount int    `json:"pending_boot_approval_count"`
}

// publishBootApprovalCount tells open tabs how many start-up files wait. It
// carries no file content: every member of the Pod gets it.
func (s *Server) publishBootApprovalCount(ctx context.Context, podID string) {
	if s.deps.Hub == nil {
		return
	}
	s.deps.Hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: podID,
		Payload: podBootApprovalCountPayload{ID: podID, PendingBootApprovalCount: s.pendingBootApprovalCounts(ctx)[podID]}})
}

// pinBootFilesOnEnable runs before a policy is saved. When the owner turns
// mode "all" on, the start-up files as they are now in the running container
// become the approved ones. A sleeping Pod is not started for this, so its
// files are not read, nothing is pinned, and its next start asks.
func (s *Server) pinBootFilesOnEnable(ctx context.Context, pod model.Pod, next *model.PodBashApprovalPolicy) error {
	if !gatesBoot(next) || gatesBoot(pod.BashApprovalPolicy) {
		return nil
	}
	st := s.bootStore()
	if st == nil {
		return nil // the gate then refuses to run anything
	}
	var files []model.BootFile
	if sb, ok := s.deps.Sandbox.(bootSandbox); ok {
		rctx, cancel := context.WithTimeout(ctx, bootPinReadTimeout)
		defer cancel()
		read, running, err := sb.ReadBootFiles(rctx, pod)
		switch {
		case err != nil:
			s.logBoot("warn", pod, "Startup files could not be read when approval mode \"all\" was turned on: the next start asks about them", err.Error())
		case !running:
			s.logBoot("info", pod, "Approval mode \"all\" turned on while the Pod was asleep: the next start asks about its startup files", "nothing pinned")
		default:
			files = read
		}
	}
	who := s.deps.UserFromContext(ctx)
	if err := st.SetPodBootPins(ctx, pod.ID, files, who, time.Now().UTC()); err != nil {
		return err
	}
	for _, f := range files {
		if f.Runs && f.Problem == "" {
			s.logBoot("info", pod, model.BootFilePath(f.Kind)+" pinned: approval mode \"all\" was turned on by "+who, "sha256 "+f.SHA256())
		}
	}
	s.publishBootApprovalCount(ctx, pod.ID)
	return nil
}

// dropBootPinsOnDisable runs after a policy was saved: outside of mode "all"
// nothing is pinned and no approval is open.
func (s *Server) dropBootPinsOnDisable(ctx context.Context, pod model.Pod, next *model.PodBashApprovalPolicy) {
	st := s.bootStore()
	if st == nil || gatesBoot(next) || !gatesBoot(pod.BashApprovalPolicy) {
		return
	}
	if err := st.SetPodBootPins(ctx, pod.ID, nil, "", time.Now().UTC()); err != nil {
		log.Printf("ratchet [WARN] pod %s: drop approved startup files: %v", pod.Slug, err)
		return
	}
	s.publishBootApprovalCount(ctx, pod.ID)
}

// bootText is content for the card: exact for text, and with \xNN for every
// byte that is not UTF-8 (JSON would silently replace it).
func bootText(sha string, content []byte) model.PodBootText {
	out := model.PodBootText{SHA256: sha, Text: string(content)}
	if utf8.Valid(content) {
		return out
	}
	out.NotText = true
	var b strings.Builder
	for len(content) > 0 {
		r, n := utf8.DecodeRune(content)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&b, `\x%02x`, content[0])
		} else {
			b.Write(content[:n])
		}
		content = content[n:]
	}
	out.Text = b.String()
	return out
}

// handleListPodBootApprovals returns the Pod's open (and denied) start-up
// approvals and what is approved (GET /api/pods/{podID}/boot-approvals).
// Owner only: services.toml can hold secrets in env.
func (s *Server) handleListPodBootApprovals(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pod, st, ok := s.bootApprovalPod(w, r)
	if !ok {
		return
	}
	asks, pins, err := st.ListPodBootFiles(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := model.PodBootFilesResponse{Approvals: []model.PodBootApproval{}, Pinned: []model.PodBootPinned{}}
	old := map[string]model.PodBootText{}
	for _, p := range pins {
		old[p.Kind] = bootText(p.SHA256, p.Content)
		out.Pinned = append(out.Pinned, model.PodBootPinned{Kind: p.Kind, Path: model.BootFilePath(p.Kind), SHA256: p.SHA256, PinnedBy: p.PinnedBy, PinnedAt: p.PinnedAt})
	}
	for _, a := range asks {
		card := model.PodBootApproval{ID: a.ID, Kind: a.Kind, Path: model.BootFilePath(a.Kind), Status: a.Status,
			New: bootText(a.SHA256, a.Content), CreatedAt: a.CreatedAt, DecidedBy: a.DecidedBy, DecidedAt: a.DecidedAt}
		if t, ok := old[a.Kind]; ok {
			card.Old = &t
		}
		if a.Kind == model.BootFileServices {
			card.Services = autostartServices(r.Context(), a.Content)
		}
		out.Approvals = append(out.Approvals, card)
	}
	writeJSON(w, http.StatusOK, out)
}

func autostartServices(ctx context.Context, data []byte) []model.PodBootService {
	cfg, err := podsvc.ParseContext(ctx, data)
	if err != nil {
		return nil // it was valid when it was stored; the file itself is shown
	}
	var out []model.PodBootService
	for _, svc := range cfg.Services {
		if svc.Autostart {
			out = append(out, model.PodBootService{Name: svc.Name, Command: svc.CommandText(), Cwd: svc.Cwd, Env: svc.EnvText(), Restart: svc.Restart})
		}
	}
	return out
}

// bootApprovalPod loads the Pod for the owner, answering the request itself
// otherwise. Like bash approvals, only the Pod owner passes.
func (s *Server) bootApprovalPod(w http.ResponseWriter, r *http.Request) (model.Pod, model.PodBootStore, bool) {
	st := s.bootStore()
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, errNoBootStore.Error())
		return model.Pod{}, nil, false
	}
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.Pod{}, nil, false
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return model.Pod{}, nil, false
	}
	owner, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, model.PodRoleOwner)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Pod{}, nil, false
	}
	if !owner {
		writeError(w, http.StatusForbidden, "only the Pod owner may approve startup files")
		return model.Pod{}, nil, false
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return model.Pod{}, nil, false
	}
	return pod, st, true
}

// handleDecidePodBootApproval answers one start-up approval
// (POST /api/pods/{podID}/boot-approvals/{askID}).
func (s *Server) handleDecidePodBootApproval(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pod, st, ok := s.bootApprovalPod(w, r)
	if !ok {
		return
	}
	var req model.PodBootDecisionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Decision != "approve" && req.Decision != "deny" {
		writeError(w, http.StatusBadRequest, `decision must be "approve" or "deny"`)
		return
	}
	approve := req.Decision == "approve"
	who := s.deps.UserFromContext(r.Context())
	ask, err := st.DecidePodBootAsk(r.Context(), pod.ID, r.PathValue("askID"), req.SHA256, approve, who, time.Now().UTC())
	switch {
	case errors.Is(err, model.ErrBootAskNotOpen), errors.Is(err, model.ErrBootAskHashMismatch):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		s.writeStoreError(w, err)
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	path := model.BootFilePath(ask.Kind)
	sb, _ := s.deps.Sandbox.(bootSandbox)
	resp := model.PodBootDecisionResponse{ID: ask.ID, Status: "denied"}
	if approve {
		resp.Status, resp.Runs = "approved", "next_start"
		s.logBoot("info", pod, path+" approved by "+who, "sha256 "+ask.SHA256)
		if sb != nil && sb.BootContainerRunning(r.Context(), pod, ask.ContainerID) {
			resp.Runs = "now"
			go s.runApprovedBoot(context.WithoutCancel(r.Context()), sb, pod, ask)
		}
	} else {
		s.logBoot("info", pod, path+" denied by "+who, "sha256 "+ask.SHA256)
		if sb != nil {
			sb.NoteBootDenied(ask.ContainerID, ask.Kind)
		}
	}
	s.publishBootApprovalCount(r.Context(), pod.ID)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) runApprovedBoot(ctx context.Context, sb bootSandbox, pod model.Pod, ask model.PodBootAsk) {
	ctx, cancel := context.WithTimeout(ctx, approvedBootRunTimeout)
	defer cancel()
	path := model.BootFilePath(ask.Kind)
	if err := sb.RunApprovedBoot(ctx, pod, ask.ContainerID, model.BootFile{Kind: ask.Kind, Content: ask.Content, Runs: true}); err != nil {
		s.logBoot("error", pod, path+" was approved, but running it failed", err.Error())
	} else {
		s.logBoot("info", pod, path+" ran after its approval", "sha256 "+ask.SHA256)
	}
	s.publishPodVMStatus(ctx, pod)
}
