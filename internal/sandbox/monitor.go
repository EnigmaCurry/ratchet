package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Monitor tuning knobs. monitorBatchWindow and maxMonitorEventsPerMin are
// package variables so unit tests can shorten them; StartMonitor copies them into
// the monitor, whose goroutines outlive StopMonitor and must not read them.
var (
	// monitorBatchWindow is how long the batcher waits for more stdout before
	// flushing a batch of complete lines.
	monitorBatchWindow = 250 * time.Millisecond
	// maxMonitorEventsPerMin bounds batch emissions in a sliding minute before
	// a monitor is rate-stopped as noisy.
	maxMonitorEventsPerMin = 40
	// monitorEventWindow is the sliding window over which batch emissions are
	// counted for the flood guard.
	monitorEventWindow = time.Minute
)

const (
	// maxMonitorBatchBytes flushes a batch immediately once this much stdout
	// is buffered (before the debounce window elapses).
	maxMonitorBatchBytes = 16 * 1024
	// maxActiveMonitorsPerPod bounds concurrent background monitors per Pod.
	maxActiveMonitorsPerPod = 16
	// monitorStderrTailMax is the tail of stderr kept for failure notices.
	monitorStderrTailMax = 4096
	// monitorKillTimeout bounds one best-effort process-group kill.
	monitorKillTimeout = 5 * time.Second
)

// podMonitor is one running background shell monitor tracked on a podState.
type podMonitor struct {
	ID             string
	PodID          string
	PodSlug        string
	BotID          string
	Description    string
	Command        string
	Cwd            string
	Persistent     bool
	TimeoutSeconds int
	StartedAt      time.Time

	containerID string
	pidFile     string
	cancel      context.CancelFunc

	batchWindow     time.Duration // monitorBatchWindow at start
	maxEventsPerMin int           // maxMonitorEventsPerMin at start

	stopped     atomic.Bool
	aborted     atomic.Bool
	rateStopped atomic.Bool
	eventsSent  atomic.Int64
}

func (mon *podMonitor) info() model.MonitorInfo {
	return model.MonitorInfo{
		MonitorID:      mon.ID,
		PodID:          mon.PodID,
		PodSlug:        mon.PodSlug,
		BotID:          mon.BotID,
		Description:    mon.Description,
		Command:        mon.Command,
		Cwd:            mon.Cwd,
		Persistent:     mon.Persistent,
		TimeoutSeconds: mon.TimeoutSeconds,
		EventsSent:     int(mon.eventsSent.Load()),
		StartedAt:      mon.StartedAt,
	}
}

// SetMonitorCallback registers the callback that receives MonitorNotice events
// from running monitors.
func (m *SandboxManager) SetMonitorCallback(cb func(model.MonitorNotice)) {
	m.monitorCbMu.Lock()
	m.monitorCb = cb
	m.monitorCbMu.Unlock()
}

// fireMonitorNotice delivers n unless mon was stopped or aborted: the batcher
// can be mid-batch, or killing a noisy monitor, when that happens. A delivery
// already under way is not waited for.
func (m *SandboxManager) fireMonitorNotice(mon *podMonitor, n model.MonitorNotice) {
	if mon.stopped.Load() || mon.aborted.Load() {
		return
	}
	m.monitorCbMu.RLock()
	cb := m.monitorCb
	m.monitorCbMu.RUnlock()
	if cb != nil {
		cb(n)
	}
}

