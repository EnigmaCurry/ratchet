# syntax=docker/dockerfile:1

# Ratchet sandbox base image: the shared, stateless read-only toolchain that
# every Pod container runs. Customizable per Pod via image tag or
# /workspace/etc/bootstrap.sh.

# cryptmount: the static helper that mounts an encrypted Pod's gocryptfs
# workspace from outside the Pod container (backlog #103). The source is a
# verbatim copy of internal/sandbox/cryptmount/main.go (a test keeps them
# equal), so this Dockerfile still builds on its own. Standard library only.
FROM golang:1.26-trixie AS cryptmount
COPY <<'EOF' /src/cryptmount/main.go
// Command cryptmount mounts an encrypted Pod's gocryptfs workspace from
// outside the Pod container (backlog #103).
//
// It runs as root in the Pod's helper container (ratchet-crypt-<pod>), which
// joins only the Pod container's PID namespace. "mount" opens /dev/fuse in
// the helper, mounts it at the target inside the Pod's mount namespace (one
// locked OS thread unshares CLONE_FS and setns()es into /proc/PID/ns/mnt: no
// program from the Pod's image ever runs), then starts gocryptfs in the
// helper, serving that FUSE fd as /dev/fd/3. gocryptfs runs with real uid
// RUID and effective uid UID (non-dumpable, so the bot cannot read its
// memory) and no capabilities. The plaintext mount exists only in the Pod's
// mount namespace; the ciphertext volume is mounted in the helper only.
//
// Subcommands:
//
//	supervise  the helper's main process: waits for "mount" to record the
//	           gocryptfs pid and exits once gocryptfs exits, so a running
//	           helper means a serving gocryptfs.
//	mount      read the hex key on stdin, init the volume on first use, check
//	           the key, mount and serve. A failure after the mount detaches
//	           it, so the Pod never sees a hanging or dead mount.
//	check      verify the top mount at the target is gocryptfs and answers.
//	umount     stop gocryptfs and detach the mount at once (explicit Lock).
//
// This file is the canonical source; sandbox.Dockerfile carries a verbatim
// copy in a heredoc (checked by a test) and builds it with the standard
// library only.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	oPath          = 0x200000   // O_PATH
	umountNoFollow = 0x8        // UMOUNT_NOFOLLOW
	fuseSuperMagic = 0x65735546 // FUSE_SUPER_MAGIC
	fsType         = "fuse.gocryptfs"
	runDir         = "/run/cryptmount"
	pidFile        = runDir + "/pid"
	logFile        = runDir + "/gocryptfs.log"
	setprivPath    = "/usr/bin/setpriv"
	gocryptfsPath  = "/usr/bin/gocryptfs"
	xrayPath       = "/usr/bin/gocryptfs-xray"
	safePath       = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	maxKeyBytes    = 4096
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "supervise":
		err = runSupervise(os.Args[2:])
	case "mount":
		err = runMount(os.Args[2:], os.Stdin)
	case "check":
		err = runCheck(os.Args[2:])
	case "umount":
		err = runUmount(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cryptmount %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: cryptmount supervise|mount|check|umount [flags]")
	os.Exit(2)
}

// options are the flags every subcommand shares.
type options struct {
	pid     int
	target  string
	cipher  string
	uid     int
	ruid    int
	timeout time.Duration
}

