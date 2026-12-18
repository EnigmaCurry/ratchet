package sandbox

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestShaderRenderCmdPassesOnlyIntegers(t *testing.T) {
	cmd := shaderRenderCmd(7)
	if cmd[0] != "sh" || cmd[1] != "-c" || cmd[2] != shaderRenderScript || cmd[3] != "ratchet-shader-render" {
		t.Fatalf("cmd %q", cmd[:4])
	}
	for _, a := range cmd[4:] {
		if _, err := strconv.Atoi(a); err != nil {
			t.Fatalf("non-integer argument %q", a)
		}
	}
	if cmd[4] != "7" {
		t.Fatalf("timeout arg %q", cmd[4])
	}
	// The script reads the page from stdin only and never evals it.
	for _, bad := range []string{"eval ", "$RATCHET_CMD"} {
		if strings.Contains(shaderRenderScript, bad) {
			t.Errorf("script contains %q", bad)
		}
	}
	for _, want := range []string{"timeout -k", "ulimit -d", "ulimit -f", "--user-data-dir=\"$D/profile\"", "--use-angle=swiftshader", "trap cleanup EXIT", "--dump-dom", `kill -KILL -- "-$TPID"`, "exit 91"} {
		if !strings.Contains(shaderRenderScript, want) {
			t.Errorf("script lacks %q", want)
		}
	}
}

func TestShaderExitError(t *testing.T) {
	if shaderExitError(0, time.Second, 5*time.Second, "") != nil {
		t.Fatal("exit 0 is not an error")
	}
	if !errors.Is(shaderExitError(124, 5*time.Second, 5*time.Second, ""), model.ErrShaderTimeout) {
		t.Fatal("124 is a timeout")
	}
	if !errors.Is(shaderExitError(137, 7*time.Second, 5*time.Second, ""), model.ErrShaderTimeout) {
		t.Fatal("137 after the timeout is a timeout")
	}
	if errors.Is(shaderExitError(137, time.Second, 5*time.Second, "oom"), model.ErrShaderTimeout) {
		t.Fatal("an early SIGKILL is not a timeout")
	}
	if err := shaderExitError(91, time.Second, 5*time.Second, ""); err == nil || !strings.Contains(err.Error(), "/dev/shm") {
		t.Fatalf("91: %v", err)
	}
	if strings.Contains(shaderRenderScript, "BASE=/tmp") || strings.Contains(shaderRenderScript, "mktemp -d \"/tmp") {
		t.Fatal("the script must not fall back to /tmp")
	}
	if !errors.Is(shaderExitError(127, time.Second, 5*time.Second, ""), ErrCDPBrowserNotFound) {
		t.Fatal("127 is no browser")
	}
	err := shaderExitError(1, time.Second, 5*time.Second, strings.Repeat("x", 5000)+"tail")
	if err == nil || !strings.HasSuffix(err.Error(), "tail") || len(err.Error()) > 2200 {
		t.Fatalf("err %v", err)
	}
}

func TestLimitedBuffer(t *testing.T) {
	l := &limitedBuffer{max: 5}
	n, _ := l.Write([]byte("abc"))
	if n != 3 || l.overflow {
		t.Fatal("first write")
	}
	n, _ = l.Write([]byte("defg"))
	if n != 4 || !l.overflow || string(l.buf) != "abcde" {
		t.Fatalf("buf %q overflow %v", l.buf, l.overflow)
	}
}

func TestRenderShaderPageWaitsForThePodsSlotAndHonoursCtx(t *testing.T) {
	// No docker client: a call that got past the slot would panic in
	// ensureLocked, so these calls prove RenderShaderPage waits on it.
	m := &SandboxManager{pods: map[string]*podState{}}
	pod := model.Pod{ID: "pod-a", Slug: "a"}
	ps := m.getPodState(podKey(pod))
	release, err := acquireShaderSlot(context.Background(), ps)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = m.RenderShaderPage(ctx, pod, []byte("<html></html>"), time.Second, 1<<20)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the ctx deadline while the slot is held, got %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("gave up after %s", el)
	}

	// A cancelled ctx gives up too.
	cctx, ccancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.RenderShaderPage(cctx, pod, []byte("<html></html>"), time.Second, 1<<20)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	ccancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter kept waiting")
	}

	// Another Pod has its own slot; after release this Pod's is free again.
	other := m.getPodState(podKey(model.Pod{ID: "pod-b", Slug: "b"}))
	r2, err := acquireShaderSlot(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	r2()
	release()
	r3, err := acquireShaderSlot(context.Background(), ps)
	if err != nil {
		t.Fatalf("slot not free after release: %v", err)
	}
	r3()
}
