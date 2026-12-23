package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A page that restores a backup gives the attempt an id (?import_id=, on the call
// that creates the Pod and on the upload). A browser sends a request again by itself
// when the connection drops before the answer, and the page may never get one: the
// id makes both calls count once, and lets the page ask how the import went.

var importIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

const (
	importRunsPerUser = 32
	importRunTTL      = 24 * time.Hour
	// maxImportRunText bounds what is kept of the texts of an import that ended.
	maxImportRunText = 64 << 10
)

// importStageLimit bounds the reading of the manifest, between the end of the upload
// and the import's own deadline.
var importStageLimit = 10 * time.Minute

var errImportStage = errors.New("the settings in the backup could not be read in time")

// importRepeatWait is how long a repeated upload waits for the first one to be
// complete, or cut off, before it is told that that one runs.
var importRepeatWait = 10 * time.Second

type importPhase int

const (
	importNew     importPhase = iota // its Pod is being created
	importPodMade                    // and no upload into it was let in
	importUploading
	importRestoring
	importEnded
)

// importRun is one attempt. Its fields are importRuns.mu's.
type importRun struct {
	id      string
	podID   string
	created bool // the Pod was made for this id
	phase   importPhase
	at      time.Time     // of phase
	change  chan struct{} // closed at the next change, or when the run is forgotten
	status  int           // of the answer, once it ended
	end     model.PodImportPayload
	gone    bool // the Pod was gone when it ended
}

// importRuns has the recent attempts of each user, in memory only.
type importRuns struct {
	mu    sync.Mutex
	users map[string]map[string]*importRun
}

func (q *importRuns) setLocked(run *importRun, phase importPhase) {
	run.phase, run.at = phase, time.Now()
	close(run.change)
	run.change = make(chan struct{})
}

func (q *importRuns) set(run *importRun, phase importPhase) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.setLocked(run, phase)
}

func (q *importRuns) forgetLocked(user string, run *importRun) {
	delete(q.users[user], run.id)
	if len(q.users[user]) == 0 {
		delete(q.users, user)
	}
	close(run.change)
	run.change = make(chan struct{})
}

func (q *importRuns) forget(user string, run *importRun) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.forgetLocked(user, run)
}

// get returns a copy of the run and its change channel's current value.
func (q *importRuns) get(user, id string) (importRun, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if run := q.users[user][id]; run != nil {
		return *run, true
	}
	return importRun{}, false
}

// addLocked makes a run, and room for it: what is older than importRunTTL goes, and
// the user's oldest one that is not at work. nil: there is no room.
func (q *importRuns) addLocked(user, id string) *importRun {
	for u, runs := range q.users {
		for _, run := range runs {
			if time.Since(run.at) > importRunTTL {
				q.forgetLocked(u, run)
			}
		}
	}
	if len(q.users[user]) >= importRunsPerUser {
		var oldest *importRun
		for _, run := range q.users[user] {
			if (run.phase == importEnded || run.phase == importPodMade) && (oldest == nil || run.at.Before(oldest.at)) {
				oldest = run
			}
		}
		if oldest == nil {
			return nil
		}
		q.forgetLocked(user, oldest)
	}
	if q.users == nil {
		q.users = map[string]map[string]*importRun{}
	}
	if q.users[user] == nil {
		q.users[user] = map[string]*importRun{}
	}
	run := &importRun{id: id, at: time.Now(), change: make(chan struct{})}
	q.users[user][id] = run
	return run
}

// create claims id for the creation of a Pod. mine: the caller creates it. Else seen
// is the attempt that has the id; both are nil when there is no room.
func (q *importRuns) create(user, id string) (mine *importRun, seen *importRun) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if run := q.users[user][id]; run != nil {
		c := *run
		return nil, &c
	}
	return q.addLocked(user, id), nil
}

// start is create for the upload into podID. may: the user can import into that Pod;
// else nothing is claimed.
func (q *importRuns) start(user, id, podID string, may bool) (mine *importRun, seen *importRun) {
	q.mu.Lock()
	defer q.mu.Unlock()
	run := q.users[user][id]
	if run != nil && (!may || run.phase != importPodMade || run.podID != podID) {
		c := *run
		return nil, &c
	}
	if !may {
		return nil, nil
	}
	if run == nil {
		if run = q.addLocked(user, id); run == nil {
			return nil, nil
		}
	}
	run.podID = podID
	q.setLocked(run, importUploading)
	return run, nil
}

