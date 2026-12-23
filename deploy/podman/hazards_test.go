package podman_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// quadletLabels marks the fixed-name containers as the production Quadlet
// stack's.
var quadletLabels = map[string]string{
	"ratchet":        "PODMAN_SYSTEMD_UNIT=ratchet.service\n",
	"ratchet-phonon": "PODMAN_SYSTEMD_UNIT=ratchet-phonon.service\n",
}

// wipeRefused is what clean.sh says when it cannot read the ratchet container.
const wipeRefused = "cannot read the labels or mounts of container ratchet, so it could be running on "

// TestCleanKeepsUnreadableFixedNames (#178): a production ratchet or
// ratchet-phonon container whose labels cannot be read is never taken for a
// dev one (which clean.sh removes by force): it is kept and named as left.
// The full wipe refuses over ratchet, which could be running on the data.
func TestCleanKeepsUnreadableFixedNames(t *testing.T) {
	for _, name := range []string{"ratchet", "ratchet-phonon"} {
		for _, arg := range []string{"--yes", "--keep-data"} {
			t.Run(name+" "+arg, func(t *testing.T) {
				data := instance(t, "inst-a", nil)
				removed, _, out, err := runCleanWith(t, cleanRun{
					resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
					labels:    quadletLabels,
					env:       []string{"STUB_INSPECT_FAIL=container " + name},
					tools:     baseTools, dataDir: data, args: []string{arg},
				})
				if name == "ratchet" && arg == "--yes" {
					if _, statErr := os.Stat(filepath.Join(data, "instance-id")); statErr != nil {
						t.Errorf("the data it could be running on was wiped: %v", statErr)
					}
					if err == nil || len(removed) != 0 || !strings.Contains(out, wipeRefused) {
						t.Errorf("full wipe not refused: %v, removed %v\n%s", err, removed, out)
					}
					return
				}
				expectSet(t, "removed", removed, "container ratchet-pod-a-1")
				if err == nil || !strings.Contains(out, "  left container "+name+": could not tell whose it is") {
					t.Errorf("not reported: %v\n%s", err, out)
				}
			})
		}
	}
}

// TestCleanInspectErrorIsNotAbsence (#178): an engine error on a fixed-name
// container that exists does not pass for "no such container": the full wipe
// refuses over ratchet, and the others are kept and named as left.
func TestCleanInspectErrorIsNotAbsence(t *testing.T) {
	for _, name := range []string{"ratchet", "ratchet-phonon", "ratchet-socket-proxy"} {
		for _, arg := range []string{"--yes", "--keep-data"} {
			for _, unlisted := range []bool{false, true} { // without a data dir id nothing else needs the listing
				t.Run(fmt.Sprint(name, " ", arg, " unlisted=", unlisted), func(t *testing.T) {
					data, env := instance(t, "inst-a", nil), []string{"STUB_INSPECT_DOWN=container " + name}
					if unlisted {
						data = instance(t, "", nil)
						env = append(env, "STUB_LS_FAIL=container")
					}
					removed, _, out, err := runCleanWith(t, cleanRun{
						resources: []res{{"container", name, ""}}, env: env, tools: baseTools, dataDir: data, args: []string{arg}})
					want := "  left container " + name + ": could not tell whose it is"
					refused := name == "ratchet" && arg == "--yes"
					if refused {
						want = wipeRefused
					}
					if err == nil || len(removed) != 0 || !strings.Contains(out, want) {
						t.Errorf("err %v, removed %v\n%s", err, removed, out)
					}
					if _, statErr := os.Stat(filepath.Join(data, "instance-id")); (statErr == nil) != (refused || arg == "--keep-data") {
						t.Errorf("data kept %v:\n%s", statErr == nil, out)
					}
				})
			}
		}
	}
}

// TestUnreadableQuadletLabelRefused (#178): with the unit file missing or
// this instance's, destroy refuses, before running the uninstall, when it
// cannot read whether a fixed-name container is Quadlet's; so does reset
// when the unit is missing, and dev.sh, which would replace the container.
func TestUnreadableQuadletLabelRefused(t *testing.T) {
	for _, fail := range []string{"STUB_INSPECT_FAIL=container ratchet", "STUB_INSPECT_FAIL=container ratchet-phonon"} {
		for _, tc := range []struct {
			action string
			unit   bool
		}{{"destroy", false}, {"destroy", true}, {"reset", false}} {
			name := tc.action + " without unit"
			if tc.unit {
				name = tc.action + " with unit"
			}
			t.Run(name+" "+fail, func(t *testing.T) {
				data := instance(t, "inst-a", nil)
				home := t.TempDir()
				if tc.unit {
					home = installUnit(t, "Volume="+data+":/data")
				}
				removed, _, out, err := deployRun(t, cleanRun{
					home: home, env: []string{fail}, labels: map[string]string{"ratchet-phonon": quadletLabels["ratchet-phonon"]},
					resources: []res{{"container", strings.TrimPrefix(fail, "STUB_INSPECT_FAIL=container "), ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
				}, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+data+"\n", tc.action)
				if err == nil || len(removed) != 0 || !strings.Contains(out, "cannot read the labels of container ratchet") || !strings.Contains(out, "refusing to "+tc.action) {
					t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
				}
			})
		}
		t.Run("dev.sh "+fail, func(t *testing.T) {
			removed, _, out, err := runCleanWith(t, cleanRun{
				script: "dev.sh", env: []string{fail}, tools: append([]string{"id"}, baseTools...), dataDir: t.TempDir(),
				resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}},
			})
			if err == nil || len(removed) != 0 || !strings.Contains(out, "dev.sh: cannot read the labels of container ratchet") {
				t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
			}
		})
	}
}

// TestUnreadableButSettled (#178): a resource already found by this
// instance's label is removed without also being reported as left when its
// inspect fails, and --keep-data does not fail over an unreadable volume, which
// it keeps anyway (it still does over a container).
func TestUnreadableButSettled(t *testing.T) {
	k := key("owned", "p1")
	run := func(label, arg, kind, name string) ([]string, string, error) {
		removed, _, out, err := runCleanWith(t, cleanRun{
			resources: []res{{"container", "ratchet-pod-" + k, label}, {"network", "ratchet-net-" + k, label}, {"volume", "ratchet-ws-" + k, label}},
			env:       []string{"STUB_INSPECT_FAIL=" + kind + " " + name + k},
			tools:     append([]string{"sqlite3"}, baseTools...), dataDir: instance(t, "inst-a", [][3]string{{"p1", "u", "owned"}}), args: []string{arg},
		})
		return removed, out, err
	}
	for kind, name := range map[string]string{"container": "ratchet-pod-", "network": "ratchet-net-", "volume": "ratchet-ws-"} {
		removed, out, err := run("inst-a", "--yes", kind, name)
		if err != nil || strings.Contains(out, "could not tell whose") {
			t.Errorf("%s: %v\n%s", kind, err, out)
		}
		expectSet(t, "removed", removed, "container ratchet-pod-"+k, "network ratchet-net-"+k, "volume ratchet-ws-"+k)
	}
	if _, out, err := run("", "--keep-data", "volume", "ratchet-ws-"); err != nil {
		t.Errorf("--keep-data, unreadable volume: %v\n%s", err, out)
	}
	if removed, out, err := run("", "--keep-data", "container", "ratchet-pod-"); err == nil || !strings.Contains(out, "left container ratchet-pod-"+k) {
		t.Errorf("--keep-data, unreadable container: %v, removed %v\n%s", err, removed, out)
	}
}

