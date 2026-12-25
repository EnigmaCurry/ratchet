package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// Approval of a Pod's start-up files (bootstrap.sh and the autostart services)
// in bash approval mode "all": the server is the sandbox's BootGate, and the
// Pod owner answers through the routes below. See docs/design.md section 4.3.

var (
	_ sandbox.BootGate = (*Server)(nil)
	_ bootSandbox      = (*sandbox.SandboxManager)(nil)
	_ bootGateSetter   = (*sandbox.SandboxManager)(nil)
)

// bootGateSetter is a sandbox that asks a gate before it runs start-up files.
// New sets it, so that a server never has a sandbox without the gate.
type bootGateSetter interface{ SetBootGate(sandbox.BootGate) }

// bootSandbox is the slice of SandboxManager this file needs.
type bootSandbox interface {
	ReadBootFiles(ctx context.Context, pod model.Pod) (files []model.BootFile, containerID string, err error)
	BootContainerRunning(ctx context.Context, pod model.Pod, containerID string) bool
	RunApprovedBoot(ctx context.Context, pod model.Pod, containerID string, f model.BootFile) error
	NoteBootDecision(ctx context.Context, pod model.Pod, state string)
	KeepBootUnrun(ctx context.Context, pod model.Pod)
	BootFileUnrun(ctx context.Context, pod model.Pod, containerID, kind string) bool
}

// bootAskReadTimeout bounds reading a running Pod's start-up files when mode
// "all" is turned on.
const bootAskReadTimeout = 20 * time.Second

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
		// "info": the count published below already tells the owner.
		s.logBoot("info", pod, fmt.Sprintf("%s was not run: %s (approval mode \"all\")", model.BootFilePath(f.Kind), why), "sha256 "+f.SHA256())
	}
	if v.Changed {
		var asked []string
		if v.Held != "" {
			asked = []string{model.BootFilePath(f.Kind)}
		}
		s.publishBootApprovalCount(ctx, pod.ID, asked...)
	}
	return v, nil
}

// ApprovedBootContent implements sandbox.BootGate.
func (s *Server) ApprovedBootContent(ctx context.Context, pod model.Pod, kind string) ([]byte, error) {
	st := s.bootStore()
	if st == nil {
		return nil, errNoBootStore
	}
	return st.ApprovedPodBootContent(ctx, pod.ID, kind)
}

// HeldBoot implements sandbox.BootGate.
func (s *Server) HeldBoot(ctx context.Context, pod model.Pod, containerID string) []model.BootHeld {
	st := s.bootStore()
	if st == nil {
		return nil
	}
	held, err := st.HeldPodBootFiles(ctx, pod.ID, containerID)
	if err != nil {
		log.Printf("ratchet [WARN] pod %s: list held startup files: %v", pod.Slug, err)
	}
	return held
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
	// Asked are the paths of the files that are new to the owner.
	Asked []string `json:"boot_files_asked,omitempty"`
}

// publishBootApprovalCount tells open tabs how many start-up files wait. It
// carries no file content: every member of the Pod gets it. asked are the paths
// of the files that have just been put up.
func (s *Server) publishBootApprovalCount(ctx context.Context, podID string, asked ...string) {
	if s.deps.Hub == nil {
		return
	}
	s.deps.Hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: podID,
		Payload: podBootApprovalCountPayload{ID: podID, PendingBootApprovalCount: s.pendingBootApprovalCounts(ctx)[podID], Asked: asked}})
}

// publishBootStatus publishes the Pod's container status in the background: a
// starting Pod can hold its lock for minutes.
func (s *Server) publishBootStatus(ctx context.Context, pod model.Pod) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), approvedBootRunTimeout)
	go func() {
		defer cancel()
		s.publishPodVMStatus(ctx, pod)
	}()
}

// lockPodPolicy makes changes of a Pod's policy one at a time: a slow "off" must
// not drop the approvals and cards of the "all" that follows it. The wait can be
// long, so read what is written back only after it, and go on when the client
// has gone away meanwhile. unlock may be called more than once.
func (s *Server) lockPodPolicy(podID string) (unlock func()) {
	p := s.podPolicy(podID)
	p.Lock()
	return sync.OnceFunc(p.Unlock)
}

// lockPodLimits makes changes of a Pod's CPU and memory limits one at a time. They are
// stored together, so one that sets only the CPUs has to know the memory as it is: read the
// Pod after this. Its holder can wait minutes for the engine, so it is taken before
// lockPodPolicy, never by one who has that: turning mode "all" on must not wait for it.
// unlock may be called more than once.
func (s *Server) lockPodLimits(podID string) (unlock func()) {
	p := s.podPolicy(podID)
	p.limits.Lock()
	return sync.OnceFunc(p.limits.Unlock)
}