func (q *importRuns) finish(run *importRun, status int, end model.PodImportPayload, gone bool) {
	if len(end.Error) > maxImportRunText {
		end.Error = end.Error[:maxImportRunText] + "…"
	}
	n := 0
	for i, w := range end.Warnings {
		if n += len(w); n > maxImportRunText {
			end.Warnings = append(append([]string{}, end.Warnings[:i]...), "There were more warnings.")
			break
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	run.status, run.end, run.gone = status, end, gone
	q.setLocked(run, importEnded)
}

// importID reads the request's import id, if it has one.
func importID(w http.ResponseWriter, r *http.Request) (id string, ok bool) {
	id = r.URL.Query().Get("import_id")
	if id != "" && !importIDRe.MatchString(id) {
		writeError(w, http.StatusBadRequest, "import_id must be 16 to 64 letters, digits, - or _")
		return "", false
	}
	return id, true
}

const tooManyImports = "too many backups are being restored at once: try again when one has finished"

// handleCreatePod creates a Pod, once for each import id.
func (s *Server) handleCreatePod(w http.ResponseWriter, r *http.Request) {
	id, ok := importID(w, r)
	if !ok {
		return
	}
	if id == "" {
		s.createPod(w, r)
		return
	}
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	for {
		run, seen := s.importRuns.create(u.ID, id)
		if run != nil {
			// The Pod is made, or not, whatever becomes of the connection: half of it
			// would stay beside the one that a repeated request makes.
			podID := s.createPod(w, r.WithContext(context.WithoutCancel(r.Context())))
			if podID == "" {
				s.importRuns.forget(u.ID, run)
				return
			}
			s.importRuns.mu.Lock()
			run.podID, run.created = podID, true
			s.importRuns.setLocked(run, importPodMade)
			s.importRuns.mu.Unlock()
			return
		}
		if seen == nil {
			writeError(w, http.StatusTooManyRequests, tooManyImports)
			return
		}
		if seen.phase != importNew {
			// As a fresh read of that Pod: the id is no right to it.
			pod, _, ok := s.requirePodAccess(w, r, seen.podID, model.PodRoleViewer)
			if !ok {
				return
			}
			if !seen.created {
				writeError(w, http.StatusConflict, "this import_id was used for a Pod that was there")
				return
			}
			pod.Locked = s.isPodLocked(pod)
			s.decoratePodSandboxImage(&pod)
			writeJSON(w, http.StatusCreated, pod)
			return
		}
		select {
		case <-seen.change:
		case <-r.Context().Done():
			return
		}
	}
}

type importRunKey struct{}

// userRun is the run of a request, and whose it is.
type userRun struct {
	*importRun
	user string
}

// importOnce is h for the first request with an import id; a later one gets the
// state of that import, or its answer, and starts nothing. An id is claimed only by a
// user who may import into the Pod now. One whose Pod is gone, or who lost it, still
// gets the state of an import they began (importState).
func (s *Server) importOnce(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := importID(w, r)
		if !ok {
			return
		}
		if id == "" {
			h(w, r)
			return
		}
		u, ok := s.currentUser(w, r)
		if !ok {
			return
		}
		podID := r.PathValue("podID")
		wait := time.NewTimer(importRepeatWait)
		defer wait.Stop()
		waited := false
		for {
			may, err := s.mayImport(r.Context(), u, podID)
			if err != nil {
				s.writeStoreError(w, err)
				return
			}
			run, seen := s.importRuns.start(u.ID, id, podID, may)
			switch {
			case run != nil:
				defer s.importRuns.refused(u.ID, run)
				h(w, r.WithContext(context.WithValue(r.Context(), importRunKey{}, &userRun{run, u.ID})))
				return
			case !may && (seen == nil || seen.podID != podID || seen.phase < importUploading):
				writeError(w, http.StatusNotFound, "not found")
				return
			case seen == nil:
				writeError(w, http.StatusTooManyRequests, tooManyImports)
				return
			case seen.podID != podID:
				writeError(w, http.StatusConflict, "this import_id was used for another Pod")
				return
			case seen.phase == importUploading && !waited:
				// The first one can still end as an upload that was cut off, or refused.
				select {
				case <-seen.change:
				case <-wait.C:
					waited = true
				case <-r.Context().Done():
					return
				}
				continue
			}
			// Read all of it first: an answer to half an upload is a broken connection
			// to the browser.
			_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxWorkspaceImportBytes))
			now, ok := s.importRuns.get(u.ID, id)
			if !ok {
				now = *seen
			}
			state := s.importState(r.Context(), u, now)
			switch {
			case now.phase != importEnded:
				writeJSON(w, http.StatusAccepted, state)
			case now.status == http.StatusOK:
				writeJSON(w, http.StatusOK, state)
			default:
				writeError(w, now.status, state.Error)
			}
			return
		}
	}
}

// refused puts the id back to what it was before an import that was refused before it
// began: the answer said why. Only a creation binds an id to a Pod for longer.
func (q *importRuns) refused(user string, run *importRun) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case run.phase != importUploading || q.users[user][run.id] != run:
	case run.created:
		q.setLocked(run, importPodMade)
	default:
		q.forgetLocked(user, run)
	}
}

