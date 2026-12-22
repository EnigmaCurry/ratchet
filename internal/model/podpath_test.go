package model

import (
	"reflect"
	"testing"
)

func TestPodPathsFor(t *testing.T) {
	d := PodPathsFor(nil, nil)
	if d.Home != PodHome || !reflect.DeepEqual(d.Dirs, PodPathDirs) || !reflect.DeepEqual(d.Vars, PodPathVars) {
		t.Errorf("defaults: %+v", d)
	}
	p := PodPathsFor(map[string]string{"PATH": "/a:/b", "HOME": "/h", "RATCHET_X": "1"}, map[string]string{"PATH": "/c", "HOME": "/i/", "GOPATH": "/g"})
	if p.Home != "/i" || !reflect.DeepEqual(p.Dirs, []string{"/a", "/b", "/c"}) || p.Vars["GOPATH"] != "/g" {
		t.Errorf("own values: %+v", p)
	}
	if PodPathVars["GOPATH"] == "/g" {
		t.Error("the defaults were changed")
	}
}
