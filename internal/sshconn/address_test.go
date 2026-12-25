package sshconn

import "testing"

func TestCheckAddress(t *testing.T) {
	for _, ok := range []string{"host", "host:9", "me@host", "me@host:9", "me@corp@host", "[::1]:9", "a-b", "me-x@h-1", "host:"} {
		if err := CheckAddress(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", ":9", "me@", "me@:9", "@host",
		"-oProxyCommand=x@host:9", "-Ffile", "-Ffile:9", "me@-Ffile", "me@-Ffile:9", "-", "a@-oX=y@-host",
		"me@ho st", " host", "host ", "me @host", "host:9 ", "ho\tst", "host\n", "ho\x00st", "ho\x7fst", "ho\u00a0st", "ho\u0085st",
		"me:pw@host", "me:pw@host:9",
	} {
		if CheckAddress(bad) == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
}