func parseOptions(name string, args []string) (options, error) {
	var o options
	fl := flag.NewFlagSet("cryptmount "+name, flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.IntVar(&o.pid, "pid", 1, "pid whose mount namespace holds the target")
	fl.StringVar(&o.target, "target", "/workspace", "mountpoint in that namespace")
	fl.StringVar(&o.cipher, "cipher", "/cipher", "ciphertext directory (in the helper)")
	fl.IntVar(&o.uid, "uid", 1000, "uid (and gid) owning the files and running gocryptfs")
	fl.IntVar(&o.ruid, "ruid", 1001, "real uid (and gid) gocryptfs runs with (makes it non-dumpable)")
	fl.DurationVar(&o.timeout, "timeout", 0, "how long to wait (0: the subcommand's default)")
	if err := fl.Parse(args); err != nil {
		return o, err
	}
	if fl.NArg() != 0 {
		return o, fmt.Errorf("unexpected argument %q", fl.Arg(0))
	}
	if o.pid <= 0 {
		return o, errors.New("-pid must be positive")
	}
	if !filepath.IsAbs(o.target) || filepath.Clean(o.target) != o.target || o.target == "/" {
		return o, fmt.Errorf("-target %q must be a clean absolute path other than /", o.target)
	}
	if !filepath.IsAbs(o.cipher) || filepath.Clean(o.cipher) != o.cipher || o.cipher == "/" {
		return o, fmt.Errorf("-cipher %q must be a clean absolute path other than /", o.cipher)
	}
	if o.uid <= 0 || o.ruid <= 0 || o.uid == o.ruid {
		return o, errors.New("-uid and -ruid must be distinct non-root ids")
	}
	if o.timeout < 0 {
		return o, errors.New("-timeout must not be negative")
	}
	return o, nil
}

// parseKey reads the hex volume key (one line) from r. It returns the key
// bytes with a trailing newline, as gocryptfs reads a password from stdin.
func parseKey(r io.Reader) ([]byte, error) {
	buf := make([]byte, maxKeyBytes+1)
	n, err := io.ReadFull(r, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read key: %w", err)
	}
	if n > maxKeyBytes {
		zero(buf)
		return nil, errors.New("key too long")
	}
	key := bytes.TrimRight(buf[:n], "\r\n")
	if len(key) == 0 {
		zero(buf)
		return nil, errors.New("empty volume encryption key")
	}
	for _, c := range key {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			zero(buf)
			return nil, errors.New("volume encryption key is not hex")
		}
	}
	out := make([]byte, len(key)+1)
	copy(out, key)
	out[len(key)] = '\n'
	zero(buf)
	return out, nil
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// setnsNum returns setns(2)'s syscall number (the syscall package has none).
func setnsNum() (uintptr, error) {
	switch runtime.GOARCH {
	case "amd64":
		return 308, nil
	case "arm64", "riscv64", "loong64":
		return 268, nil
	case "386":
		return 346, nil
	case "arm":
		return 375, nil
	case "ppc64", "ppc64le":
		return 350, nil
	case "s390x":
		return 339, nil
	}
	return 0, fmt.Errorf("setns: unsupported architecture %s", runtime.GOARCH)
}

// inMountNS runs fn on a locked OS thread that has entered the mount
// namespace of pid (its root and cwd are that namespace's root). The thread
// is never unlocked, so it exits with the goroutine and never runs other Go
// code in that namespace.
func inMountNS(pid int, fn func() error) error {
	nr, err := setnsNum()
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := syscall.Unshare(syscall.CLONE_FS); err != nil {
			errc <- fmt.Errorf("unshare(CLONE_FS): %w", err)
			return
		}
		ns, err := os.Open("/proc/" + strconv.Itoa(pid) + "/ns/mnt")
		if err != nil {
			errc <- fmt.Errorf("open mount namespace: %w", err)
			return
		}
		_, _, errno := syscall.RawSyscall(nr, ns.Fd(), syscall.CLONE_NEWNS, 0)
		ns.Close()
		if errno != 0 {
			errc <- fmt.Errorf("setns: %w", errno)
			return
		}
		errc <- fn()
	}()
	return <-errc
}

// topMountType returns the filesystem type of the topmost mount at target in
// a mountinfo listing, or "" when nothing is mounted there.
func topMountType(mountinfo io.Reader, target string) string {
	typ := ""
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		f := strings.Fields(pre)
		p := strings.Fields(post)
		if len(f) < 5 || len(p) < 1 {
			continue
		}
		if unescapeMountinfo(f[4]) == target {
			typ = p[0]
		}
	}
	return typ
}

// unescapeMountinfo undoes mountinfo's octal escapes (\040 for a space ...).
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// currentTopType reads the calling thread's mountinfo (call it in the
// namespace) and returns the type of the top mount at target.
func currentTopType(target string) (string, error) {
	f, err := os.Open("/proc/thread-self/mountinfo")
	if err != nil {
		return "", err
	}
	defer f.Close()
	return topMountType(f, target), nil
}