// mayImport reports whether u can import into the Pod, and so read what is said of an
// import into it, now. A Pod that is gone is no error.
func (s *Server) mayImport(ctx context.Context, u model.User, podID string) (bool, error) {
	pod, err := s.deps.Store.GetPod(ctx, podID)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.hasPodAccess(ctx, u, pod, model.PodRoleOwner)
}

// textAccess is whether a user may read the texts of an import. The zero value: no.
type textAccess struct {
	may     bool
	unknown bool // the check itself failed: not shown either, but not for want of access
}

func (a textAccess) hidden() string {
	if a.unknown {
		return "The reason is not shown: your access to the Pod could not be checked."
	}
	return "The reason is not shown: you no longer have access to the Pod."
}

// of returns end with its texts, or its bare state.
func (a textAccess) of(end model.PodImportPayload) model.PodImportPayload {
	if a.may {
		return end
	}
	end.Warnings = nil
	if end.Error != "" {
		end.Error = a.hidden()
	}
	return end
}

// importReaders tells which of users may read the texts of an import that has just
// ended: they are the Pod's. When that is gone, so is what could forbid it, and the
// text says no more than that.
func (s *Server) importReaders(podID string, users ...string) map[string]textAccess {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	readers := map[string]textAccess{}
	for _, id := range users {
		var a textAccess
		u, err := s.deps.Store.GetUser(ctx, id)
		if err == nil && !u.Disabled {
			a.may, err = s.mayImport(ctx, u, podID)
		}
		a.unknown = err != nil && !errors.Is(err, model.ErrNotFound)
		if !a.may && s.podGone(podID) {
			a.may = true
		}
		readers[id] = a
	}
	return readers
}

// importState is what u is told of a run of theirs that had an upload.
func (s *Server) importState(ctx context.Context, u model.User, run importRun) model.PodImportPayload {
	if run.phase != importEnded {
		return model.PodImportPayload{ImportID: run.id, State: "running", PodID: run.podID}
	}
	end := run.end
	if end.Error == "" && len(end.Warnings) == 0 {
		return end
	}
	// The texts can have words from the workspace.
	pod, err := s.deps.Store.GetPod(ctx, run.podID)
	if errors.Is(err, model.ErrNotFound) && run.gone {
		return end
	}
	var a textAccess
	if err == nil {
		a.may, err = s.hasPodAccess(ctx, u, pod, model.PodRoleOwner)
	}
	if err != nil || !a.may {
		return textAccess{unknown: err != nil && !errors.Is(err, model.ErrNotFound)}.of(end)
	}
	if s.isPodLocked(pod) {
		if end.Error != "" {
			end.Error = "The reason is not shown while the Pod is locked."
		}
		if len(end.Warnings) > 0 {
			end.Warnings = []string{"The warnings are not shown while the Pod is locked."}
		}
	}
	return end
}

// handleGetImport tells the user who began an import how it is or went.
func (s *Server) handleGetImport(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	run, ok := s.importRuns.get(u.ID, r.PathValue("importID"))
	if !ok || run.phase < importUploading {
		writeError(w, http.StatusNotFound, "no such import")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, s.importState(r.Context(), u, run))
}

// importUpload is the body of an import. Its ctx ends with the request while the
// upload lasts, and no more once all of it was read: what is left to do does not need
// the client. A server notices that a client left only after it has read the body, so
// the two can come at the same moment.
type importUpload struct {
	src    io.Reader
	ctx    context.Context
	reads  chan struct{} // held during a Read
	done   atomic.Bool   // all was read
	onDone func()
}

func newImportUpload(rctx context.Context, src io.Reader, onDone func()) (up *importUpload, stop func()) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(rctx))
	up = &importUpload{src: src, ctx: ctx, reads: make(chan struct{}, 1), onDone: func() {
		time.AfterFunc(importStageLimit, func() { cancel(errImportStage) })
		onDone()
	}}
	unlink := context.AfterFunc(rctx, func() {
		// The read under way tells whether that was all; without the client it ends.
		select {
		case up.reads <- struct{}{}:
			defer func() { <-up.reads }()
			if up.done.Load() {
				return
			}
		case <-time.After(2 * time.Second):
		}
		cancel(nil)
	})
	return up, func() { unlink(); cancel(nil) }
}

func (up *importUpload) Read(p []byte) (int, error) {
	up.reads <- struct{}{}
	defer func() { <-up.reads }()
	n, err := up.src.Read(p)
	if err == io.EOF && !up.done.Swap(true) {
		up.onDone()
	}
	return n, err
}

func (up *importUpload) complete() bool { return up.done.Load() }
