package sandbox

import (
	"context"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// SSHSession is a live, demultiplexed non-TTY docker exec bridge to an
// in-Pod `sshd -i`. Stdout() exposes the demultiplexed stdout stream (Docker
// stream type 1), stderr (stream type 2) is logged separately and never mixed
// into stdout, and Stdin() writes raw unframed bytes to sshd's stdin. Close()
// tears the connection down; Wait() blocks until the exec's process exits.
type SSHSession struct {
	stream *execStream
}

// Stdin returns the raw unframed stdin writer for the SSH session.
func (s *SSHSession) Stdin() io.WriteCloser { return s.stream.Stdin() }

// Stdout returns the demultiplexed stdout reader for the SSH session.
func (s *SSHSession) Stdout() io.ReadCloser { return s.stream.Stdout() }

// Close closes the underlying docker exec connection.
func (s *SSHSession) Close() error { return s.stream.Close() }

// Wait blocks until the SSH session's exec finishes, returning any transport
// error (nil for a clean shutdown).
func (s *SSHSession) Wait() error {
	_, err := s.stream.Wait()
	return err
}

// EnsurePodRunning returns the running container ID for pod, returning
// model.ErrPodLocked for locked encrypted Pods and booting sleeping/reaped Pods.
// It never extends an encrypted Pod's FIDO auto-lockout window.
func (m *SandboxManager) EnsurePodRunning(ctx context.Context, pod model.Pod) (string, error) {
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return "", model.ErrPodLocked
		}
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	return m.ensureLocked(ctx, ps, pod)
}

// sshdScript is the zero-root, daemonless in-Pod OpenSSH bootstrap executed via
// docker exec (Tty: false, User 1000:1000). It verifies /usr/sbin/sshd,
// atomically provisions a persistent Ed25519 host key, atomically writes the
// user's authorized keys into /tmp, and execs `sshd -i` over stdin/stdout.
// All pre-exec bootstrap commands run with stdin and stdout redirected to
// /dev/null so nothing can ever consume client SSH banner bytes or emit stray
// bytes onto sshd's stdout stream.
const sshdScript = `{
  if [ ! -x /usr/sbin/sshd ]; then
    echo "sshd is not installed in this sandbox image (rebuild ratchet-sandbox:latest with openssh-server)" >&2
    exit 127
  fi
  mkdir -p /workspace/home/.ssh
  chmod 700 /workspace/home/.ssh
  key=/workspace/home/.ssh/ratchet_host_ed25519_key
  if [ ! -f "$key" ]; then
    tmp=$(mktemp /workspace/home/.ssh/.ratchet_host_ed25519_key.XXXXXX)
    rm -f "$tmp"
    if ssh-keygen -q -t ed25519 -N '' -f "$tmp"; then
      mv -n "$tmp" "$key" 2>/dev/null || true
    fi
    rm -f "$tmp" "$tmp.pub"
  fi
  umask 077
  tmp=$(mktemp /tmp/ratchet-ssh-authkeys.XXXXXX)
  rm -f "$tmp"
  printf '%s\n' "$RATCHET_SSH_AUTHORIZED_KEYS" > "$tmp"
  chmod 600 "$tmp"
  mv -f "$tmp" /tmp/ratchet-ssh-authkeys
} </dev/null >/dev/null
exec /usr/sbin/sshd -i -e -f /dev/null -h /workspace/home/.ssh/ratchet_host_ed25519_key -o "AuthorizedKeysFile=/tmp/ratchet-ssh-authkeys /workspace/home/.ssh/authorized_keys" -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o PubkeyAuthentication=yes -o UsePAM=no -o StrictModes=no -o PidFile=none -o PrintMotd=no -o PrintLastLog=no -o AllowAgentForwarding=no -o AllowTcpForwarding=local -o X11Forwarding=no -o "Subsystem=sftp internal-sftp"
`

// podTZ is the TZ of the Pod's Env, else of its container (the image's ENV), or
// "". sshd builds a session's environment afresh and hands on only this variable
// of its own; TERM comes from the client, and LANG and LC_* from nowhere.
func (m *SandboxManager) podTZ(ctx context.Context, pod model.Pod, containerID string) string {
	env := podEnv(pod)
	if insp, err := m.docker.InspectContainer(ctx, containerID); err == nil {
		env = append(slices.Clone(insp.Config.Env), env...)
	}
	tz := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TZ="); ok {
			tz = v
		}
	}
	return tz
}

// ServePodSSH boots the Pod (via EnsurePodRunning) and runs an unprivileged
// inetd-mode sshd over a non-TTY docker exec, returning a live session bridging
// the caller to sshd's stdin/stdout. sshd's stderr is logged and never mixed
// into the returned stdout stream.
func (m *SandboxManager) ServePodSSH(ctx context.Context, pod model.Pod, authorizedKeys []string) (*SSHSession, error) {
	containerID, err := m.EnsurePodRunning(ctx, pod)
	if err != nil {
		return nil, err
	}

	env := []string{"RATCHET_SSH_AUTHORIZED_KEYS=" + strings.Join(authorizedKeys, "\n")}
	if tz := m.podTZ(ctx, pod, containerID); tz != "" {
		env = append(env, "TZ="+tz)
	}
	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	}, env, "sh", "-c", sshdScript))
	if err != nil {
		return nil, fmt.Errorf("sandbox: create sshd exec: %w", err)
	}

	stream, err := m.docker.startExecInteractive(ctx, execID, func(b []byte) {
		log.Printf("sandbox: pod %s sshd stderr: %s", pod.Slug, string(b))
	})
	if err != nil {
		return nil, fmt.Errorf("sandbox: start sshd exec: %w", err)
	}
	return &SSHSession{stream: stream}, nil
}