// lockPodAutoLock is held while a Pod's auto-lock time is saved, or read, and given to the
// Vault, so that the Vault has the one that was saved last. Take it after the other two.
func (s *Server) lockPodAutoLock(podID string) (unlock func()) {
	p := s.podPolicy(podID)
	p.autoLock.Lock()
	return p.autoLock.Unlock
}

// podPolicyState has the locks of lockPodPolicy, lockPodLimits and lockPodAutoLock, and how
// often the Pod's policy was saved, or found and relied on by an import, under the first.
type podPolicyState struct {
	sync.Mutex
	limits   sync.Mutex
	autoLock sync.Mutex
	changes  atomic.Int64
}

func (s *Server) podPolicy(podID string) *podPolicyState {
	p, _ := s.podPolicies.LoadOrStore(podID, &podPolicyState{})
	return p.(*podPolicyState)
}

// changePodPolicyLocked saves a Pod's new policy with save and then settles its
// start-up files. The caller holds lockPodPolicy. save gets the context to use:
// a change that was asked for is made although the client went away.
func (s *Server) changePodPolicyLocked(ctx context.Context, podID string, next *model.PodBashApprovalPolicy, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	ctx = context.WithoutCancel(ctx)
	before, err := s.deps.Store.GetPod(ctx, podID)
	if err != nil {
		return model.Pod{}, err
	}
	updated, err := save(ctx)
	if err != nil {
		return updated, err
	}
	s.podPolicy(podID).changes.Add(1)
	s.bootFilesOnPolicyChange(ctx, updated, before.BashApprovalPolicy, next)
	return updated, nil
}

// bootFilesOnPolicyChange runs after a Pod's policy went from prev to next.
// Turning mode "all" on approves nothing: the owner is asked at once about each
// start-up file of the running container, and what these have started keeps
// running. A sleeping Pod is not started for this; its next start asks. Outside
// of mode "all" nothing is approved and nothing waits. Called by changePodPolicyLocked,
// with a context that does not end with the request.
func (s *Server) bootFilesOnPolicyChange(ctx context.Context, pod model.Pod, prev, next *model.PodBashApprovalPolicy) {
	st := s.bootStore()
	if st == nil || gatesBoot(prev) == gatesBoot(next) {
		return
	}
	var asked []string
	defer func() { s.publishBootApprovalCount(ctx, pod.ID, asked...) }()
	sb, ok := s.deps.Sandbox.(bootSandbox)
	if ok && !gatesBoot(next) {
		kctx, cancel := context.WithTimeout(ctx, bootAskReadTimeout)
		sb.KeepBootUnrun(kctx, pod)
		cancel()
	}
	err := st.ClearPodBootFiles(ctx, pod.ID)
	// From here on: the store can have been busy for longer.
	rctx, cancel := context.WithTimeout(ctx, bootAskReadTimeout)
	defer cancel()
	if err != nil {
		log.Printf("ratchet [WARN] pod %s: drop approved startup files: %v", pod.Slug, err)
		if ok {
			sb.NoteBootDecision(rctx, pod, heldState(next)) // cards' approvals end all the same
		}
		return
	}
	if !ok {
		return
	}
	// What the Pod's status and services say of files held before is over.
	defer s.publishBootStatus(ctx, pod)
	sb.NoteBootDecision(rctx, pod, heldState(next))
	if !gatesBoot(next) {
		return
	}
	files, cid, err := sb.ReadBootFiles(rctx, pod)
	if err != nil {
		s.logBoot("warn", pod, "Startup files could not be read when approval mode \"all\" was turned on: the next start asks about them", err.Error())
		return
	}
	if cid == "" {
		return
	}
	for _, f := range files {
		// No container: this one has run the file already, so approving it
		// must not run it a second time. Unless its start held the file back,
		// and the mode was off for a while since.
		heldIn, when := "", "before the next Pod start"
		if sb.BootFileUnrun(rctx, pod, cid, f.Kind) {
			heldIn, when = cid, "before it runs"
		}
		v, err := st.CheckPodBootFile(ctx, pod.ID, heldIn, f, time.Now().UTC())
		switch {
		case err != nil:
			s.logBoot("warn", pod, model.BootFilePath(f.Kind)+" could not be put up for approval: the next start asks about it", err.Error())
		case v.Held != "":
			asked = append(asked, model.BootFilePath(f.Kind))
			s.logBoot("info", pod, model.BootFilePath(f.Kind)+" needs approval "+when+" (approval mode \"all\" was turned on)", "sha256 "+f.SHA256())
		}
	}
}

// heldState is what NoteBootDecision gets for a file held before the policy
// became next.
func heldState(next *model.PodBashApprovalPolicy) string {
	if gatesBoot(next) {
		return model.BootHeldPending
	}
	return ""
}