// TestInspectWithoutValueIsUnreadable (#178): an inspect that exits 0 with
// empty or cut-off output does not make another instance's resource
// unlabelled, nor a Quadlet container a dev one; "<no value>" does mean no
// label.
func TestInspectWithoutValueIsUnreadable(t *testing.T) {
	k := key("owned", "p1")
	for _, tc := range []struct {
		raw   string
		taken bool
	}{{"", false}, {"value<", false}, {"value<inst", false}, {"value<<no value>>", true}, {"value<>", true}} {
		for kind, name := range map[string]string{
			"container": "ratchet-pod-" + k, "network": "ratchet-net-" + k, "volume": "ratchet-ws-" + k, "control plane": "ratchet",
		} {
			t.Run(kind+" "+tc.raw, func(t *testing.T) {
				if kind == "control plane" {
					kind = "container"
				}
				removed, _, out, err := runCleanWith(t, cleanRun{
					resources: []res{{kind, name, "inst-b"}}, labels: quadletLabels,
					env:   []string{"STUB_INSPECT_RAW=" + kind + " " + name + "=" + tc.raw},
					tools: append([]string{"sqlite3"}, baseTools...), dataDir: instance(t, "inst-a", [][3]string{{"p1", "u", "owned"}}), args: []string{"--yes"},
				})
				if (len(removed) == 1) != tc.taken || (err == nil) != tc.taken || (strings.Contains(out, "left "+kind+" "+name) || strings.Contains(out, wipeRefused)) == tc.taken {
					t.Errorf("err %v, removed %v\n%s", err, removed, out)
				}
			})
		}
	}
}

// TestCleanKeepsOtherDevStack (#178): the dev stacks of all checkouts share
// their container names; one whose control plane mounts another data
// directory is not this checkout's, so clean.sh keeps its containers, the
// network and the model cache, and still removes this instance's own.
func TestCleanKeepsOtherDevStack(t *testing.T) {
	theirs := instance(t, "inst-b", nil)
	fixed := []string{"container ratchet", "container ratchet-phonon", "network ratchet-net", "volume ratchet-phonon-cache"}
	for name, tc := range map[string]struct {
		mount string // "" for this checkout's own data dir, through a symlink
		raw   string
		fails bool
	}{
		"other":       {mount: theirs},
		"other, gone": {mount: "/var/empty/gone-checkout/.ratchet-data-podman"},
		"unreadable":  {mount: theirs, raw: "STUB_MOUNT_FAIL=1", fails: true},
		"own":         {},
	} {
		t.Run(name, func(t *testing.T) {
			data := instance(t, "inst-a", nil)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(data, link); err != nil {
				t.Fatal(err)
			}
			mount := tc.mount
			if mount == "" {
				mount = link
			}
			o := cleanRun{
				resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"network", "ratchet-net", ""}, {"volume", "ratchet-phonon-cache", ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
				mounts:    map[string]string{"ratchet": mount},
				tools:     baseTools, dataDir: data, args: []string{"--yes"},
			}
			if tc.raw != "" {
				o.env = []string{tc.raw}
			}
			removed, _, out, err := runCleanWith(t, o)
			want := []string{"container ratchet-pod-a-1"}
			if _, statErr := os.Stat(filepath.Join(data, "instance-id")); (statErr == nil) != tc.fails {
				t.Errorf("data kept %v, want %v\n%s", statErr == nil, tc.fails, out)
			}
			if tc.fails {
				want = nil
				if !strings.Contains(out, wipeRefused) {
					t.Errorf("no reason:\n%s", out)
				}
			}
			if tc.mount == "" {
				want = append(want, fixed...)
			} else if !tc.fails && !strings.Contains(out, "keeping container ratchet: another dev stack's, with its data in "+mount) {
				t.Errorf("no note:\n%s", out)
			}
			expectSet(t, "removed", removed, want...)
			if (err != nil) != tc.fails {
				t.Errorf("err %v\n%s", err, out)
			}
		})
	}
}

// TestDevNamesReplacedStack (#178): dev.sh replaces another checkout's dev
// stack, as it always has, but says whose, or that it cannot tell; it says
// nothing about this checkout's own, or when there is none.
func TestDevNamesReplacedStack(t *testing.T) {
	const other, unknown = "replacing another dev stack, with its data in /elsewhere/data", "could not tell which data directory it uses"
	for name, tc := range map[string]struct {
		mounts map[string]string
		env    []string
		gone   bool
		note   string
	}{
		"other":      {mounts: map[string]string{"ratchet": "/elsewhere/data"}, note: other},
		"own":        {},
		"unreadable": {env: []string{"STUB_MOUNT_FAIL=1"}, note: unknown},
		"no mount":   {mounts: map[string]string{"ratchet": ""}, note: unknown},
		"none":       {gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			o := cleanRun{script: "dev.sh", mounts: tc.mounts, env: tc.env, tools: append([]string{"id"}, baseTools...), dataDir: t.TempDir()}
			if !tc.gone {
				o.resources = []res{{"container", "ratchet", ""}}
			}
			_, _, out, _ := runCleanWith(t, o) // stops later, at the stub's missing image
			for _, n := range []string{other, unknown} {
				if strings.Contains(out, n) != (n == tc.note) {
					t.Errorf("note %q, want %v:\n%s", n, n == tc.note, out)
				}
			}
		})
	}
}

