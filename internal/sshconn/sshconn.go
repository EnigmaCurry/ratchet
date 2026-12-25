// Package sshconn makes a net.Conn of an ssh child process's stdin and stdout.
package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

const (
	// stderrWait bounds, once per connection, how long a failed Read or Write
	// waits for ssh to say why. An ssh that fails has written its reason and is
	// exiting, so the wait normally ends within milliseconds; the bound is for
	// one that lingers. mcpclient allows a stdio server's stderr the same time.
	stderrWait = 500 * time.Millisecond
	// drainWait is what is left of that wait once ssh itself has exited. Its
	// text is in the pipe by then and only has to be copied; stderr stays open
	// after that only if another process (a ControlPersist master) holds it.
	drainWait = 100 * time.Millisecond

	maxStderrKept = 4096 // bytes of stderr held in memory: the last ones
	maxStderrText = 1024 // bytes of it quoted in an error: the last ones, where ssh gives its reason

	// MaxURL is the longest URL of a service, in bytes, that a user may save.
	MaxURL = 2048
	// maxAnswer is the longest error text, in bytes, that PublicError looks for an address in:
	// that takes time for each byte of both. The clients quote 4 KiB of an answer or less.
	maxAnswer = 8192
)

type conn struct {
	label  string // starts error texts: "docker" gives "docker ssh: ..."
	remote addr
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	stderr     syncbuf.Buffer
	stderrDone chan struct{} // closed when stderr has been read to its end

	received   atomic.Bool // stdout has delivered data
	settleOnce sync.Once
	reapOnce   sync.Once
	exited     chan struct{} // see reap
	closeOnce  sync.Once
}

