package server

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type raceLifecycleSandbox struct {
	mu           sync.Mutex
	browserAlive map[string]bool
	ensureHook   func(podID string)
	stopHook     func(podID string)
}

func (s *raceLifecycleSandbox) EnsurePodCDP(_ context.Context, pod model.Pod, _ bool) (int, error) {
	if s.ensureHook != nil {
		s.ensureHook(pod.ID)
	}
	s.mu.Lock()
	if s.browserAlive == nil {
		s.browserAlive = map[string]bool{}
	}
	s.browserAlive[pod.ID] = true
	s.mu.Unlock()
	return 45123, nil
}

func (s *raceLifecycleSandbox) StopPodCDP(_ context.Context, pod model.Pod) error {
	if s.stopHook != nil {
		s.stopHook(pod.ID)
	}
	s.mu.Lock()
	if s.browserAlive != nil {
		s.browserAlive[pod.ID] = false
	}
	s.mu.Unlock()
	return nil
}

func (s *raceLifecycleSandbox) DialPodPort(context.Context, model.Pod, int) (net.Conn, error) {
	return nil, io.EOF
}

func (s *raceLifecycleSandbox) WriteWorkspaceFile(context.Context, model.Pod, string, io.Reader) (int64, error) {
	return 0, nil
}

// TestPreviewCDPManagerLockOrderStress exercises concurrent getOrCreateSession,
// peekSession, beginOp/endOp, addViewer/removeViewer, SetPreviewCDPIdleGrace,
// and onIdleTimeout calls to prove there is no AB-BA deadlock between mgr.mu
// and sess.mu.
func TestPreviewCDPManagerLockOrderStress(t *testing.T) {
	sb := &raceLifecycleSandbox{}
	srv := &Server{}
	mgr := &previewCDPManager{
		s:        srv,
		sandbox:  sb,
		nowFn:    time.Now,
		sessions: make(map[string]*podCDPSession),
		podGates: make(map[string]*sync.Mutex),
		podPorts: make(map[string]int),
	}
	mgr.idleGraceNs.Store(int64(time.Millisecond))
	mgr.sweepIntervalNs.Store(int64(time.Hour))
	srv.previewCDP = mgr

	pod := model.Pod{ID: "pod-lock-stress", Slug: "lock-stress"}
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	done := make(chan struct{})
	var wg sync.WaitGroup

	// Goroutine group A: mgr.mu -> sess.mu paths (getOrCreateSession, peekSession, idleGrace updates).
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 400; j++ {
				select {
				case <-done:
					return
				default:
				}
				srv.SetPreviewCDPIdleGrace(time.Duration(1+(j%3)) * time.Millisecond)
				_ = mgr.getOrCreateSession(pod, "user-1", "sess-1")
				_ = mgr.peekSession(pod.ID)
				_ = mgr.activeCDPPort(pod.ID)
			}
		}(i)
	}

	// Goroutine group B: sess.mu -> scheduleIdleStopLocked paths (beginOp/endOp, addViewer/removeViewer).
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 400; j++ {
				select {
				case <-done:
					return
				default:
				}
				sess := mgr.getOrCreateSession(pod, "user-1", "sess-1")
				if sess.beginOp() {
					sess.endOp()
				}
				v := newCDPViewer(&wsConn{conn: c1}, "user-1", "sess-1")
				sess.addViewer(v)
				sess.removeViewer(v)
			}
		}()
	}

	waitCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitCh)
	}()

	select {
	case <-waitCh:
		close(done)
	case <-time.After(10 * time.Second):
		close(done)
		t.Fatal("deadlock detected under concurrent previewCDPManager lock stress")
	}
	mgr.closePod(pod.ID, "stopped")
}