// TestWipeFollowsSymlink (#178): with a symlinked data directory, destroy and
// clean.sh delete the data itself (the TLS key too) and the link, and reset
// the data except tls/; neither leaves it behind while reporting completion.
func TestWipeFollowsSymlink(t *testing.T) {
	for _, script := range []string{"destroy", "reset", "clean"} {
		for _, slash := range []string{"", "/", "//"} {
			t.Run(script+slash, func(t *testing.T) {
				data := instance(t, "inst-a", nil)
				if err := os.MkdirAll(filepath.Join(data, "tls"), 0o755); err != nil {
					t.Fatal(err)
				}
				key := filepath.Join(data, "tls", "privkey.pem")
				if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(data, link); err != nil {
					t.Fatal(err)
				}
				var out string
				var err error
				if script == "clean" {
					_, _, out, err = runCleanWith(t, cleanRun{tools: baseTools, dataDir: link + slash, args: []string{"--yes"}})
				} else {
					_, _, out, err = deployRun(t, cleanRun{}, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+link+slash+"\n", script)
				}
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if !strings.Contains(out, data) {
					t.Errorf("the real directory is not named:\n%s", out)
				}
				exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
				if exists(filepath.Join(data, "instance-id")) {
					t.Errorf("data survived:\n%s", out)
				}
				if keep := script == "reset"; exists(key) != keep || exists(link) != keep || exists(data) != keep {
					t.Errorf("key %v, link %v, data dir %v, want all %v\n%s", exists(key), exists(link), exists(data), keep, out)
				}
			})
		}
	}
}

// wipeRun runs "destroy" or "reset" on Podman, or "clean" (the dev full wipe),
// with the data directory given as dataDir.
func wipeRun(t *testing.T, script, dataDir string, o cleanRun) (removed []string, out string, err error) {
	t.Helper()
	if script == "clean" {
		o.tools, o.dataDir = baseTools, dataDir
		if o.stdin == "" {
			o.args = []string{"--yes"}
		}
		removed, _, out, err = runCleanWith(t, o)
	} else {
		removed, _, out, err = deployRun(t, o, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+dataDir+"\n", script)
	}
	return removed, out, err
}