// ParseAddress takes the [user@]host[:port] of an ssh:// URL apart: into the destination for
// ssh, and the port at that host, or defaultPort. It refuses what must not be given to ssh:
// a user or host that starts with "-" would be an option. Callers put "--" before the
// destination as well.
func ParseAddress(hostPort, defaultPort string) (target, port string, err error) {
	at := strings.LastIndex(hostPort, "@")
	user, host := hostPort[:at+1], hostPort[at+1:]
	if inner, rest, ok := strings.Cut(strings.TrimPrefix(host, "["), "]"); ok && strings.HasPrefix(host, "[") {
		if ip, err := netip.ParseAddr(inner); err != nil || !ip.Is6() || rest != "" && rest[0] != ':' {
			return "", "", errors.New("an ssh:// address with brackets must have an IPv6 address in them")
		}
		host, port = inner, strings.TrimPrefix(rest, ":") // ssh takes the address without brackets
	} else {
		host, port, _ = strings.Cut(host, ":")
	}
	switch {
	case host == "" || at == 0:
		return "", "", errors.New("ssh:// address without a host, or with an empty user name")
	case strings.HasPrefix(host, "-") || strings.HasPrefix(user, "-"):
		return "", "", errors.New(`the user and the host of an ssh:// address must not start with "-"`)
	case strings.Contains(user, ":"):
		return "", "", errors.New("an ssh:// address cannot have a password")
	case strings.ContainsFunc(hostPort, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return "", "", errors.New("an ssh:// address must not have spaces or control characters")
	case port == "":
		return user + host, defaultPort, nil
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", "", errors.New("the port of an ssh:// address must be a number from 1 to 65535, and an IPv6 address needs brackets")
	}
	return user + host, strconv.FormatUint(n, 10), nil
}

// TrimURL returns raw without space around it and slashes at its end. One that is only ssh://
// stays that, to be refused as an ssh:// address.
func TrimURL(raw string) string {
	raw = strings.TrimSpace(raw)
	trimmed := strings.TrimRight(raw, "/")
	if scheme := trimmed + "//"; strings.HasSuffix(scheme, "://") && strings.Count(scheme, ":") == 1 && strings.HasPrefix(raw, scheme) {
		return scheme
	}
	return trimmed
}

// sshError is err of a connection with what ssh said, which can name its user and host.
type sshError struct {
	text string
	err  error
}

func (e *sshError) Error() string { return e.text + " (" + e.err.Error() + ")" }
func (e *sshError) Unwrap() error { return e.err }

var errNoDetails = errors.New("the server's connection to this service failed; an administrator finds the reason in the server's log")

// PublicError returns err, of a request to baseURL, as someone may read it who must not know
// more of an ssh:// address of the server's than its host: an error of the tunnel, or of the
// request itself, is only logged, and an answer of the service behind it loses the user and
// the path of the address. If either is too long to look for these, it is only logged too.
func PublicError(baseURL string, err error) error {
	address, ok := strings.CutPrefix(TrimURL(baseURL), "ssh://")
	if err == nil || !ok {
		return err
	}
	var ofSSH *sshError
	var ofRequest *url.Error // has the URL, and all that ssh said
	if errors.As(err, &ofSSH) || errors.As(err, &ofRequest) {
		log.Printf("ratchet [ERROR] a request through an ssh tunnel failed: %v", err)
		return errNoDetails
	}
	answer := err.Error()
	public := errNoDetails
	if len(address) <= MaxURL && len(answer) <= maxAnswer {
		if text, err := hideAddress(address, answer); err == nil {
			public = errors.New(text)
		}
	}
	if public.Error() == answer {
		return err
	}
	log.Printf("ratchet [ERROR] a service behind an ssh tunnel answered: %s", strings.ToValidUTF8(answer[:min(len(answer), maxAnswer)], ""))
	return public
}

// hideAddress returns text without the user and the path of address, [user@]host[:port][/path]:
// neither the whole path nor a part of it, in upper or lower case, with any character written
// as it is, percent-encoded (also more than once) or as JSON may write it. A part named v1 stays.
// It fails if the address is too long for a regular expression.
func hideAddress(address, text string) (string, error) {
	hostPort, path, _ := strings.Cut(address, "/")
	words := []string{hostPort[:max(strings.LastIndex(hostPort, "@"), 0)]}
	whole, after := "", ""
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return strings.ContainsRune("/?#&=", r) }) {
		if part != "v1" {
			whole += `(?:\\*/|%(?:25)*2F)` + spellings(part)
			_, after = around(part)
			words = append(words, part)
		}
	}
	if whole != "" {
		expr, err := regexp.Compile("(?i)" + whole + after)
		if err != nil {
			return "", err
		}
		text = expr.ReplaceAllString(text, "/…")
	}
	slices.SortFunc(words, func(a, b string) int { return len(b) - len(a) })
	for _, word := range words {
		if word != "" {
			before, after := around(word)
			expr, err := regexp.Compile("(?i)" + before + spellings(word) + after)
			if err != nil {
				return "", err
			}
			text = expr.ReplaceAllString(text, "${1}…")
		}
	}
	return text, nil
}

// spellings is a regular expression for word.
func spellings(word string) string {
	if plain, err := url.PathUnescape(word); err == nil {
		word = plain
	}
	var expr strings.Builder
	for _, r := range word {
		expr.WriteString("(?:" + regexp.QuoteMeta(string(r)) + "|")
		for _, b := range []byte(string(r)) {
			fmt.Fprintf(&expr, "%%(?:25)*%02X", b)
		}
		expr.WriteString("|")
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&expr, `\\+u%04X`, u)
		}
		expr.WriteString(")")
	}
	return expr.String()
}

var shortWord = regexp.MustCompile(`^\w{1,2}$`)

// around has what must stand before word in a text, as the first group of a regular expression,
// and after it. A letter or two are in most other words, so they count only on their own.
func around(word string) (before, after string) {
	if shortWord.MatchString(word) {
		return `(^|\W|%(?:25)*[0-9A-F]{2}|\\u[0-9A-F]{4}|\\[a-z])`, `\b`
	}
	return "()", ""
}

