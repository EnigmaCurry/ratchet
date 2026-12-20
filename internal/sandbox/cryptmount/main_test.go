package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseOptionsDefaultsAndValidation(t *testing.T) {
	o, err := parseOptions("mount", nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.pid != 1 || o.target != "/workspace" || o.cipher != "/cipher" || o.uid != 1000 || o.ruid != 1001 || o.timeout != 0 {
		t.Fatalf("defaults = %+v", o)
	}
	o, err = parseOptions("mount", []string{"-pid", "7", "-target", "/w", "-cipher", "/c", "-uid", "2000", "-ruid", "2001", "-timeout", "3s"})
	if err != nil || o.pid != 7 || o.target != "/w" || o.cipher != "/c" || o.uid != 2000 || o.ruid != 2001 || o.timeout != 3*time.Second {
		t.Fatalf("parsed = %+v, %v", o, err)
	}
	for _, bad := range [][]string{
		{"-pid", "0"},
		{"-target", "workspace"},
		{"-target", "/"},
		{"-target", "/a/../b"},
		{"-cipher", "/"},
		{"-uid", "0"},
		{"-ruid", "1000"},
		{"-timeout", "-1s"},
		{"extra"},
		{"-nope"},
	} {
		if _, err := parseOptions("mount", bad); err == nil {
			t.Errorf("parseOptions(%q) accepted", bad)
		}
	}
}

func TestParseKey(t *testing.T) {
	k, err := parseKey(strings.NewReader("deadBEEF00\n"))
	if err != nil || string(k) != "deadBEEF00\n" {
		t.Fatalf("key = %q, %v", k, err)
	}
	k, err = parseKey(strings.NewReader("abcd"))
	if err != nil || string(k) != "abcd\n" {
		t.Fatalf("key without newline = %q, %v", k, err)
	}
	for _, bad := range []string{"", "\n", "xyz\n", "ab cd\n", strings.Repeat("a", maxKeyBytes+1)} {
		if _, err := parseKey(strings.NewReader(bad)); err == nil {
			t.Errorf("parseKey(%q) accepted", bad)
		}
	}
}

func TestTopMountType(t *testing.T) {
	mi := `22 1 0:20 / / rw,relatime - overlay overlay rw
30 22 0:25 / /workspace ro,nosuid - tmpfs tmpfs ro,size=4k,mode=555
31 22 0:26 / /work\040space rw - ext4 /dev/x rw
40 30 0:30 / /workspace rw,nosuid,nodev,relatime shared:5 - fuse.gocryptfs gocryptfs rw,user_id=1000
`
	if got := topMountType(strings.NewReader(mi), "/workspace"); got != "fuse.gocryptfs" {
		t.Fatalf("top = %q", got)
	}
	if got := topMountType(strings.NewReader(mi), "/work space"); got != "ext4" {
		t.Fatalf("escaped top = %q", got)
	}
	if got := topMountType(strings.NewReader(mi), "/nope"); got != "" {
		t.Fatalf("absent = %q", got)
	}
	only := "22 1 0:20 / / rw - overlay overlay rw\n30 22 0:25 / /workspace ro - tmpfs tmpfs ro\n"
	if got := topMountType(strings.NewReader(only), "/workspace"); got != "tmpfs" {
		t.Fatalf("placeholder = %q", got)
	}
}

func TestParseStat(t *testing.T) {
	line := "4242 (go cryptfs) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 9 0 123456 1000 10 18446744073709551615"
	start, state, err := parseStat(line)
	if err != nil || start != 123456 || state != 'S' {
		t.Fatalf("parseStat = %d %c %v", start, state, err)
	}
	if _, _, err := parseStat("garbage"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSetnsNum(t *testing.T) {
	if _, err := setnsNum(); err != nil {
		t.Fatal(err)
	}
}