// TestWipeResolvesOnce (#178): the data directory is settled before the checks
// and the prompt. A change behind the script's back, here while it stops
// and removes the stack, never sends the wipe to a directory it did not check and show.
func TestWipeResolvesOnce(t *testing.T) {
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	for _, script := range []string{"destroy", "reset", "clean"} {
		for _, change := range []string{"link repointed", "parent link repointed", "directory swapped for a link", "directory replaced", "dangling link made live", "link made", "directory made", "empty directory made"} {
			t.Run(script+" "+change, func(t *testing.T) {
				dir := t.TempDir()
				data, link, precious := filepath.Join(dir, "data"), filepath.Join(dir, "link"), filepath.Join(dir, "precious")
				photos := filepath.Join(precious, "photos")
				if err := os.Rename(instance(t, "inst-a", nil), data); err != nil {
					t.Fatal(err)
				}
				// In every later target, under both names it could be reached by.
				for _, f := range []string{photos, filepath.Join(precious, "data", "photos")} {
					if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(f, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				given, target, hook := link, data, "ln -sfn '"+precious+"' '"+link+"'"
				wiped, reported := true, true
				switch change {
				case "parent link repointed":
					given, target = filepath.Join(link, "data"), dir
				case "directory swapped for a link":
					given, target = data, ""
					hook = "mv '" + data + "' '" + data + ".old'; ln -s '" + precious + "' '" + data + "'"
					wiped = false
				case "directory replaced":
					given, target = data, ""
					hook = "mv '" + data + "' '" + data + ".old'; cp -r '" + precious + "' '" + data + "'"
					wiped = false
				case "dangling link made live":
					target, wiped = filepath.Join(dir, "nowhere"), false
				case "link made":
					target, wiped = "", false
				case "directory made":
					target, wiped = "", false
					hook = "cp -r '" + precious + "' '" + link + "'"
				case "empty directory made":
					target, wiped = "", false
					reported = script == "reset"
					hook = "mkdir '" + link + "'"
				}
				if target != "" {
					if err := os.Symlink(target, link); err != nil {
						t.Fatal(err)
					}
				}
				o := cleanRun{
					resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
					env:       []string{"STUB_RM_HOOK=if [ ! -e '" + dir + "/done' ]; then export PATH='" + os.Getenv("PATH") + "'; : > '" + dir + "/done'; " + hook + "; fi"},
				}
				if script != "clean" {
					o.home, o.labels = installUnit(t, "Volume="+given+":/data"), quadletLabels
				}
				removed, out, err := wipeRun(t, script, given, o)
				if !exists(filepath.Join(dir, "done")) {
					t.Fatalf("the hook did not run, removed %v\n%s", removed, out)
				}
				if !exists(photos) || !exists(filepath.Join(precious, "data", "photos")) {
					t.Errorf("an unchecked directory was wiped:\n%s", out)
				}
				if change == "directory made" && !exists(filepath.Join(link, "photos")) {
					t.Errorf("an unchecked directory was wiped:\n%s", out)
				}
				if change == "directory replaced" && !exists(filepath.Join(data, "photos")) {
					t.Errorf("an unchecked directory was wiped:\n%s", out)
				}
				if change == "empty directory made" && exists(link) != reported {
					t.Errorf("the empty directory, want kept %v:\n%s", reported, out)
				}
				old := data
				if change == "directory swapped for a link" || change == "directory replaced" {
					old += ".old"
				}
				if exists(filepath.Join(old, "instance-id")) == wiped {
					t.Errorf("the directory named in the prompt: wiped want %v\n%s", wiped, out)
				}
				// Named at the end, after the instance id.
				summary := out[max(0, strings.LastIndex(out, "Instance id:")):]
				if (err != nil) != reported || strings.Contains(summary, "left "+given+" alone: it changed while this ran") != reported {
					t.Errorf("reported want %v: %v\n%s", reported, err, out)
				}
				if (change == "link repointed" || change == "dangling link made live") && !exists(link) {
					t.Errorf("the repointed link was removed:\n%s", out)
				}
			})
		}
	}
}

// TestWipeSwapDuringDeletion (#178): the deletion itself has begun when the
// data directory, or its parent, is swapped for a link to where another
// instance has the same names. The rest is still deleted from the right one.
func TestWipeSwapDuringDeletion(t *testing.T) {
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	for _, script := range []string{"destroy", "reset", "clean"} {
		for _, swap := range []string{"directory", "parent"} {
			t.Run(script+" "+swap, func(t *testing.T) {
				dir := t.TempDir()
				mine, theirs := filepath.Join(dir, "mine"), filepath.Join(dir, "theirs")
				for d, id := range map[string]string{mine: "inst-a", theirs: "inst-b"} {
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(instance(t, id, nil), filepath.Join(d, "data")); err != nil {
						t.Fatal(err)
					}
					for _, f := range []string{"ratchet.db", "aa", "zz"} {
						if err := os.WriteFile(filepath.Join(d, "data", f), nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				from, to, old := mine, theirs, filepath.Join(mine+".old", "data")
				if swap == "directory" {
					from, to, old = filepath.Join(mine, "data"), filepath.Join(theirs, "data"), filepath.Join(mine, "data.old")
				}
				_, out, err := wipeRun(t, script, filepath.Join(mine, "data"), cleanRun{
					rmHook: "mv '" + from + "' '" + from + ".old'; ln -s '" + to + "' '" + from + "'"})
				if l, _ := os.Readlink(from); l != to {
					t.Fatalf("not swapped: %v\n%s", err, out)
				}
				for _, f := range []string{"instance-id", "ratchet.db", "aa", "zz"} {
					if !exists(filepath.Join(theirs, "data", f)) {
						t.Errorf("the other instance lost %s:\n%s", f, out)
					}
					if exists(filepath.Join(old, f)) {
						t.Errorf("%s was not deleted:\n%s", f, out)
					}
				}
				if err == nil {
					t.Errorf("the change is no error:\n%s", out)
				}
				at := filepath.Join(mine, "data")
				if !strings.Contains(out, "left "+at+" alone: it changed while this ran") {
					t.Errorf("the change is not named:\n%s", out)
				}
				if strings.Contains(out, "delete it") || strings.Contains(out, "could not delete all of") {
					t.Errorf("sent to look in the other directory:\n%s", out)
				}
			})
		}
	}
}

// TestWipeIgnoresCDPATH (#178): with a relative data directory, an exported
// CDPATH neither sends the wipe to a directory of that name elsewhere nor
// makes it report completion with the data still there.
func TestWipeIgnoresCDPATH(t *testing.T) {
	mine, theirs := instance(t, "inst-a", nil), instance(t, "inst-b", nil)
	decoy := t.TempDir()
	if err := os.Rename(theirs, filepath.Join(decoy, filepath.Base(mine))); err != nil {
		t.Fatal(err)
	}
	removed, out, err := wipeRun(t, "clean", filepath.Base(mine), cleanRun{
		dir: filepath.Dir(mine), env: []string{"CDPATH=" + decoy}, resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}, {"container", "ratchet-pod-b-1", "inst-b"}}})
	if err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed, "container ratchet-pod-a-1")
	if _, err := os.Stat(mine); err == nil {
		t.Errorf("data survived:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(decoy, filepath.Base(mine), "instance-id")); err != nil {
		t.Errorf("the directory CDPATH leads to was wiped: %v\n%s", err, out)
	}
}

// TestWipeRmdirFailure (#181): the data directory is emptied but cannot itself
// be removed (its parent is read-only): that is reported, as a failure to
// delete and not as a change.
func TestWipeRmdirFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, script := range []string{"destroy", "clean"} {
		t.Run(script, func(t *testing.T) {
			parent := t.TempDir()
			data := filepath.Join(parent, "data")
			if err := os.Rename(instance(t, "inst-a", nil), data); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
			_, out, err := wipeRun(t, script, data, cleanRun{})
			if err == nil || !strings.Contains(out, "could not delete all of "+data+"; see the error above") || strings.Contains(out, "changed while this ran") {
				t.Errorf("%v\n%s", err, out)
			}
			if left, err := os.ReadDir(data); err != nil || len(left) != 0 {
				t.Errorf("not emptied: %v %v", left, err)
			}
		})
	}
}

// TestWipeSwapAndUndeletable (#181): when the swapped-out directory could not
// all be deleted either, both are said, and not that the rest is at the path.
func TestWipeSwapAndUndeletable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, script := range []string{"destroy", "reset", "clean"} {
		t.Run(script, func(t *testing.T) {
			data, theirs := instance(t, "inst-a", nil), instance(t, "inst-b", nil)
			locked := filepath.Join(data, "locked")
			if err := os.Mkdir(locked, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(locked, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(data+".old", "locked"), 0o755) })
			_, out, err := wipeRun(t, script, data, cleanRun{rmHook: "mv '" + data + "' '" + data + ".old'; ln -s '" + theirs + "' '" + data + "'"})
			if err == nil || !strings.Contains(out, "could not delete all of the directory that was at "+data+";") ||
				!strings.Contains(out, "left "+data+" alone: it changed while this ran") || strings.Contains(out, "could not delete all of "+data) {
				t.Errorf("%v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(theirs, "instance-id")); err != nil {
				t.Errorf("the other instance was touched: %v", err)
			}
		})
	}
}

// TestUnsafeWipeFollowsSymlink (#178): the check against wiping /, $HOME, a
// parent of it or a directory that is not Ratchet's is made on the directory a
// link leads to. The runs decline the prompt, so that a broken check fails
// this test and still deletes nothing.
func TestUnsafeWipeFollowsSymlink(t *testing.T) {
	const homeWhy, foreignWhy = "it is / or your home directory or one of its parents", "does not look like a Ratchet data dir"
	for _, script := range []string{"destroy", "reset", "clean"} {
		for name, why := range map[string]string{"/": homeWhy, "home": homeWhy, "parent of home": homeWhy, "not Ratchet's": foreignWhy, "Ratchet's": ""} {
			for _, slash := range []string{"", "/", "//"} {
				t.Run(script+slash+" "+name, func(t *testing.T) {
					top := t.TempDir()
					home, other := filepath.Join(top, "home"), filepath.Join(t.TempDir(), "other")
					for _, d := range []string{home, other} {
						if err := os.Mkdir(d, 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(d, "keep"), nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					target := map[string]string{"/": "/", "home": home, "parent of home": top, "not Ratchet's": other, "Ratchet's": other}[name]
					// With an instance id only the path itself gives it away.
					if name != "/" && name != "not Ratchet's" {
						if err := os.WriteFile(filepath.Join(target, "instance-id"), []byte("inst-a\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					link := filepath.Join(t.TempDir(), "link")
					if err := os.Symlink(target, link); err != nil {
						t.Fatal(err)
					}
					_, out, err := wipeRun(t, script, link+slash, cleanRun{home: home, stdin: "n\n"})
					refused := strings.Contains(out, "refusing to wipe "+link+" ("+target+"): ") && strings.Contains(out, why)
					if err == nil || refused != (why != "") || strings.Contains(out, "Canceled.") != (why == "") {
						t.Errorf("want refusal %q: %v\n%s", why, err, out)
					}
				})
			}
		}
	}
}

// TestUnsafeWipeDoubleSlash (#178): pwd keeps the second slash of a path that
// starts with two; /, $HOME and its parent are recognised all the same. The
// runs decline the prompt, as above.
func TestUnsafeWipeDoubleSlash(t *testing.T) {
	for _, script := range []string{"destroy", "reset", "clean"} {
		for _, name := range []string{"root", "root, three", "home", "parent of home"} {
			t.Run(script+" "+name, func(t *testing.T) {
				top := t.TempDir()
				home := filepath.Join(top, "home")
				for _, d := range []string{top, home} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(d, "instance-id"), []byte("inst-a\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				given := map[string]string{"root": "//", "root, three": "///", "home": "/" + home, "parent of home": "/" + top}[name]
				_, out, err := wipeRun(t, script, given, cleanRun{home: home, stdin: "n\n"})
				if err == nil || !strings.Contains(out, "it is / or your home directory or one of its parents") || strings.Contains(out, "Canceled.") {
					t.Errorf("not refused: %v\n%s", err, out)
				}
			})
		}
	}
}

// TestProtectionStopsTeardown (#178): RATCHET_INSTANCE_PROTECTION stops
// destroy and reset on both runtimes, whatever --force says, before anything
// is removed or asked.
func TestProtectionStopsTeardown(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		for _, args := range [][]string{{"destroy"}, {"reset"}, {"destroy", "--force"}, {"reset", "--force"}} {
			t.Run(runtime+" "+strings.Join(args, " "), func(t *testing.T) {
				o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{args: args[1:], resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}}})
				idFile := strings.TrimPrefix(o.env[len(o.env)-1], "STUB_ID_FILE=")
				removed, _, out, err := deployRun(t, o, envFile+"RATCHET_INSTANCE_PROTECTION=true\n", args[0])
				if err == nil || len(removed) != 0 || !strings.Contains(out, "refusing to modify protected instance") || strings.Contains(out, "[y/N]") {
					t.Errorf("not stopped: %v, removed %v\n%s", err, removed, out)
				}
				if _, err := os.Stat(idFile); err != nil {
					t.Errorf("data touched: %v", err)
				}
			})
		}
	}
}

// TestDestroyKeepsCachesOfUninstalledStack (#178): the model caches have fixed
// names. A destroy of a trial instance keeps them while the default data
// directory holds another instance (uninstalled, data kept); destroying that
// one, or an instance with none there, removes them.
func TestDestroyKeepsCachesOfUninstalledStack(t *testing.T) {
	caches := []string{"volume ratchet-phonon-cache", "volume ratchet-hf-cache"}
	for _, tc := range []string{"trial", "default itself", "no default"} {
		t.Run(tc, func(t *testing.T) {
			home := t.TempDir()
			data := instance(t, "inst-a", nil)
			def := filepath.Join(home, ".local/share/ratchet-podman/data")
			if tc != "no default" {
				if err := os.MkdirAll(filepath.Dir(def), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(instance(t, "inst-real", nil), def); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "default itself" {
				data = def
			}
			removed, _, out, err := deployRun(t, cleanRun{
				home: home, resources: []res{{"volume", "ratchet-phonon-cache", ""}, {"volume", "ratchet-hf-cache", ""}, {"network", "ratchet-net", ""}},
			}, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+data+"\n", "destroy")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			want := []string{"network ratchet-net"}
			if tc != "trial" {
				want = append(want, caches...)
			}
			expectSet(t, "removed", removed, want...)
			if strings.Contains(out, "keeping the model caches") != (tc == "trial") {
				t.Errorf("note:\n%s", out)
			}
		})
	}
}

// TestComposeRefusesOtherOrigin (#178): Compose finds a stack by its project
// name alone, so destroy and reset refuse, removing nothing, when the one they
// found was deployed from another directory or serves another host than .env
// says; --force goes ahead. Without the directory label the host decides, and
// containers with neither are refused too; without any they warn and go on.
func TestComposeRefusesOtherOrigin(t *testing.T) {
	const here, ours = "HERE", "HostSNI(`trial.example.com`)"
	const dirNote, hostNote = "this checkout: ratchet-ratchet-1 (/srv/real/deploy)", "ratchet-ratchet-edge-1 serves HostSNI(`real.example.com`"
	const noLabel = "this checkout: ratchet-ratchet-1 (origin unknown), ratchet-ratchet-edge-1 (origin unknown)"
	for name, tc := range map[string]struct {
		dir, rule string
		notes     []string // of the mismatches; none: goes ahead
		unknown   bool
	}{
		"same":                {dir: here, rule: ours},
		"same, several hosts": {dir: here, rule: "HostSNI(`x.example.com`) || HostSNI(`Trial.example.com`)"},
		"same, one call":      {dir: here, rule: "HostSNI(`x.example.com`, `Trial.example.com`,`y.example.com`)"},
		"same, second call":   {dir: here, rule: "(HostSNI(`x.example.com`,`y.example.com`) || HostSNI(\"trial.example.com\")) && ClientIP(`10.0.0.1`)"},
		"others, one call":    {dir: here, rule: "HostSNI(`real.example.com`, `x.trial.example.com`, `trial.example.com.org`)", notes: []string{hostNote}},
		"not a HostSNI":       {dir: here, rule: "HostSNI(`real.example.com`) && ALPN(`trial.example.com`)", notes: []string{hostNote}},
		"negated":             {dir: here, rule: "HostSNI(`real.example.com`) && ! HostSNI(`trial.example.com`)", notes: []string{hostNote}},
		"other dir":           {dir: "/srv/real/deploy", rule: ours, notes: []string{dirNote}},
		"other host":          {dir: here, rule: "HostSNI(`real.example.com`)", notes: []string{hostNote}},
		"both":                {dir: "/srv/real/deploy", rule: "HostSNI(`real.example.com`)", notes: []string{dirNote, hostNote}},
		"no dir label, same":  {rule: ours},
		"no dir label, other": {rule: "HostSNI(`real.example.com`)", notes: []string{hostNote}},
		"no host, other dir":  {dir: "/srv/real/deploy", notes: []string{dirNote}},
		"neither known":       {notes: []string{noLabel}},
		"not installed":       {unknown: true},
	} {
		for _, args := range [][]string{{"destroy"}, {"reset"}, {"destroy", "--force"}, {"reset", "--force"}} {
			t.Run(strings.Join(args, " ")+" "+name, func(t *testing.T) {
				o, envFile := destroyRun(t, "compose", "inst-a", cleanRun{
					resources: []res{{"container", "ratchet-ratchet-1", ""}, {"container", "ratchet-ratchet-edge-1", ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
					labels:    map[string]string{},
				})
				o.args = args[1:]
				dir := tc.dir
				if dir == here {
					dir = composeDirHere
				}
				svc := "com.docker.compose.project=ratchet\ncom.docker.compose.service="
				o.labels["ratchet-ratchet-1"] = svc + "ratchet\n"
				if dir != "" {
					o.labels["ratchet-ratchet-1"] += "com.docker.compose.project.working_dir=" + dir + "\n"
				}
				o.labels["ratchet-ratchet-edge-1"] = svc + "ratchet-edge\n"
				if tc.rule != "" {
					o.labels["ratchet-ratchet-edge-1"] += "traefik.tcp.routers.ratchet.rule=" + tc.rule + "\n"
				}
				if tc.unknown {
					o.resources = o.resources[2:]
				}
				removed, _, out, err := deployRun(t, o, envFile+"RATCHET_TRAEFIK_HOST=trial.example.com\n", args[0])
				force := len(args) > 1
				refused := len(tc.notes) > 0 && !force
				if (err != nil) != refused || (len(removed) == 0) != refused || strings.Contains(out, "Refusing to "+args[0]) != refused {
					t.Errorf("refused want %v: err %v, removed %v\n%s", refused, err, removed, out)
				}
				for _, n := range []string{dirNote, hostNote, noLabel} {
					want := false
					for _, w := range tc.notes {
						want = want || w == n
					}
					if strings.Contains(out, n) != want {
						t.Errorf("note %q, want %v:\n%s", n, want, out)
					}
				}
				if strings.Contains(out, "--force: going ahead") != (len(tc.notes) > 0 && force) {
					t.Errorf("--force note:\n%s", out)
				}
				if strings.Contains(out, "warning: cannot tell where the ratchet stack") != tc.unknown {
					t.Errorf("unknown origin warning, want %v:\n%s", tc.unknown, out)
				}
			})
		}
	}
}

// TestComposeRefusalNamesEveryReason (#178): --force waives every reason to
// refuse, so a refusal names them all, a stack that could be another
// instance's first, whatever else cannot be read or listed; --force prints the
// same above the prompt. It does not waive a malformed instance id.
func TestComposeRefusalNamesEveryReason(t *testing.T) {
	const origin = "THE ratchet STACK COULD BE ANOTHER INSTANCE'S, and all its data would be deleted: containers not known to come from this checkout: ratchet-ratchet-1 (/srv/real/deploy); this checkout is "
	for name, tc := range map[string]struct {
		env    string
		id     string
		copied bool // a second volume with the ratchet-data labels
		why    []string
		never  bool // --force does not help
	}{
		"networks unlisted": {env: "STUB_LS_FAIL=network", why: []string{"cannot list this instance's networks"}},
		"images unlisted":   {env: "STUB_LS_FAIL=image", why: []string{"cannot list this instance's images"}},
		"volume unreadable": {env: "STUB_RUN_FAIL=1", why: []string{"cannot read the instance id and database"}},
		"volumes unlisted":  {env: "STUB_VOLUME_LS_FAIL=1", why: []string{"cannot list the ratchet project's volumes"}},
		"two volumes":       {copied: true, why: []string{"2 volumes carry the ratchet project's ratchet-data labels"}},
		"malformed id":      {id: "bad id", why: []string{"malformed instance id 'bad id'"}, never: true},
		"origin alone":      {},
	} {
		for _, action := range []string{"destroy", "reset"} {
			for _, force := range []bool{false, true} {
				t.Run(action+" "+name+map[bool]string{true: " --force"}[force], func(t *testing.T) {
					o, envFile := destroyRun(t, "compose", "inst-real", cleanRun{
						resources: []res{{"container", "ratchet-ratchet-1", ""}, {"container", "ratchet-pod-real-1", "inst-real"}},
						labels: map[string]string{"ratchet-ratchet-1": "com.docker.compose.project=ratchet\ncom.docker.compose.service=ratchet\n" +
							"com.docker.compose.project.working_dir=/srv/real/deploy\n"},
					})
					if tc.id != "" {
						if err := os.WriteFile(filepath.Join(o.stubData, "instance-id"), []byte(tc.id), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if tc.copied {
						o.resources = append(o.resources, res{"volume", "copy_ratchet-data", ""})
						o.labels["copy_ratchet-data"] = o.labels["ratchet_ratchet-data"]
					}
					if tc.env != "" {
						o.env = append(o.env, tc.env)
					}
					if force {
						o.args = []string{"--force"}
					}
					o.stdin = "n\n"
					removed, _, out, err := deployRun(t, o, envFile, action)
					if err == nil || len(removed) != 0 {
						t.Fatalf("err %v, removed %v\n%s", err, removed, out)
					}
					refused := !force || tc.never
					list, prefix, end := out, "  warning: ", "--force: going ahead"
					if refused {
						_, list, _ = strings.Cut(out, "Refusing to "+action+"; nothing was removed. Reasons:\n")
						prefix, end = "  * ", "pass --force to go ahead in spite of every reason"
					}
					if tc.never {
						end = "--force does not get past a malformed instance id"
					}
					list, _, ended := strings.Cut(list, end)
					first, rest, _ := strings.Cut(list, prefix+origin)
					if refused && first != "" || strings.Contains(first, "warning: cannot") || !strings.Contains(list, prefix+origin) || !ended {
						t.Errorf("the other origin is not named first:\n%s", out)
					}
					for _, w := range tc.why {
						if !strings.Contains(rest, prefix+w) {
							t.Errorf("not named: %q\n%s", w, out)
						}
					}
					if n := strings.Count(list, prefix); n != 1+len(tc.why) {
						t.Errorf("%d reasons, want %d:\n%s", n, 1+len(tc.why), out)
					}
					if strings.Contains(out, "[y/N]") == refused {
						t.Errorf("prompted, want %v:\n%s", !refused, out)
					}
				})
			}
		}
	}
}

// TestComposeUnknownOriginIsNamed (#178): when the engine fails to list or
// inspect the stack's containers, it could be another instance's: that is the
// first reason of a refusal, also the only one. A stack that is not installed
// is no reason by itself, but is named when there is another.
func TestComposeUnknownOriginIsNamed(t *testing.T) {
	const failed = "THE ratchet STACK COULD BE ANOTHER INSTANCE'S, and all its data would be deleted: "
	const why = "the engine failed to list or inspect its containers"
	const stray = "containers not known to come from this checkout: "
	const absent = "cannot tell where the ratchet stack was deployed from"
	const nets = "cannot list this instance's networks"
	stack, edge := res{"container", "ratchet-ratchet-1", ""}, res{"container", "ratchet-ratchet-edge-1", ""}
	bare, sidecar := res{"container", "ratchet-phonon-1", ""}, res{"container", "ratchet-transcribe-1", ""}
	for name, tc := range map[string]struct {
		env   []string
		stack []res
		first string // the first reason, "" for only a warning
		also  string
	}{
		"containers unlisted":              {[]string{"STUB_LS_FAIL=container"}, []res{stack, edge}, failed + why, "cannot list this instance's containers"},
		"label unreadable":                 {[]string{"STUB_INSPECT_FAIL=container ratchet-ratchet-1"}, []res{stack}, failed + why, ""},
		"inspect down":                     {[]string{"STUB_INSPECT_DOWN=container ratchet-ratchet-1"}, []res{stack}, failed + why, ""},
		"only the edge unreadable":         {[]string{"STUB_INSPECT_FAIL=container ratchet-ratchet-edge-1"}, []res{stack, edge}, failed + why, ""},
		"unreadable, networks unlisted":    {[]string{"STUB_INSPECT_FAIL=container ratchet-ratchet-1", "STUB_LS_FAIL=network"}, []res{stack}, failed + why, nets},
		"unreadable, edge is another's":    {[]string{"STUB_INSPECT_FAIL=container ratchet-ratchet-1", "OTHER_HOST=1"}, []res{stack, edge}, failed + "ratchet-ratchet-edge-1 serves HostSNI(`real.example.com`)", why},
		"no label at all":                  {nil, []res{bare}, failed + stray + "ratchet-phonon-1 (origin unknown)", ""},
		"no label, networks unlisted":      {[]string{"STUB_LS_FAIL=network"}, []res{bare}, failed + stray + "ratchet-phonon-1 (origin unknown)", nets},
		"a sidecar's label is another's":   {nil, []res{bare, sidecar}, failed + stray + "ratchet-transcribe-1 (/srv/real/deploy), ratchet-phonon-1 (origin unknown)", ""},
		"not installed":                    {nil, nil, "", ""},
		"not installed, networks unlisted": {[]string{"STUB_LS_FAIL=network"}, nil, absent, nets},
	} {
		for _, args := range [][]string{{"destroy"}, {"reset"}, {"destroy", "--force"}, {"reset", "--force"}} {
			t.Run(strings.Join(args, " ")+" "+name, func(t *testing.T) {
				o, envFile := destroyRun(t, "compose", "inst-real", cleanRun{
					resources: append([]res{{"container", "ratchet-pod-real-1", "inst-real"}}, tc.stack...),
				})
				host := "trial"
				if strings.Contains(strings.Join(tc.env, " "), "OTHER_HOST") {
					host = "real"
				}
				svc := "com.docker.compose.project=ratchet\ncom.docker.compose.service="
				o.labels["ratchet-ratchet-1"] = svc + "ratchet\ncom.docker.compose.project.working_dir=" + composeDirHere + "\n"
				o.labels["ratchet-ratchet-edge-1"] = svc + "ratchet-edge\ntraefik.tcp.routers.ratchet.rule=HostSNI(`" + host + ".example.com`)\n"
				o.labels["ratchet-phonon-1"] = svc + "phonon\n"
				o.labels["ratchet-transcribe-1"] = svc + "transcribe\ncom.docker.compose.project.working_dir=/srv/real/deploy\n"
				o.env, o.args, o.stdin = append(o.env, tc.env...), args[1:], "n\n"
				_, _, out, err := deployRun(t, o, envFile+"RATCHET_TRAEFIK_HOST=trial.example.com\n", args[0])
				refused := tc.first != "" && len(args) == 1
				if err == nil || strings.Contains(out, "[y/N]") == refused {
					t.Errorf("refused want %v: %v\n%s", refused, err, out)
				}
				want, prefix := tc.first, "  * "
				if !refused {
					prefix = "  warning: "
				}
				if want == "" {
					want = absent
				}
				_, list, _ := strings.Cut(out, prefix)
				if !strings.HasPrefix(list, want) || !strings.Contains(list, tc.also) {
					t.Errorf("want %q first, then %q:\n%s", want, tc.also, out)
				}
			})
		}
	}
}

// TestComposeLooksAtEveryContainer (#181): instances that share a project name
// can each have deployed part of a stack. Every container is looked at,
// whatever the listing order, and each that is not known to come from this
// checkout is named with its directory; --force prints the same.
func TestComposeLooksAtEveryContainer(t *testing.T) {
	const here, real, moved = composeDirHere, "/srv/real/deploy", "/old/place/deploy"
	const own, theirs = "ratchet.d.rymcg.tech", "real.example.com"
	type ctr struct{ name, dir, host string }
	const prefix = "THE ratchet STACK COULD BE ANOTHER INSTANCE'S, and all its data would be deleted: "
	const stray = prefix + "containers not known to come from this checkout: "
	for name, tc := range map[string]struct {
		ctrs []ctr
		want string // how the first reason starts, "" to go ahead
	}{
		"own":                        {[]ctr{{"docker-socket-proxy", here, ""}, {"phonon", here, ""}, {"ratchet", here, ""}, {"ratchet-edge", here, own}}, ""},
		"own, only the edge left":    {[]ctr{{"ratchet-edge", here, own}}, ""},
		"own, only a bare edge left": {[]ctr{{"ratchet-edge", "", own}}, ""},
		"own, only the proxy left":   {[]ctr{{"docker-socket-proxy", here, ""}}, ""},
		"own, ratchet and edge gone": {[]ctr{{"docker-socket-proxy", here, ""}, {"phonon", here, ""}}, ""},
		"own, no directories at all": {[]ctr{{"phonon", "", ""}, {"ratchet", "", ""}, {"ratchet-edge", "", own}}, ""},
		"sidecars, own listed first": {[]ctr{{"a", here, ""}, {"b", real, ""}}, stray + "ratchet-b-1 (" + real + "); this checkout is "},
		"sidecars, own listed last":  {[]ctr{{"a", real, ""}, {"b", here, ""}}, stray + "ratchet-a-1 (" + real + "); this checkout is "},
		"another's between own":      {[]ctr{{"a", here, ""}, {"b", real, ""}, {"c", here, ""}}, stray + "ratchet-b-1 (" + real + "); this checkout is "},
		"taken over, sidecar left":   {[]ctr{{"phonon", real, ""}, {"ratchet", here, ""}, {"ratchet-edge", here, own}}, stray + "ratchet-phonon-1 (" + real + "); this checkout is "},
		"taken over, bare sidecar":   {[]ctr{{"phonon", "", ""}, {"ratchet", here, ""}, {"ratchet-edge", here, own}}, stray + "ratchet-phonon-1 (origin unknown); this checkout is "},
		"another's and a bare one":   {[]ctr{{"phonon", "", ""}, {"ratchet", here, ""}, {"transcribe", real, ""}}, stray + "ratchet-transcribe-1 (" + real + "), ratchet-phonon-1 (origin unknown); this checkout is "},
		"moved checkout": {[]ctr{{"phonon", moved, ""}, {"ratchet", moved, ""}, {"ratchet-edge", moved, own}},
			stray + "ratchet-phonon-1 (" + moved + "), ratchet-ratchet-1 (" + moved + "), ratchet-ratchet-edge-1 (" + moved + "); this checkout is "},
		"second edge is another's": {[]ctr{{"ratchet-edge", here, own}, {"ratchet-edge2", here, theirs}}, prefix + "ratchet-ratchet-edge2-1 serves HostSNI(`" + theirs + "`), but "},
	} {
		for _, args := range [][]string{{"destroy"}, {"reset"}, {"destroy", "--force"}, {"reset", "--force"}} {
			t.Run(strings.Join(args, " ")+" "+name, func(t *testing.T) {
				o, envFile := destroyRun(t, "compose", "inst-a", cleanRun{args: args[1:], stdin: "n\n"})
				for _, c := range tc.ctrs {
					n := "ratchet-" + c.name + "-1"
					o.resources = append(o.resources, res{"container", n, ""})
					o.labels[n] = "com.docker.compose.project=ratchet\ncom.docker.compose.service=" + c.name + "\n"
					if c.dir != "" {
						o.labels[n] += "com.docker.compose.project.working_dir=" + c.dir + "\n"
					}
					if c.host != "" {
						o.labels[n] += "traefik.tcp.routers.ratchet.rule=HostSNI(`" + c.host + "`)\n"
					}
				}
				_, _, out, _ := deployRun(t, o, envFile, args[0])
				refused := tc.want != "" && len(args) == 1
				if strings.Contains(out, "[y/N]") == refused || strings.Contains(out, "Refusing to") != refused {
					t.Errorf("refused want %v:\n%s", refused, out)
				}
				if tc.want == "" {
					if strings.Contains(out, "warning") {
						t.Errorf("warned about an own stack:\n%s", out)
					}
					return
				}
				mark := "  * "
				if !refused {
					mark = "  warning: "
				}
				_, list, _ := strings.Cut(out, mark)
				list, _, _ = strings.Cut(list, "\n")
				if !strings.HasPrefix(list, tc.want) || !strings.Contains(list, "you moved the checkout or changed the host), --force goes ahead") {
					t.Errorf("want first %q:\n%s", tc.want, out)
				}
			})
		}
	}
}

// TestComposePromptNamesVolumes (#181): the confirmation names the project's
// volumes by its label, also one with a name of its own or added by an
// override, and no other project's; reset names the one it empties.
func TestComposePromptNamesVolumes(t *testing.T) {
	label := func(project, vol string) string {
		return "com.docker.compose.project=" + project + "\ncom.docker.compose.volume=" + vol + "\n"
	}
	usual := map[string]string{"ratchet_ratchet-data": label("ratchet", "ratchet-data"), "ratchet_ratchet-hf-cache": label("ratchet", "ratchet-hf-cache")}
	for name, tc := range map[string]struct {
		vols           map[string]string // name -> labels
		env            []string
		destroy, reset string
	}{
		"usual":       {usual, nil, "ratchet_ratchet-data, ratchet_ratchet-hf-cache", "ratchet_ratchet-data"},
		"own name":    {map[string]string{"mydata": label("ratchet", "ratchet-data"), "extra": label("ratchet", "extra"), "theirs": label("other", "ratchet-data")}, nil, "mydata, extra", "mydata"},
		"unlabelled":  {map[string]string{"ratchet_ratchet-data": ""}, nil, "ratchet_ratchet-data", "ratchet_ratchet-data"},
		"two of them": {map[string]string{"a": label("ratchet", "ratchet-data"), "b": label("ratchet", "ratchet-data")}, nil, "a, b", "a, b"},
		"none":        {nil, nil, "none found", "none found"},
		"unlisted":    {usual, []string{"STUB_VOLUME_LS_FAIL=1"}, "cannot be listed", "cannot be listed"},
	} {
		for action, want := range map[string]string{"destroy": "Volumes: " + tc.destroy, "reset": "Data volume: " + tc.reset} {
			t.Run(action+" "+name, func(t *testing.T) {
				o := cleanRun{stdin: "n\n", labels: map[string]string{}, env: tc.env, args: []string{"--force"}, stubData: instance(t, "inst-a", nil)}
				for v, l := range tc.vols {
					o.resources = append(o.resources, res{"volume", v, ""})
					o.labels[v] = l
				}
				_, _, out, _ := deployRun(t, o, "RATCHET_PROJECT_NAME=ratchet\n", action)
				if !strings.Contains(out, want+" [y/N]") {
					t.Errorf("want %q:\n%s", want, out)
				}
			})
		}
	}
}

// TestCleanSocketProxyAndControlNetwork (#178): the dev stack's socket proxy
// and its network go with this checkout's own ratchet container, and stay when
// that is another's, missing or unreadable, or when they are production's.
func TestCleanSocketProxyAndControlNetwork(t *testing.T) {
	const proxy, control = "container ratchet-socket-proxy", "network ratchet-control"
	for name, tc := range map[string]struct {
		o    cleanRun
		gone bool // no ratchet container
		want []string
		note string
	}{
		"own":                             {want: []string{"container ratchet", proxy, control}},
		"own beside installed production": {o: cleanRun{home: "PROD"}, want: []string{"container ratchet", proxy}, note: "keeping network ratchet-control: the production"},
		"other's":                         {o: cleanRun{mounts: map[string]string{"ratchet": "/elsewhere/data"}}, note: "keeping container ratchet-socket-proxy: without this checkout's"},
		"no ratchet":                      {gone: true, note: "by hand: podman rm -f ratchet-socket-proxy"},
		"ratchet mount unreadable":        {o: cleanRun{env: []string{"STUB_MOUNT_FAIL=1"}}, note: "left container ratchet:"},
		"proxy unreadable":                {o: cleanRun{env: []string{"STUB_INSPECT_FAIL=" + proxy}}, want: []string{"container ratchet"}, note: "left " + proxy + ":"},
		"proxy is production's": {o: cleanRun{labels: map[string]string{"ratchet-socket-proxy": "PODMAN_SYSTEMD_UNIT=ratchet-socket-proxy.service\n"}},
			want: []string{"container ratchet"}, note: "keeping container ratchet-socket-proxy: it is the production"},
	} {
		for _, arg := range []string{"--yes", "--keep-data"} {
			t.Run(name+" "+arg, func(t *testing.T) {
				o := tc.o
				if o.home == "PROD" {
					o.home = installUnit(t, "Volume=/other:/data")
				}
				o.resources = []res{{"container", "ratchet-socket-proxy", ""}, {"network", "ratchet-control", ""}}
				if !tc.gone {
					o.resources = append(o.resources, res{"container", "ratchet", ""})
				}
				o.tools, o.dataDir, o.args = baseTools, instance(t, "inst-a", nil), []string{arg}
				removed, _, out, err := runCleanWith(t, o)
				expectSet(t, "removed", removed, tc.want...)
				if name == "ratchet mount unreadable" && arg == "--yes" {
					if err == nil || !strings.Contains(out, wipeRefused) {
						t.Errorf("full wipe not refused: %v\n%s", err, out)
					}
					return
				}
				if !strings.Contains(out, tc.note) || (err != nil) != strings.HasPrefix(tc.note, "left ") {
					t.Errorf("err %v, want note %q\n%s", err, tc.note, out)
				}
			})
		}
	}
}