// TestPreviewCDPIdleTimeoutNeverKillsReconnectedBrowser deterministically pauses
// onIdleTimeout right before StopPodCDP (or interleaves reconnects with
// onIdleTimeout) to verify a newly reconnected session's browser is never left
// stopped by an expiring session.
func TestPreviewCDPIdleTimeoutNeverKillsReconnectedBrowser(t *testing.T) {
	var stopAttempts atomic.Int32
	sb := &raceLifecycleSandbox{
		stopHook: func(string) {
			stopAttempts.Add(1)
			time.Sleep(5 * time.Millisecond)
		},
	}
	srv := &Server{}
	mgr := &previewCDPManager{
		s:        srv,
		sandbox:  sb,
		nowFn:    time.Now,
		sessions: make(map[string]*podCDPSession),
		podGates: make(map[string]*sync.Mutex),
		podPorts: make(map[string]int),
	}
	mgr.idleGraceNs.Store(int64(2 * time.Millisecond))
	mgr.sweepIntervalNs.Store(int64(time.Hour))
	srv.previewCDP = mgr

	pod := model.Pod{ID: "pod-idle-race", Slug: "idle-race"}

	for iter := 0; iter < 30; iter++ {
		sess1 := mgr.getOrCreateSession(pod, "u1", "")
		if _, err := sb.EnsurePodCDP(context.Background(), pod, true); err != nil {
			t.Fatal(err)
		}
		// Arm idle timer on sess1, then race a fresh reconnect right as the
		// idle timer fires, acquiring podLifecycleLock before EnsurePodCDP the
		// exact same way ensureConnectedLocked does.
		if sess1.beginOp() {
			sess1.endOp()
		}
		time.Sleep(2 * time.Millisecond)

		sess2 := mgr.getOrCreateSession(pod, "u1", "")
		if !sess2.beginOp() {
			// sess1 was still open and active when we grabbed it, or retry once.
			sess2 = mgr.getOrCreateSession(pod, "u1", "")
			if !sess2.beginOp() {
				t.Fatal("fresh session unexpectedly closed")
			}
		}
		gate := mgr.podLifecycleLock(pod.ID)
		gate.Lock()
		_, _ = sb.EnsurePodCDP(context.Background(), pod, true)
		gate.Unlock()

		// Give any concurrent onIdleTimeout callback time to finish.
		time.Sleep(8 * time.Millisecond)

		sb.mu.Lock()
		alive := sb.browserAlive[pod.ID]
		sb.mu.Unlock()
		sess2.endOp()
		if !alive {
			t.Fatalf("iter %d: expiring onIdleTimeout killed freshly reconnected browser!", iter)
		}
		mgr.closePod(pod.ID, "stopped")
	}
}

// To close the preview of a Pod, as a lock does, does not wait for ever for the browser: not
// for one who starts it, nor for its end.
func TestClosePodGivesUpOnBrowser(t *testing.T) {
	limit := stopPodCDPTimeout
	defer func() { stopPodCDPTimeout = limit }()
	stopPodCDPTimeout = 50 * time.Millisecond
	for _, hangs := range []string{"start", "end"} {
		goOn, ended := make(chan struct{}), make(chan struct{}, 1)
		sb := &raceLifecycleSandbox{stopHook: func(string) {
			if hangs == "end" {
				<-goOn
			}
			ended <- struct{}{}
		}}
		srv := &Server{}
		mgr := &previewCDPManager{s: srv, sandbox: sb, nowFn: time.Now, sessions: map[string]*podCDPSession{}, podGates: map[string]*sync.Mutex{}, podPorts: map[string]int{}}
		mgr.sweepIntervalNs.Store(int64(time.Hour))
		srv.previewCDP = mgr
		mgr.getOrCreateSession(model.Pod{ID: "p"}, "u", "")
		gate := mgr.podLifecycleLock("p")
		if hangs == "start" {
			gate.Lock()
		}
		closed := make(chan struct{})
		go func() { srv.ClosePodCDPSessions("p"); close(closed) }()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Errorf("the %s of the browser hangs: still waiting", hangs)
		}
		if hangs == "start" {
			gate.Unlock()
		}
		close(goOn)
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Errorf("the %s of the browser hung: it is not ended afterwards", hangs)
		}
		<-closed
		gate.Lock() // the rest is done
		gate.Unlock()
	}
}
