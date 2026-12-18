package sandbox

import (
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
	for _, want := range []string{"timeout -k", "ulimit -d", "ulimit -f", "--user-data-dir=\"$D/profile\"", "--use-angle=swiftshader", "trap cleanup EXIT", "--dump-dom"} {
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