// Dial starts ssh with args and returns a connection over its stdin and stdout.
// The connection also has CloseWrite. When ssh fails, the error of Read or Write
// quotes the end of its stderr.
//
// ctx only covers starting ssh: http.Transport pools connections beyond the
// request that opened them, so it is Close that ends ssh.
func Dial(ctx context.Context, label, remoteAddr string, args ...string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := &conn{
		label:      label,
		remote:     addr(remoteAddr),
		cmd:        exec.Command("ssh", args...),
		stderr:     syncbuf.Buffer{Max: maxStderrKept},
		stderrDone: make(chan struct{}),
		exited:     make(chan struct{}),
	}
	var err error
	if c.stdin, err = c.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if c.stdout, err = c.cmd.StdoutPipe(); err != nil {
		_ = c.stdin.Close()
		return nil, err
	}
	// Read here rather than by os/exec, which tells only cmd.Wait when it is
	// done, and that can wait without end.
	stderr, err := c.cmd.StderrPipe()
	if err != nil {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		return nil, err
	}
	if err := c.cmd.Start(); err != nil { // closes the pipes when it fails
		return nil, fmt.Errorf("%s: start ssh: %w", label, err)
	}
	go func() {
		defer close(c.stderrDone)
		_, _ = io.Copy(&c.stderr, stderr)
		_ = stderr.Close()
	}()
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if n > 0 {
		c.received.Store(true)
	}
	if err == nil || n > 0 {
		return n, err
	}
	// The end of a stream that has delivered data is how a connection normally
	// ends: quote what stderr has, but do not wait for more.
	return 0, c.explain(err, !(c.received.Load() && errors.Is(err, io.EOF)))
}

func (c *conn) Write(p []byte) (int, error) {
	n, err := c.stdin.Write(p)
	if err != nil {
		err = c.explain(err, true)
	}
	return n, err
}

// explain adds ssh's stderr to err, first waiting for it to be complete if wait
// is set and the error is not just that this side closed the connection.
func (c *conn) explain(err error, wait bool) error {
	if wait && !errors.Is(err, os.ErrClosed) {
		c.settle()
	}
	text := strings.TrimSpace(c.stderr.String())
	if text == "" {
		return err
	}
	if len(text) > maxStderrText {
		text = "..." + strings.ToValidUTF8(text[len(text)-maxStderrText:], "")
	}
	return &sshError{c.label + " ssh: " + text, err}
}

// settle waits until stderr has been read to its end, for a bounded time.
// Concurrent callers share one wait, and later ones do not wait again.
func (c *conn) settle() {
	c.settleOnce.Do(func() {
		limit := time.NewTimer(stderrWait)
		defer limit.Stop()
		select {
		case <-c.stderrDone:
			return
		case <-limit.C:
			return
		case <-c.reap():
		}
		drain := time.NewTimer(drainWait)
		defer drain.Stop()
		select {
		case <-c.stderrDone:
		case <-drain.C:
		case <-limit.C:
		}
	})
}

// reap collects ssh's exit status in the background and returns a channel that
// is closed once ssh has exited. It does not wait for ssh's stderr, as cmd.Wait
// would.
func (c *conn) reap() <-chan struct{} {
	c.reapOnce.Do(func() {
		go func() {
			_, _ = c.cmd.Process.Wait()
			close(c.exited)
		}()
	})
	return c.exited
}

func (c *conn) CloseWrite() error { return c.stdin.Close() }

func (c *conn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		_ = c.cmd.Process.Kill()
		<-c.reap()
	})
	return nil
}

func (c *conn) LocalAddr() net.Addr              { return addr("ssh") }
func (c *conn) RemoteAddr() net.Addr             { return c.remote }
func (c *conn) SetDeadline(time.Time) error      { return nil }
func (c *conn) SetReadDeadline(time.Time) error  { return nil }
func (c *conn) SetWriteDeadline(time.Time) error { return nil }

type addr string

func (a addr) Network() string { return string(a) }
func (a addr) String() string  { return string(a) }