// statfsWithin statfs()es path on the calling thread's namespace, giving up
// after d (a FUSE mount whose server never answers blocks its callers). The
// blocked call is left behind on its own locked thread; the process exits
// soon after a timeout.
func statfsWithin(pid int, path string, d time.Duration) error {
	done := make(chan error, 1)
	go func() {
		done <- inMountNS(pid, func() error {
			var st syscall.Statfs_t
			if err := syscall.Statfs(path, &st); err != nil {
				return err
			}
			if uint32(st.Type) != fuseSuperMagic {
				return fmt.Errorf("%s is not a FUSE mount (type %#x)", path, st.Type)
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		return fmt.Errorf("%s did not answer within %s", path, d)
	}
}

// detach lazily unmounts every gocryptfs mount stacked at target in pid's
// mount namespace.
func detach(pid int, target string) error {
	return inMountNS(pid, func() error {
		for i := 0; i < 8; i++ {
			typ, err := currentTopType(target)
			if err != nil {
				return err
			}
			if typ != fsType {
				return nil
			}
			if err := syscall.Unmount(target, syscall.MNT_DETACH|umountNoFollow); err != nil {
				return fmt.Errorf("umount %s: %w", target, err)
			}
		}
		return fmt.Errorf("umount %s: still mounted", target)
	})
}

// gocryptfsCmd returns gocryptfs run with real uid/gid ruid and effective
// uid/gid uid, no supplementary groups and no capabilities. gocryptfs must
// not see getuid()==0: as root it switches to each caller's credentials per
// operation, and creates then fail at random with EPERM.
func gocryptfsCmd(o options, args ...string) *exec.Cmd {
	return asUser(o, gocryptfsPath, args...)
}

// asUser returns bin run as gocryptfsCmd runs gocryptfs.
func asUser(o options, bin string, args ...string) *exec.Cmd {
	argv := []string{
		"--ruid=" + strconv.Itoa(o.ruid), "--euid=" + strconv.Itoa(o.uid),
		"--rgid=" + strconv.Itoa(o.ruid), "--egid=" + strconv.Itoa(o.uid),
		"--clear-groups", "--inh-caps=-all", "--", bin,
	}
	cmd := exec.Command(setprivPath, append(argv, args...)...)
	cmd.Env = []string{"PATH=" + safePath, "LANG=C"}
	cmd.Dir = "/"
	return cmd
}

// prepareCipher gives the ciphertext directory to uid:uid, mode 0700. A
// volume made by an older root-run gocryptfs is re-owned once (only inodes
// owned by 0:0, never following symlinks).
func prepareCipher(o options) error {
	st, err := os.Lstat(o.cipher)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", o.cipher)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("stat: no owner")
	}
	if int(sys.Uid) != o.uid || int(sys.Gid) != o.uid {
		err := filepath.WalkDir(o.cipher, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if s, ok := info.Sys().(*syscall.Stat_t); ok && s.Uid == 0 && s.Gid == 0 {
				return os.Lchown(p, o.uid, o.uid)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("re-own %s: %w", o.cipher, err)
		}
		if err := os.Lchown(o.cipher, o.uid, o.uid); err != nil {
			return err
		}
	}
	return os.Chmod(o.cipher, 0o700)
}

// runAsUser runs a short gocryptfs (or gocryptfs-xray) command with key on
// stdin; its stdout goes nowhere.
func runAsUser(o options, key []byte, bin string, args ...string) error {
	cmd := asUser(o, bin, args...)
	cmd.Stdin = bytes.NewReader(key)
	var out bytes.Buffer
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", filepath.Base(bin), args[0], err, strings.TrimSpace(out.String()))
	}
	return nil
}

func runMount(args []string, stdin io.Reader) error {
	o, err := parseOptions("mount", args)
	if err != nil {
		return err
	}
	if o.timeout == 0 {
		o.timeout = 60 * time.Second
	}
	key, err := parseKey(stdin)
	if err != nil {
		return err
	}
	defer zero(key)
	if _, err := os.Stat(pidFile); err == nil {
		return errors.New("already mounted")
	}
	for _, p := range []string{setprivPath, gocryptfsPath, xrayPath} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("%s is missing from the operator sandbox image (rebuild it): %w", p, err)
		}
	}
	if err := prepareCipher(o); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(o.cipher, "gocryptfs.conf")); errors.Is(err, fs.ErrNotExist) {
		if err := runAsUser(o, key, gocryptfsPath, "-init", "-q", "-scryptn", "10", o.cipher); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// Check the key before anything is mounted: a mount whose server dies
	// (or never reads the fd) leaves readers in the Pod failing or hanging.
	// The master key gocryptfs-xray dumps goes nowhere.
	if err := runAsUser(o, key, xrayPath, "-dumpmasterkey", filepath.Join(o.cipher, "gocryptfs.conf")); err != nil {
		return fmt.Errorf("volume key check: %w", err)
	}

	fuse, err := os.OpenFile("/dev/fuse", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/fuse: %w", err)
	}
	defer fuse.Close()
	data := fmt.Sprintf("fd=%d,rootmode=40000,user_id=%d,group_id=%d,allow_other,default_permissions,max_read=1048576",
		fuse.Fd(), o.uid, o.uid)
	err = inMountNS(o.pid, func() error {
		if typ, err := currentTopType(o.target); err != nil {
			return err
		} else if typ == fsType {
			return fmt.Errorf("%s is already a gocryptfs mount", o.target)
		}
		// O_NOFOLLOW|O_DIRECTORY refuses a planted symlink; mount on the fd.
		fd, err := syscall.Open(o.target, oPath|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", o.target, err)
		}
		defer syscall.Close(fd)
		return syscall.Mount("gocryptfs", "/proc/thread-self/fd/"+strconv.Itoa(fd), fsType,
			syscall.MS_NOSUID|syscall.MS_NODEV, data)
	})
	if err != nil {
		return fmt.Errorf("mount %s: %w", o.target, err)
	}
	fail := func(cause error) error {
		if derr := detach(o.pid, o.target); derr != nil {
			return fmt.Errorf("%v (and detaching the mount failed: %v)", cause, derr)
		}
		return cause
	}

	logf, err := os.OpenFile(logFile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fail(fmt.Errorf("open %s: %w", logFile, err))
	}
	defer logf.Close()
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fail(err)
	}
	defer devnull.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	cmd := gocryptfsCmd(o, "-fg", "-q", "-allow_other", "-noprealloc", o.cipher, "/dev/fd/3")
	cmd.Stdin = pr
	cmd.Stdout = devnull
	cmd.Stderr = logf
	cmd.ExtraFiles = []*os.File{fuse}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return fail(fmt.Errorf("start gocryptfs: %w", err))
	}
	pr.Close()
	// Only gocryptfs holds the FUSE fd now: if it exits, the mount answers
	// ENOTCONN instead of blocking.
	fuse.Close()
	_, werr := pw.Write(key)
	pw.Close()

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ready := make(chan error, 1)
	go func() { ready <- statfsWithin(o.pid, o.target, o.timeout) }()
	logTail := func() string {
		b, _ := os.ReadFile(logFile)
		return strings.TrimSpace(string(b))
	}
	kill := func() {
		_ = cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	}
	if werr != nil {
		kill()
		return fail(fmt.Errorf("pass key to gocryptfs: %w", werr))
	}
	select {
	case err := <-exited:
		return fail(fmt.Errorf("gocryptfs exited before serving (%v): %s", err, logTail()))
	case err := <-ready:
		if err != nil {
			kill()
			return fail(fmt.Errorf("mount did not come up: %v: %s", err, logTail()))
		}
	}
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		kill()
		return fail(err)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		kill()
		return fail(err)
	}
	// gocryptfs keeps running (reparented to the Pod's init); supervise
	// follows it from here.
	fmt.Printf("mounted %s (gocryptfs pid %d)\n", o.target, cmd.Process.Pid)
	return nil
}

