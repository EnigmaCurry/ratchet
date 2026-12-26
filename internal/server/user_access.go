package server

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const msgAccountDisabled = "account is disabled"

// errAccountDisabled is the cause with which openRequests ends a request.
var errAccountDisabled = errors.New(msgAccountDisabled)

// openRequests are the requests under way of each user: event streams, terminals and SSH
// connections last for days, and must not outlive the access of who opened them.
type openRequests struct {
	mu     sync.Mutex
	byUser map[string]map[*context.CancelCauseFunc]struct{}
}

// begin returns a context that ends with ctx, with done, or with endAll of the user.
func (o *openRequests) begin(ctx context.Context, userID string) (_ context.Context, done func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	key := &cancel
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byUser == nil {
		o.byUser = map[string]map[*context.CancelCauseFunc]struct{}{}
	}
	if o.byUser[userID] == nil {
		o.byUser[userID] = map[*context.CancelCauseFunc]struct{}{}
	}
	o.byUser[userID][key] = struct{}{}
	return ctx, func() {
		cancel(nil)
		o.mu.Lock()
		defer o.mu.Unlock()
		if delete(o.byUser[userID], key); len(o.byUser[userID]) == 0 {
			delete(o.byUser, userID)
		}
	}
}

// endAll ends the requests of a user as if their client had left.
func (o *openRequests) endAll(userID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for cancel := range o.byUser[userID] {
		(*cancel)(errAccountDisabled)
	}
}

// admitRequest answers a request of a disabled user with 403. Any other goes on to next, with
// a context that ends when the user is disabled: it is registered before the user is read,
// so that one or the other sees a change that comes between.
func (s *Server) admitRequest(w http.ResponseWriter, r *http.Request, userID string, next http.HandlerFunc) {
	ctx, done := s.openRequests.begin(r.Context(), userID)
	defer done()
	aw := &admittedWriter{ResponseWriter: w, ctx: ctx}
	if s.deps.Store != nil {
		u, err := model.FindUser(ctx, s.deps.Store, userID)
		if err != nil && !errors.Is(err, store.ErrNotFound) { // currentUser makes the row of a new user
			s.writeStoreError(aw, err)
			return
		}
		if u.Disabled {
			writeError(w, http.StatusForbidden, msgAccountDisabled)
			return
		}
		if err == nil && u.ID != userID { // the login gave their username
			s.admitRequest(w, r, u.ID, next)
			return
		}
	}
	next(aw, r.WithContext(ctx))
	if !aw.begun && aw.cutOff() {
		aw.WriteHeader(http.StatusInternalServerError)
	}
}

// admittedWriter answers a request that failed because its user was disabled meanwhile with
// 403, whatever its handler made of that. What had begun, or was done, stays as it is.
type admittedWriter struct {
	http.ResponseWriter
	ctx     context.Context
	begun   bool
	refused bool // the handler's own text goes nowhere
}

func (w *admittedWriter) cutOff() bool { return context.Cause(w.ctx) == errAccountDisabled }

func (w *admittedWriter) WriteHeader(status int) {
	if w.begun {
		return
	}
	w.begun = status >= 200
	if w.refused = status >= 400 && w.cutOff(); w.refused {
		w.Header().Del("Content-Length")
		writeError(w.ResponseWriter, http.StatusForbidden, msgAccountDisabled)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *admittedWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.refused {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *admittedWriter) Flush() {
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *admittedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.begun = w.begun || err == nil
	return conn, brw, err
}

func (w *admittedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// admitUsers is admitRequest for the whole API behind the login. Many handlers need only
// the user's name; with a proxy in front, which knows nothing of Ratchet's accounts, nothing
// else would stop a disabled user there. The page itself holds no data and still loads.
func (s *Server) admitUsers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userID := strings.TrimSpace(s.deps.UserFromContext(r.Context()))
		if userID == "" || !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		s.admitRequest(w, r, userID, next.ServeHTTP)
	})
}

// requireActiveOwner answers 403 to a credential that is not a login, such as the secret of
// a paired device, whose user is disabled or gone.
func (s *Server) requireActiveOwner(w http.ResponseWriter, r *http.Request, userID string) bool {
	u, err := model.FindUser(r.Context(), s.deps.Store, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeStoreError(w, err)
		return false
	}
	if err != nil || u.Disabled {
		writeError(w, http.StatusForbidden, msgAccountDisabled)
		return false
	}
	return true
}

// applyUserAccess makes what is open follow the user as stored: a disabled user's requests
// end and the event hub refuses them, until they are enabled again. Of two changes at once
// the later one counts, whichever comes here last. Matrix is told of the change from before.
func (s *Server) applyUserAccess(ctx context.Context, before, u model.User) {
	u = s.applyOpenAccess(ctx, u)
	if u.Disabled {
		_ = s.deps.Store.DeleteAllAuthSessions(ctx, u.ID)
		// Disabling also ends the user's previews in proxy and dev modes,
		// which have no login session to delete.
		s.RevalidatePreviewSessions(ctx)
		if s.deps.Matrix != nil {
			s.deps.Matrix.OnUserDisabled(ctx, u.ID)
		}
	} else if before.Disabled && s.deps.Matrix != nil {
		s.deps.Matrix.Kick()
	}
}

// applyAskedAccess is for a change that failed, of a user who cannot be read: it may be
// stored or not. Either way nobody gets in by this, as each new request reads the user.
func (s *Server) applyAskedAccess(userID string, disabled bool) {
	s.userAccessMu.Lock()
	defer s.userAccessMu.Unlock()
	if disabled {
		s.openRequests.endAll(userID)
	} else {
		s.setHubDisabled(userID, false) // or they would get no events once they are let in
	}
}

func (s *Server) setHubDisabled(userID string, disabled bool) {
	if hub, ok := s.deps.Hub.(interface {
		SetUserDisabled(userID string, disabled bool)
	}); ok {
		hub.SetUserDisabled(userID, disabled)
	}
}

// applyOpenAccess is applyUserAccess for requests and events. It returns the user as stored.
func (s *Server) applyOpenAccess(ctx context.Context, u model.User) model.User {
	s.userAccessMu.Lock()
	defer s.userAccessMu.Unlock()
	if cur, err := s.deps.Store.GetUser(ctx, u.ID); err == nil {
		u = cur
	}
	s.setHubDisabled(u.ID, u.Disabled)
	if u.Disabled {
		s.openRequests.endAll(u.ID)
	}
	return u
}