// StartMonitor launches a background shell command whose stdout is streamed
// back in batched MonitorNotice events. It returns once the exec is created and
// the streaming goroutine has been registered; the command itself runs in the
// background.
func (m *SandboxManager) StartMonitor(ctx context.Context, req model.MonitorRequest) (model.MonitorInfo, error) {
	if strings.TrimSpace(req.Command) == "" {
		return model.MonitorInfo{}, errors.New("sandbox: monitor command is required")
	}
	if strings.TrimSpace(req.Description) == "" {
		return model.MonitorInfo{}, errors.New("sandbox: monitor description is required")
	}

	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = workspaceDir
	} else {
		cwd = strings.TrimSuffix(cwd, "/")
		if cwd == "" {
			cwd = "/"
		}
	}

	timeout := req.TimeoutSeconds
	if req.Persistent {
		timeout = 0
	} else {
		if timeout <= 0 {
			timeout = 600
		}
		if timeout > 86400 {
			timeout = 86400
		}
	}

	ps := m.getPodState(podKey(req.Pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = req.Pod

	ps.monMu.Lock()
	if ps.monitors == nil {
		ps.monitors = map[string]*podMonitor{}
	}
	if len(ps.monitors) >= maxActiveMonitorsPerPod {
		ps.monMu.Unlock()
		unlock()
		return model.MonitorInfo{}, fmt.Errorf("sandbox: pod has %d active monitors (max %d)", len(ps.monitors), maxActiveMonitorsPerPod)
	}
	ps.monMu.Unlock()

	containerID, err := m.ensureLocked(lctx, ps, req.Pod)
	if err != nil {
		unlock()
		return model.MonitorInfo{}, err
	}

	monID := fmt.Sprintf("m%d", m.monSeq.Add(1))
	pidFile := "/tmp/ratchet-monitors/" + monID + ".pid"

	env := []string{sshAgentEnv}
	env = append(env, commandEnv(req.Pod, req.BotEnv)...)
	env = append(env,
		"RATCHET_CMD="+req.Command,
		"RATCHET_MON_PID="+pidFile,
	)

	wrapper := monitorWrapper(sshAgentScript)

	execID, err := m.docker.CreateExec(lctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		User:         sandboxUserSpec,
		WorkingDir:   cwd,
		Env:          env,
		Cmd:          []string{"bash", "-c", wrapper},
	})
	if err != nil {
		unlock()
		return model.MonitorInfo{}, fmt.Errorf("sandbox: create monitor exec: %w", err)
	}

	monCtx, cancel := context.WithCancel(context.Background())
	if !req.Persistent {
		monCtx, cancel = context.WithTimeout(monCtx, time.Duration(timeout)*time.Second)
	}

	mon := &podMonitor{
		ID:             monID,
		PodID:          req.Pod.ID,
		PodSlug:        req.Pod.Slug,
		BotID:          req.BotID,
		Description:    req.Description,
		Command:        req.Command,
		Cwd:            cwd,
		Persistent:     req.Persistent,
		TimeoutSeconds: timeout,
		StartedAt:      time.Now(),
		containerID:    containerID,
		pidFile:        pidFile,
		cancel:         cancel,

		batchWindow:     monitorBatchWindow,
		maxEventsPerMin: maxMonitorEventsPerMin,
	}

	ps.monMu.Lock()
	ps.monitors[monID] = mon
	ps.monMu.Unlock()

	// Spawn the streaming goroutine before releasing ps.mu so a StopMonitor or
	// AbortPodMonitors racing this unlock always finds a fully registered monitor.
	go m.runMonitorStream(monCtx, mon, execID, ps)

	unlock()

	return mon.info(), nil
}

// monitorWrapper builds the in-container wrapper that runs the user command in
// its own process group and forwards TERM/INT/HUP to that group. Only the
// user's command stdout reaches the exec stream; ssh-agent setup output is
// already redirected by sshAgentScript, and mkdir/chmod print nothing.
func monitorWrapper(agentScript string) string {
	return agentScript + ` >/dev/null 2>&1
mkdir -p /tmp/ratchet-monitors
chmod 700 /tmp/ratchet-monitors
if command -v setsid >/dev/null 2>&1; then
  setsid bash -c 'echo $$ > "$RATCHET_MON_PID"; eval "$RATCHET_CMD"' &
else
  bash -c 'echo $$ > "$RATCHET_MON_PID"; eval "$RATCHET_CMD"' &
fi
mpid=$!
trap 'kill -TERM -$mpid $mpid 2>/dev/null; kill -KILL -$mpid $mpid 2>/dev/null' TERM INT HUP
wait "$mpid"
ec=$?
rm -f "$RATCHET_MON_PID"
exit "$ec"`
}

// StopMonitor marks a monitor stopped, cancels its context, removes it from the
// active map, and best-effort kills its in-container process group. It returns
// (false, nil) when the monitor is not active.
func (m *SandboxManager) StopMonitor(ctx context.Context, pod model.Pod, monitorID string) (bool, error) {
	ps := m.getPodState(podKey(pod))
	ps.monMu.Lock()
	if ps.monitors == nil {
		ps.monitors = map[string]*podMonitor{}
	}
	mon, ok := ps.monitors[monitorID]
	if ok {
		delete(ps.monitors, monitorID)
	}
	ps.monMu.Unlock()
	if !ok {
		return false, nil
	}
	mon.stopped.Store(true)
	mon.cancel()

	kctx, cancel := context.WithTimeout(context.Background(), monitorKillTimeout)
	defer cancel()
	m.killMonitorProcessGroup(kctx, mon.containerID, mon.pidFile)
	return true, nil
}