// procStart returns pid's start time and state from /proc/PID/stat.
func procStart(pid int) (start uint64, state byte, err error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, err
	}
	return parseStat(string(b))
}

// parseStat extracts the state (field 3) and start time (field 22) from a
// /proc/PID/stat line (the command name, field 2, may hold spaces).
func parseStat(s string) (uint64, byte, error) {
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, 0, errors.New("malformed stat")
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 || len(f[0]) != 1 {
		return 0, 0, errors.New("malformed stat")
	}
	start, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return start, f[0][0], nil
}

func readPid() (int, error) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("bad pid file %q", strings.TrimSpace(string(b)))
	}
	return pid, nil
}

func alive(pid int, start uint64) bool {
	s, state, err := procStart(pid)
	return err == nil && s == start && state != 'Z' && state != 'X'
}

func runSupervise(args []string) error {
	o, err := parseOptions("supervise", args)
	if err != nil {
		return err
	}
	if o.timeout == 0 {
		o.timeout = 3 * time.Minute
	}
	deadline := time.Now().Add(o.timeout)
	var pid int
	for {
		if pid, err = readPid(); err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no gocryptfs was started within %s", o.timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
	start, _, err := procStart(pid)
	if err != nil {
		return fmt.Errorf("gocryptfs (pid %d) is gone: %w", pid, err)
	}
	for alive(pid, start) {
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("gocryptfs (pid %d) exited: %s", pid, lastLine(logFile))
}

func lastLine(path string) string {
	b, _ := os.ReadFile(path)
	s := strings.TrimSpace(string(b))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

func runCheck(args []string) error {
	o, err := parseOptions("check", args)
	if err != nil {
		return err
	}
	if o.timeout == 0 {
		o.timeout = 5 * time.Second
	}
	pid, err := readPid()
	if err != nil {
		return fmt.Errorf("not mounted: %w", err)
	}
	start, _, err := procStart(pid)
	if err != nil || !alive(pid, start) {
		return fmt.Errorf("gocryptfs (pid %d) is not running", pid)
	}
	var typ string
	if err := inMountNS(o.pid, func() error {
		var err error
		typ, err = currentTopType(o.target)
		return err
	}); err != nil {
		return err
	}
	if typ != fsType {
		return fmt.Errorf("the top mount at %s is %q, not %s", o.target, typ, fsType)
	}
	return statfsWithin(o.pid, o.target, o.timeout)
}

func runUmount(args []string) error {
	o, err := parseOptions("umount", args)
	if err != nil {
		return err
	}
	// Stop gocryptfs first: its FUSE connection then aborts and every access
	// fails at once, even from processes whose cwd or open files are inside
	// the mount (which a lazy unmount alone would leave reading).
	if pid, err := readPid(); err == nil {
		if start, _, err := procStart(pid); err == nil && alive(pid, start) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	return detach(o.pid, o.target)
}
EOF
RUN cd /src/cryptmount && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/cryptmount main.go

# Debian 13 (Trixie) slim base.
FROM debian:trixie-slim

# Keep apt quiet and avoid interactive prompts (e.g. tzdata).
ENV DEBIAN_FRONTEND=noninteractive

# Base toolchain + Docker CLI (client-only: no local dockerd).
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        gnupg \
        && install -m 0755 -d /etc/apt/keyrings \
        && curl -fsSL https://download.docker.com/linux/debian/gpg \
            -o /etc/apt/keyrings/docker.asc \
        && chmod a+r /etc/apt/keyrings/docker.asc \
        && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $(. /etc/os-release && echo $VERSION_CODENAME) stable" \
            > /etc/apt/sources.list.d/docker.list \
        && apt-get update && apt-get install -y --no-install-recommends \
        tini \
        bash \
        fuse3 \
        gocryptfs \
        tmux \
        procps \
        psmisc \
        lsof \
        inotify-tools \
        less \
        file \
        tree \
        bsdextrautils \
        gawk \
        jq \
        gettext-base \
        7zip \
        unzip \
        zip \
        xz-utils \
        zstd \
        sqlite3 \
        ffmpeg \
        openssl \
        apache2-utils \
        nano \
        vim-tiny \
        ripgrep \
        fd-find \
        openssh-client \
        openssh-server \
        iproute2 \
        ipcalc \
        nftables \
        iputils-ping \
        netcat-openbsd \
        traceroute \
        socat \
        bind9-dnsutils \
        wget \
        rsync \
        git \
        make \
        build-essential \
        python3 \
        python3-venv \
        python3-pip \
        nodejs \
        npm \
        docker-ce-cli \
        docker-buildx-plugin \
        docker-compose-plugin \
        && ln -sf "$(command -v fdfind || echo /usr/bin/fdfind)" /usr/local/bin/fd \
        && rm -rf /var/lib/apt/lists/*

# uv (fast Python package manager) & mise (polyglot persistent tool manager) — static binaries.
COPY --from=ghcr.io/astral-sh/uv:latest /uv /usr/local/bin/uv
COPY --from=docker.io/jdxcode/mise:latest /usr/local/bin/mise /usr/local/bin/mise

# cryptmount runs only in the root helper container of an encrypted Pod, never
# in a Pod container (see internal/sandbox/cryptmount/main.go).
COPY --from=cryptmount /out/cryptmount /usr/local/libexec/ratchet/cryptmount

# GitHub CLI (gh) — official install script.
RUN curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
        | gpg --dearmor -o /usr/share/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update && apt-get install -y --no-install-recommends gh \
    && rm -rf /var/lib/apt/lists/*

# DigitalOcean CLI (doctl) — official static tarball.
RUN ARCH="$(dpkg --print-architecture)" \
    && case "$ARCH" in \
         amd64) DOCTL_ARCH="amd64" ;; \
         arm64) DOCTL_ARCH="arm64" ;; \
         *) echo "unsupported arch: $ARCH"; exit 1 ;; \
       esac \
    && DOCTL_VERSION="1.121.0" \
    && curl -fsSL "https://github.com/digitalocean/doctl/releases/download/v${DOCTL_VERSION}/doctl-${DOCTL_VERSION}-linux-${DOCTL_ARCH}.tar.gz" \
        | tar -xz -C /usr/local/bin doctl \
    && chmod 0755 /usr/local/bin/doctl

# Headless Chromium (via Playwright 1.58.2 on Debian 13 (Trixie)) for Pod-local
# CDP preview and screenshots on both amd64 and arm64. Prefer Playwright's
# dedicated chrome-headless-shell / headless_shell binary (bundled ANGLE +
# SwiftShader WebGL/WebGL2 libs, unthrottled headless compositor, no GCM
# background spam), falling back to full chrome if absent.
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser
RUN mkdir -p /opt/ratchet-browser \
    && PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser npx --yes playwright@1.58.2 install --with-deps chromium \
    && CHROME_PATH="$(find /opt/ratchet-browser -type f \( -name chrome-headless-shell -o -name headless_shell \) -perm -111 | sort | head -n 1)" \
    && if [ -z "$CHROME_PATH" ]; then CHROME_PATH="$(find /opt/ratchet-browser -type f -name chrome -perm -111 | sort | head -n 1)"; fi \
    && test -n "$CHROME_PATH" \
    && ln -sf "$CHROME_PATH" /usr/local/bin/ratchet-chromium \
    && chmod -R a+rX /opt/ratchet-browser \
    && rm -rf /root/.npm /root/.cache /tmp/* /var/lib/apt/lists/*

# Dedicated unprivileged sandbox account (`ratchet`, UID/GID 1000:1000, no sudo)
# + allow_other for gocryptfs FUSE mounts on Debian 13 (Trixie). Remove any
# sudoers drop-ins so bots cannot escalate.
RUN rm -rf /etc/sudoers /etc/sudoers.d \
    && groupadd -g 1000 ratchet \
    && useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet \
    && mkdir -p /workspace \
    && chown 1000:1000 /workspace \
    && (grep -qxF 'user_allow_other' /etc/fuse.conf 2>/dev/null || echo 'user_allow_other' >> /etc/fuse.conf)

ENV USER=ratchet \
    LOGNAME=ratchet \
    HOME=/workspace/home \
    MISE_DATA_DIR=/workspace/home/.local/share/mise \
    MISE_CONFIG_DIR=/workspace/home/.config/mise \
    MISE_CACHE_DIR=/workspace/home/.cache/mise \
    MISE_TRUSTED_CONFIG_PATHS=/workspace \
    MISE_YES=1 \
    NPM_CONFIG_PREFIX=/workspace/home/.local \
    GOPATH=/workspace/home/go \
    CARGO_HOME=/workspace/home/.cargo \
    DRT_ENV_DIR=/workspace/home/.local/share/d.rymcg.tech/env \
    PATH=/workspace/home/.local/share/mise/shims:/workspace/home/.local/bin:/workspace/home/go/bin:/workspace/home/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
WORKDIR /workspace
USER 1000:1000

# tini is PID 1 (zombie reaping); `sleep infinity` is the anchor that keeps the
# stateless container alive between tool calls.
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["sleep", "infinity"]