// bootText is content for the card. With escape every byte that is not UTF-8 is
// written as \xNN (JSON would silently replace it) and a backslash as \\, so the
// byte 0xff and a typed \xff differ.
func bootText(sha string, content []byte, escape bool) model.PodBootText {
	out := model.PodBootText{SHA256: sha, Text: string(content), NotText: !utf8.Valid(content)}
	if !escape {
		return out
	}
	var b strings.Builder
	for len(content) > 0 {
		r, n := utf8.DecodeRune(content)
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, content[0])
		case r == '\\':
			b.WriteString(`\\`)
		default:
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
	out := model.PodBootFilesResponse{Approvals: []model.PodBootApproval{}, Pinned: []model.PodBootPinned{}, Problems: []model.PodBootProblem{}}
	old := map[string]model.PodBootPin{}
	for _, p := range pins {
		old[p.Kind] = p
		out.Pinned = append(out.Pinned, model.PodBootPinned{Kind: p.Kind, Path: model.BootFilePath(p.Kind), SHA256: p.SHA256, PinnedBy: p.PinnedBy, PinnedAt: p.PinnedAt})
	}
	sb, _ := s.deps.Sandbox.(bootSandbox)
	for _, a := range asks {
		if a.Status == model.BootHeldProblem {
			out.Problems = append(out.Problems, model.PodBootProblem{Kind: a.Kind, Path: model.BootFilePath(a.Kind), Detail: a.Problem})
			continue
		}
		p, changed := old[a.Kind]
		escape := !utf8.Valid(a.Content) || !utf8.Valid(p.Content)
		card := model.PodBootApproval{ID: a.ID, Kind: a.Kind, Path: model.BootFilePath(a.Kind), Status: a.Status,
			New: bootText(a.SHA256, a.Content, escape), Escaped: escape, InUse: a.ContainerID == "", Runs: bootRuns(r.Context(), sb, pod, a),
			CreatedAt: a.CreatedAt, DecidedBy: a.DecidedBy, DecidedAt: a.DecidedAt}
		if changed {
			t := bootText(p.SHA256, p.Content, escape)
			card.Old = &t
		}
		if a.Kind == model.BootFileServices {
			card.Services = bootServices(r.Context(), a.Content)
		}
		out.Approvals = append(out.Approvals, card)
	}
	writeJSON(w, http.StatusOK, out)
}

// bootRuns says when a file runs that is approved now: in the container that
// held it, if that still runs, else at the next start.
func bootRuns(ctx context.Context, sb bootSandbox, pod model.Pod, a model.PodBootAsk) string {
	if sb != nil && a.ContainerID != "" && sb.BootContainerRunning(ctx, pod, a.ContainerID) {
		return "now"
	}
	return "next_start"
}

func bootServices(ctx context.Context, data []byte) []model.PodBootService {
	cfg, err := podsvc.ParseContext(ctx, data)
	if err != nil {
		return nil // it was valid when it was stored; the file itself is shown
	}
	var out []model.PodBootService
	for _, svc := range cfg.Services {
		out = append(out, model.PodBootService{Name: svc.Name, Command: svc.CommandText(), Cwd: svc.Cwd, Env: svc.EnvText(), Restart: svc.Restart, Autostart: svc.Autostart})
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
		resp.Status, resp.Runs = "approved", bootRuns(r.Context(), sb, pod, ask)
		s.logBoot("info", pod, path+" approved by "+who, "sha256 "+ask.SHA256)
		if resp.Runs == "now" {
			go s.runApprovedBoot(context.WithoutCancel(r.Context()), sb, pod, ask)
		}
	} else {
		s.logBoot("info", pod, path+" denied by "+who, "sha256 "+ask.SHA256)
		if sb != nil && ask.Kind == model.BootFileServices {
			sb.NoteBootDecision(r.Context(), pod, model.BootHeldDenied)
		}
	}
	s.publishBootApprovalCount(r.Context(), pod.ID)
	s.publishBootStatus(r.Context(), pod)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) runApprovedBoot(ctx context.Context, sb bootSandbox, pod model.Pod, ask model.PodBootAsk) {
	ctx, cancel := context.WithTimeout(ctx, approvedBootRunTimeout)
	defer cancel()
	path := model.BootFilePath(ask.Kind)
	if err := sb.RunApprovedBoot(ctx, pod, ask.ContainerID, model.BootFile{Kind: ask.Kind, Content: ask.Content, Runs: true}); errors.Is(err, model.ErrPodDeleted) {
		return // nobody is left to tell
	} else if err != nil {
		s.logBoot("error", pod, path+" was approved, but running it failed", err.Error())
	} else {
		s.logBoot("info", pod, path+" ran after its approval", "sha256 "+ask.SHA256)
	}
	s.publishPodVMStatus(ctx, pod)
}