// ListMonitors returns the active monitors for pod, filtered to botID when it
// is non-empty (all monitors in the pod when empty). It never boots a sleeping
// Pod.
func (m *SandboxManager) ListMonitors(ctx context.Context, pod model.Pod, botID string) ([]model.MonitorInfo, error) {
	ps := m.getPodState(podKey(pod))
	ps.monMu.Lock()
	infos := make([]model.MonitorInfo, 0, len(ps.monitors))
	for _, mon := range ps.monitors {
		if botID != "" && mon.BotID != botID {
			continue
		}
		infos = append(infos, mon.info())
	}
	ps.monMu.Unlock()
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].StartedAt.Equal(infos[j].StartedAt) {
			return infos[i].MonitorID < infos[j].MonitorID
		}
		return infos[i].StartedAt.Before(infos[j].StartedAt)
	})
	return infos, nil
}

// AbortPodMonitors marks matching monitors aborted, cancels their contexts, and
// removes them from the active map. With botID == "" it matches every monitor in
// the Pod (used by reset/recreate/remove/detach, where the container itself is
// torn down); with a specific botID it also best-effort kills the in-container
// process group since the container stays running.
func (m *SandboxManager) AbortPodMonitors(pod model.Pod, botID string) {
	ps := m.getPodState(podKey(pod))
	ps.monMu.Lock()
	if ps.monitors == nil {
		ps.monitors = map[string]*podMonitor{}
	}
	var matches []*podMonitor
	for id, mon := range ps.monitors {
		if botID != "" && mon.BotID != botID {
			continue
		}
		// Silence every match before the first kill below: each kill can take
		// up to monitorKillTimeout, and the others would go on delivering.
		mon.aborted.Store(true)
		mon.cancel()
		matches = append(matches, mon)
		delete(ps.monitors, id)
	}
	ps.monMu.Unlock()

	if botID == "" {
		return
	}
	for _, mon := range matches {
		kctx, cancel := context.WithTimeout(context.Background(), monitorKillTimeout)
		m.killMonitorProcessGroup(kctx, mon.containerID, mon.pidFile)
		cancel()
	}
}

// killMonitorProcessGroup terminates the monitor's process group inside its
// container (best effort). The pid file holds the leader PID; the group is the
// negative of that PID. It runs as the sandbox user through cleanUserExec so no
// bot-planted PATH is involved.
func (m *SandboxManager) killMonitorProcessGroup(ctx context.Context, containerID, pidFile string) {
	if containerID == "" {
		return
	}
	script := `pid=$(cat "$RATCHET_MON_PID" 2>/dev/null); case "$pid" in ''|*[!0-9]*) exit 0;; esac; [ "$pid" -gt 1 ] || exit 0; kill -TERM -$pid $pid 2>/dev/null; kill -KILL -$pid $pid 2>/dev/null; rm -f "$RATCHET_MON_PID"`
	cfg := cleanUserExec(ExecConfig{AttachStdout: true, AttachStderr: true}, []string{"RATCHET_MON_PID=" + pidFile}, "/bin/sh", "-c", script)
	_, _, _, _ = m.execInContainer(ctx, containerID, cfg, false)
}

// runMonitorStream starts the attached exec stream and coordinates the stdout
// batcher and final exit notice. It runs as the monitor's background goroutine.
func (m *SandboxManager) runMonitorStream(monCtx context.Context, mon *podMonitor, execID string, ps *podState) {
	defer func() {
		ps.monMu.Lock()
		delete(ps.monitors, mon.ID)
		ps.monMu.Unlock()
	}()

	stdoutReader, stdoutWriter := io.Pipe()
	stderrTail := &tailBuffer{max: monitorStderrTailMax}

	type streamResult struct {
		code int
		err  error
	}
	resultCh := make(chan streamResult, 1)
	go func() {
		code, err := m.docker.StartExecStream(monCtx, execID, nil, stdoutWriter, stderrTail)
		_ = stdoutWriter.Close()
		resultCh <- streamResult{code: code, err: err}
	}()

	kill := func() {
		kctx, cancel := context.WithTimeout(context.Background(), monitorKillTimeout)
		defer cancel()
		m.killMonitorProcessGroup(kctx, mon.containerID, mon.pidFile)
	}

	remaining, rateStopped := m.runMonitorBatcher(monCtx, mon, stdoutReader, kill)
	// Unblock any in-flight stdoutWriter.Write in StartExecStream when the
	// batcher exits early on timeout, cancel, or flood rate-stop.
	_ = stdoutReader.Close()

	res := <-resultCh

	if mon.aborted.Load() || mon.stopped.Load() {
		return
	}
	if rateStopped || mon.rateStopped.Load() {
		// The batcher already emitted the rate-stopped notice and killed the group.
		return
	}

	timedOut := monCtx.Err() == context.DeadlineExceeded
	code, err := res.code, res.err

	// The exec finished (or errored). A clean EOF means the command itself
	// finished, so always emit one final exit notice — even for a persistent
	// monitor that exited cleanly with code 0, so the bot learns its watch
	// command terminated rather than silently dying.
	n := model.MonitorNotice{
		MonitorID:   mon.ID,
		PodID:       mon.PodID,
		PodSlug:     mon.PodSlug,
		BotID:       mon.BotID,
		Description: mon.Description,
		Command:     mon.Command,
		Output:      string(remaining),
		Exited:      true,
		TimedOut:    timedOut,
		ExitCode:    code,
	}
	if code != 0 || err != nil {
		n.StderrTail = stderrTail.String()
	}
	m.fireMonitorNotice(mon, n)

	if timedOut {
		kill()
	}
}

// runMonitorBatcher reads demultiplexed stdout and emits non-exit MonitorNotice
// batches, coalescing within mon.batchWindow or at maxMonitorBatchBytes, and
// enforcing the flood guard. It returns the remaining buffered (unflushed)
// stdout for the final exit notice, plus whether it rate-stopped the monitor.
func (m *SandboxManager) runMonitorBatcher(monCtx context.Context, mon *podMonitor, reader *io.PipeReader, onFlood func()) (remaining []byte, rateStopped bool) {
	var buf []byte
	var emitTimes []time.Time
	var timer *time.Timer
	var timerC <-chan time.Time

	resetTimer := func() {
		if timer == nil {
			timer = time.NewTimer(mon.batchWindow)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(mon.batchWindow)
		}
		timerC = timer.C
	}
	ensureTimer := func() {
		if timerC != nil {
			return
		}
		resetTimer()
	}
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerC = nil
	}

	emitBatch := func(out []byte) bool {
		if len(out) == 0 {
			return true
		}
		now := time.Now()
		cut := now.Add(-monitorEventWindow)
		k := 0
		for k < len(emitTimes) && emitTimes[k].Before(cut) {
			k++
		}
		if k > 0 {
			copy(emitTimes, emitTimes[k:])
			emitTimes = emitTimes[:len(emitTimes)-k]
		}
		if len(emitTimes) >= mon.maxEventsPerMin {
			return false
		}
		emitTimes = append(emitTimes, now)
		mon.eventsSent.Add(1)
		m.fireMonitorNotice(mon, model.MonitorNotice{
			MonitorID:   mon.ID,
			PodID:       mon.PodID,
			PodSlug:     mon.PodSlug,
			BotID:       mon.BotID,
			Description: mon.Description,
			Command:     mon.Command,
			Output:      string(out),
		})
		return true
	}

	rateStop := func() ([]byte, bool) {
		stopTimer()
		mon.rateStopped.Store(true)
		mon.cancel()
		onFlood()
		m.fireMonitorNotice(mon, model.MonitorNotice{
			MonitorID:   mon.ID,
			PodID:       mon.PodID,
			PodSlug:     mon.PodSlug,
			BotID:       mon.BotID,
			Description: mon.Description,
			Command:     mon.Command,
			Output:      string(buf),
			Exited:      true,
			RateStopped: true,
		})
		return nil, true
	}

	chunks := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		tmp := make([]byte, 32*1024)
		for {
			n, err := reader.Read(tmp)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, tmp[:n])
				select {
				case chunks <- cp:
				case <-monCtx.Done():
					return
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	for {
		select {
		case c := <-chunks:
			buf = append(buf, c...)
			if len(buf) >= maxMonitorBatchBytes {
				emit, remain := splitBatch(buf, true)
				if !emitBatch(emit) {
					return rateStop()
				}
				buf = remain
				if len(buf) > 0 {
					resetTimer()
				} else {
					stopTimer()
				}
			} else if len(buf) > 0 {
				ensureTimer()
			}
		case <-timerC:
			emit, remain := splitBatch(buf, false)
			if !emitBatch(emit) {
				return rateStop()
			}
			buf = remain
			stopTimer()
		case <-readErr:
			stopTimer()
			return buf, false
		case <-monCtx.Done():
			stopTimer()
			return buf, false
		}
	}
}

// splitBatch splits b into the part to emit and the trailing partial line to
// keep. When keepPartial is false the whole b is emitted. When keepPartial is
// true and b ends without a newline (no complete line boundary), the whole b is
// emitted anyway so a single oversized line still makes progress.
func splitBatch(b []byte, keepPartial bool) (emit, remain []byte) {
	if len(b) == 0 {
		return nil, nil
	}
	if !keepPartial {
		return b, nil
	}
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		return b[:i+1], b[i+1:]
	}
	return b, nil
}
