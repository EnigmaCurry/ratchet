package podman_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installUnit writes a ratchet.container Quadlet unit with the given Volume
// line under a fresh home directory, which it returns.
func installUnit(t *testing.T, volumeLine string) string {
	t.Helper()
	home := t.TempDir()
	units := filepath.Join(home, ".config/containers/systemd")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(units, "ratchet.container"), []byte("[Container]\n"+volumeLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// twoInstances is what an engine shared by instances mine and other holds:
// Pod resources and extra-packages images of each, an unlabelled image from
// before the label, and an image that only inherited mine's label.
func twoInstances(mine, other string) []res {
	return []res{
		{"container", "ratchet-pod-a-1", mine}, {"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
		{"image", "ratchet-pod-img-a-1:latest", mine}, {"image", "ratchet-pod-img-a-2:latest", mine},
		{"container", "ratchet-pod-b-1", other}, {"network", "ratchet-net-b-1", other}, {"volume", "ratchet-ws-b-1", other},
		{"image", "ratchet-pod-img-b-1:latest", other},
		{"image", "ratchet-pod-img-old:latest", ""},
		{"image", "someapp:latest", mine}, {"image", "ratchet:latest", ""},
	}
}

var (
	mineRemoved = []string{
		"container ratchet-pod-a-1", "network ratchet-net-a-1", "volume ratchet-ws-a-1",
		"image ratchet-pod-img-a-1:latest", "image ratchet-pod-img-a-2:latest",
	}
	othersKept = []string{
		"container ratchet-pod-b-1", "network ratchet-net-b-1", "volume ratchet-ws-b-1",
		"image ratchet-pod-img-b-1:latest", "image ratchet-pod-img-old:latest",
		"image someapp:latest", "image ratchet:latest",
	}
)

// destroyRun returns the run and env file that destroy the instance id on
// runtime; id "" is an instance whose data (and so its id) is gone. The stub
// then refuses to remove an image once the instance id is wiped.
func destroyRun(t *testing.T, runtime, id string, o cleanRun) (cleanRun, string) {
	t.Helper()
	if runtime == "podman" {
		data := filepath.Join(t.TempDir(), "gone")
		if id != "" {
			data = instance(t, id, nil)
			o.env = append(o.env, "STUB_ID_FILE="+filepath.Join(data, "instance-id"))
		}
		return o, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + data + "\n"
	}
	if id != "" {
		o.stubData = instance(t, id, nil)
		o.env = append(o.env, "STUB_ID_FILE="+filepath.Join(o.stubData, "instance-id"))
		o = withDataVolume(o, "ratchet")
	}
	return o, "RATCHET_PROJECT_NAME=ratchet\n"
}

// imageRef is how runtime's engine lists the image name.
func imageRef(runtime, name string) string {
	if runtime == "podman" {
		return "docker.io/library/" + name
	}
	return name
}

// TestDeployDestroySharedEngine (#175): on an engine shared by two instances
// destroy removes this instance's labelled resources, images included, and
// leaves the other's and the unlabelled image, which it names in a hint.
func TestDeployDestroySharedEngine(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-ab"),
				uses:      map[string][]string{"ratchet-pod-a-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, kept, out, err := deployRun(t, o, envFile, "destroy")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			want := othersKept
			if runtime == "compose" {
				want = append([]string{"volume ratchet_ratchet-data"}, want...) // compose down -v is stubbed
			}
			expectSet(t, "removed", removed, mineRemoved...)
			expectSet(t, "kept", kept, want...)
			if !strings.Contains(out, "keeping unlabelled images") || !strings.Contains(out, "image rm "+imageRef(runtime, "ratchet-pod-img-old:latest")+"\n") {
				t.Errorf("no hint for the unlabelled image:\n%s", out)
			}
			if !strings.Contains(out, "  image     "+imageRef(runtime, "ratchet-pod-img-a-1:latest")+"\n") {
				t.Errorf("image not listed before the confirmation:\n%s", out)
			}
			if strings.Contains(out, "ratchet-pod-img-b-1") {
				t.Errorf("another instance's image is named:\n%s", out)
			}
		})
	}
}

// TestDeployDestroyUnknownID (#175): without an instance id destroy removes
// no Pod resource or image, and says how to do it by hand; a
// RATCHET_INSTANCE_ID in the (shared) env file is mentioned, not selected by.
func TestDeployDestroyUnknownID(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		for _, envID := range []string{"", "inst-a"} {
			t.Run(runtime+" env="+envID, func(t *testing.T) {
				res := twoInstances("inst-a", "inst-ab")
				o, envFile := destroyRun(t, runtime, "", cleanRun{resources: res})
				if envID != "" {
					envFile += "RATCHET_INSTANCE_ID=" + envID + "\n"
				}
				removed, kept, out, err := deployRun(t, o, envFile, "destroy")
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if len(removed) != 0 || len(kept) != len(res) {
					t.Errorf("removed %v, kept %v", removed, kept)
				}
				if !strings.Contains(out, "no instance id: skipping labelled Pod resources") || !strings.Contains(out, "--filter label=ratchet.instance=ID") {
					t.Errorf("no by-hand hint:\n%s", out)
				}
				if strings.Contains(out, "RATCHET_INSTANCE_ID, inst-a") != (envID != "") {
					t.Errorf("env id %q in the hint:\n%s", envID, out)
				}
			})
		}
	}
}

// TestDeployResetRemovesImages (#175): reset wipes the instance id, so it
// removes this instance's labelled images first (a later destroy would take
// them for another instance's), names one the engine refuses, and with no id
// removes nothing.
func TestDeployResetRemovesImages(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-ab"),
				uses:      map[string][]string{"ratchet-pod-a-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, _, out, err := deployRun(t, o, envFile, "reset")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			expectSet(t, "removed", removed, mineRemoved...)
			if !strings.Contains(out, "image rm "+imageRef(runtime, "ratchet-pod-img-old:latest")+"\n") ||
				!strings.Contains(out, "  image     "+imageRef(runtime, "ratchet-pod-img-a-1:latest")+"\n") {
				t.Errorf("unlabelled hint or listing missing:\n%s", out)
			}

			o, envFile = destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-ab"),
				uses:      map[string][]string{"ratchet-pod-b-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, _, out, err = deployRun(t, o, envFile, "reset")
			if err == nil || !strings.Contains(out, "Instance id: inst-a\n") || set(removed)["image ratchet-pod-img-a-1:latest"] || !set(removed)["image ratchet-pod-img-a-2:latest"] ||
				!strings.Contains(out, "could not remove image "+imageRef(runtime, "ratchet-pod-img-a-1:latest")) {
				t.Errorf("image in use: %v, removed %v\n%s", err, removed, out)
			}

			o, envFile = destroyRun(t, runtime, "", cleanRun{
				resources: twoInstances("inst-a", "inst-ab"), stubData: t.TempDir()})
			removed, _, out, err = deployRun(t, o, envFile, "reset")
			if err != nil || len(removed) != 0 || !strings.Contains(out, "--filter label=ratchet.instance=ID") {
				t.Errorf("unknown id: %v, removed %v\n%s", err, removed, out)
			}
		})
	}
}

// TestCleanRemovesImages (#175): the dev stack's full wipe removes its
// labelled images before the instance id goes; --keep-data keeps both; with
// no id nothing is removed.
func TestCleanRemovesImages(t *testing.T) {
	inUse := map[string][]string{"ratchet-pod-b-1": {"ratchet-pod-img-a-2:latest"}}
	run := func(id string, uses map[string][]string, arg string) ([]string, string) {
		t.Helper()
		data := t.TempDir()
		var env []string
		if id != "" {
			data = instance(t, id, nil)
			env = []string{"STUB_ID_FILE=" + filepath.Join(data, "instance-id")}
		}
		removed, _, out, err := runCleanWith(t, cleanRun{
			resources: twoInstances("inst-a", "inst-ab"), uses: uses, tools: baseTools, dataDir: data, args: []string{arg}, env: env})
		if (err != nil) != (uses != nil) {
			t.Fatalf("%v\n%s", err, out)
		}
		return removed, out
	}
	removed, out := run("inst-a", nil, "--yes")
	expectSet(t, "full wipe removed", removed, mineRemoved...)
	if !strings.Contains(out, "podman image rm docker.io/library/ratchet-pod-img-old:latest\n") {
		t.Errorf("no hint for the unlabelled image:\n%s", out)
	}
	removed, out = run("inst-a", inUse, "--yes")
	expectSet(t, "image in use, removed", removed, mineRemoved[:4]...)
	if !strings.Contains(out, "could not remove image docker.io/library/ratchet-pod-img-a-2:latest") {
		t.Errorf("in-use image not named:\n%s", out)
	}
	removed, _ = run("inst-a", nil, "--keep-data")
	expectSet(t, "--keep-data removed", removed, mineRemoved[:2]...)
	removed, _ = run("", nil, "--yes")
	expectSet(t, "unknown id removed", removed)
}

// TestDeployLeftovers (#175): one resource that cannot be removed does not
// keep the rest of a destroy or reset from going on; the script then fails,
// naming the instance id and what is left.
func TestDeployLeftovers(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		for _, action := range []string{"destroy", "reset"} {
			for _, left := range []string{
				"container ratchet-pod-a-1", "network ratchet-net-a-1", "volume ratchet-ws-a-1", "image ratchet-pod-img-a-1:latest",
			} {
				t.Run(runtime+" "+action+" "+left, func(t *testing.T) {
					o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
						resources: twoInstances("inst-a", "inst-ab"), env: []string{"STUB_RM_FAIL=" + left}})
					removed, _, out, err := deployRun(t, o, envFile, action)
					var want []string
					for _, m := range mineRemoved {
						if m != left {
							want = append(want, m)
						}
					}
					expectSet(t, "removed", removed, want...)
					kind, name, _ := strings.Cut(left, " ")
					if kind == "image" {
						name = imageRef(runtime, name)
					}
					if err == nil || !strings.Contains(out, "could not remove "+kind+" "+name+"; by hand: ") ||
						!strings.Contains(out, "Instance id: inst-a\n") || strings.Contains(out, "complete.") {
						t.Errorf("leftover not reported: %v\n%s", err, out)
					}
				})
			}
		}
	}
}

// TestWipeFailureStillReports (#175): when the data itself cannot be deleted,
// the summary still names the instance id and every leftover.
func TestWipeFailureStillReports(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	// lock puts a file that cannot be deleted into the data dir.
	lock := func(t *testing.T, data string) {
		t.Helper()
		dir := filepath.Join(data, "locked")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	check := func(t *testing.T, out string, err error, data string) {
		t.Helper()
		_, summary, _ := strings.Cut(out, "could not remove volume ratchet-ws-a-1; by hand: ")
		if err == nil || !strings.Contains(out, "Instance id: inst-a\n") || !strings.Contains(summary, "could not delete all of "+data) {
			t.Errorf("not reported: %v\n%s", err, out)
		}
	}
	run := cleanRun{resources: twoInstances("inst-a", "inst-ab"), env: []string{"STUB_RM_FAIL=volume ratchet-ws-a-1"}}
	for _, action := range []string{"destroy", "reset"} {
		t.Run("podman "+action, func(t *testing.T) {
			data := instance(t, "inst-a", nil)
			lock(t, data)
			_, _, out, err := deployRun(t, run, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+data+"\n", action)
			check(t, out, err, data)
		})
	}
	t.Run("compose reset", func(t *testing.T) {
		o, envFile := destroyRun(t, "compose", "inst-a", run)
		o.env = append(o.env, "STUB_WIPE_FAIL=1")
		_, _, out, err := deployRun(t, o, envFile, "reset")
		check(t, out, err, "the ratchet-data volume")
	})
	for _, prod := range []bool{false, true} {
		name := "clean"
		if prod {
			name = "clean beside production"
		}
		t.Run(name, func(t *testing.T) {
			o := run
			o.tools, o.dataDir, o.args = baseTools, instance(t, "inst-a", nil), []string{"--yes"}
			if prod {
				o.home = installUnit(t, "Volume=/other:/data")
			}
			lock(t, o.dataDir)
			_, _, out, err := runCleanWith(t, o)
			check(t, out, err, o.dataDir)
		})
	}
}

// TestUnknownOwnerIsLeft (#175): when the engine cannot say whose a resource
// is, it is kept and named as left, never taken for an unlabelled or unused
// one: a labelled image, resources with a name this instance's database also
// derives, and an unlabelled volume whose users cannot be listed.
func TestUnknownOwnerIsLeft(t *testing.T) {
	owned := key("owned", "p1")
	for _, tc := range []struct{ env, left string }{
		{"STUB_INSPECT_FAIL=image ratchet-pod-img-a-1:latest", "image ratchet-pod-img-a-1:latest"},
		{"STUB_INSPECT_FAIL=container ratchet-pod-" + owned, "container ratchet-pod-" + owned},
		{"STUB_INSPECT_FAIL=network ratchet-net-" + owned, "network ratchet-net-" + owned},
		{"STUB_INSPECT_FAIL=volume ratchet-ws-" + owned, "volume ratchet-ws-" + owned},
		{"STUB_USERS_FAIL=1", "volume ratchet-ws-" + owned},
		{"STUB_LS_FAIL=container", "volume ratchet-ws-" + owned}, // with --force
	} {
		for _, script := range []string{"compose destroy", "compose reset", "podman destroy", "podman reset", "clean"} {
			force := strings.HasPrefix(tc.env, "STUB_LS_FAIL")
			if force && script == "clean" {
				continue // refuses, and has no --force
			}
			t.Run(tc.env+" "+script, func(t *testing.T) {
				data := instance(t, "inst-a", [][3]string{{"p1", "u", "owned"}})
				other := ""
				if strings.HasPrefix(tc.env, "STUB_INSPECT_FAIL") {
					other = "inst-ab"
				}
				o := cleanRun{
					resources: append(twoInstances("inst-a", "inst-ab"),
						res{"container", "ratchet-pod-" + owned, other}, res{"network", "ratchet-net-" + owned, other}, res{"volume", "ratchet-ws-" + owned, other}),
					env: []string{tc.env},
				}
				var removed []string
				var out string
				var err error
				runtime, action, _ := strings.Cut(script, " ")
				if force {
					o.args = []string{"--force"}
				}
				switch runtime {
				case "clean":
					o.tools, o.dataDir, o.args = append(baseTools, "sqlite3"), data, []string{"--yes"}
					removed, _, out, err = runCleanWith(t, o)
				case "podman":
					removed, _, out, err = deployRun(t, o, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+data+"\n", action)
				default:
					o.stubData = data
					removed, _, out, err = deployRun(t, withDataVolume(o, "ratchet"), "RATCHET_PROJECT_NAME=ratchet\n", action)
				}
				kind, name, _ := strings.Cut(tc.left, " ")
				if kind == "image" {
					if runtime == "clean" {
						runtime = "podman"
					}
					name = imageRef(runtime, name)
				}
				if err == nil || set(removed)[tc.left] || !strings.Contains(out, "  left "+kind+" "+name+": could not tell whose it is") {
					t.Errorf("err %v, removed %v\n%s", err, removed, out)
				}
				if !set(removed)["volume ratchet-ws-a-1"] {
					t.Errorf("the rest was not removed: %v\n%s", removed, out)
				}
			})
		}
	}
}

// TestDeployDestroyImageInUse: an image another container still uses is
// refused by the engine (removal is unforced) and named.
func TestDeployDestroyImageInUse(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
				resources: twoInstances("inst-a", "inst-ab"),
				uses:      map[string][]string{"ratchet-pod-b-1": {"ratchet-pod-img-a-1:latest"}},
			})
			removed, _, out, err := deployRun(t, o, envFile, "destroy")
			if r := set(removed); r["image ratchet-pod-img-a-1:latest"] || !r["image ratchet-pod-img-a-2:latest"] {
				t.Errorf("removed %v", removed)
			}
			if err == nil || !strings.Contains(out, "could not remove image "+imageRef(runtime, "ratchet-pod-img-a-1:latest")) {
				t.Errorf("in-use image not named: %v\n%s", err, out)
			}
		})
	}
}

// TestListingFailureKeepsID (#175): when the engine cannot list one kind of
// the instance's resources, destroy, reset and the dev clean stop before
// removing anything, the instance id above all, and print the id with the
// commands to look by hand; destroy --force goes ahead, printing the same.
func TestListingFailureKeepsID(t *testing.T) {
	idFile := func(o cleanRun) string {
		return strings.TrimPrefix(o.env[len(o.env)-1], "STUB_ID_FILE=")
	}
	const byHand = "image ls --filter label=ratchet.instance=inst-a\n"
	for _, kind := range []string{"container", "network", "volume", "image"} {
		fail := cleanRun{resources: twoInstances("inst-a", "inst-ab"), env: []string{"STUB_LS_FAIL=" + kind}}
		for _, runtime := range []string{"compose", "podman"} {
			if runtime == "compose" && kind == "volume" {
				continue // refused earlier: TestDeployComposeRefusesUnreadableVolume
			}
			for _, action := range []string{"destroy", "reset"} {
				t.Run(kind+" "+runtime+" "+action, func(t *testing.T) {
					o, envFile := destroyRun(t, runtime, "inst-a", fail)
					removed, _, out, err := deployRun(t, o, envFile, action)
					if err == nil || len(removed) != 0 || !strings.Contains(out, "cannot list this instance's "+kind+"s") || !strings.Contains(strings.ToLower(out), "refusing to "+action) || !strings.Contains(out, byHand) {
						t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
					}
					if _, err := os.Stat(idFile(o)); err != nil {
						t.Errorf("instance id wiped: %v", err)
					}
				})
			}
			t.Run(kind+" "+runtime+" --force", func(t *testing.T) {
				o, envFile := destroyRun(t, runtime, "inst-a", fail)
				o.args = []string{"--force"}
				removed, _, out, err := deployRun(t, o, envFile, "destroy")
				if err != nil || len(removed) == 0 || !strings.Contains(out, "cannot list this instance's "+kind+"s") || !strings.Contains(out, "--force: going ahead") || !strings.Contains(out, byHand) {
					t.Errorf("--force: %v, removed %v\n%s", err, removed, out)
				}
			})
		}
		t.Run(kind+" clean", func(t *testing.T) {
			data := instance(t, "inst-a", nil)
			removed, _, out, err := runCleanWith(t, cleanRun{
				resources: fail.resources, env: fail.env, tools: baseTools, dataDir: data, args: []string{"--yes"}})
			if err == nil || len(removed) != 0 || !strings.Contains(out, byHand) {
				t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
			}
			if _, err := os.Stat(filepath.Join(data, "instance-id")); err != nil {
				t.Errorf("instance id wiped: %v", err)
			}
		})
	}
}

// TestDeployImageRegistries: the images are recognised under any registry or
// path the engine lists them under.
func TestDeployImageRegistries(t *testing.T) {
	for _, prefix := range []string{"", "localhost/", "docker.io/library/", "localhost:5000/team/"} {
		for _, runtime := range []string{"compose", "podman"} {
			t.Run(runtime+" "+prefix, func(t *testing.T) {
				o, envFile := destroyRun(t, runtime, "inst-a", cleanRun{
					resources: twoInstances("inst-a", "inst-ab"), env: []string{"STUB_PREFIX=" + prefix}})
				removed, _, out, err := deployRun(t, o, envFile, "destroy")
				if err != nil || !strings.Contains(out, "image rm "+prefix+"ratchet-pod-img-old:latest\n") {
					t.Fatalf("%v\n%s", err, out)
				}
				expectSet(t, "removed", removed, mineRemoved...)
			})
		}
	}
}

// TestDeployPodmanRefusesOtherQuadletStack (#175): the Quadlet unit names are
// fixed, so an env file for a trial instance must not stop and remove the
// units of the stack that is really installed, with another data dir or one
// that cannot be told. Its own data dir is recognised however it is spelled.
func TestDeployPodmanRefusesOtherQuadletStack(t *testing.T) {
	const other = "it is another instance's; refusing to "
	for name, tc := range map[string]struct {
		volume  string // the unit's Volume line, DATA being this instance's dir; "" for no unit
		dataDir string // RATCHET_PODMAN_DATA_DIR, likewise (default DATA)
		refused string
		stopped bool // no Quadlet-managed container exists
	}{
		"other":                {volume: "Volume=%h/real:/data:Z", refused: other},
		"other, spaces":        {volume: " Volume = /other:/data ", refused: other},
		"no data volume":       {volume: "Volume=/other:/elsewhere", refused: "cannot tell which data directory the installed Quadlet stack uses"},
		"no data vol, stopped": {volume: "Volume=/other:/elsewhere", refused: "cannot tell which data directory the installed Quadlet stack uses", stopped: true},
		"no unit":              {refused: "is missing, so its data directory cannot be told"},
		"same":                 {volume: "Volume=DATA:/data:Z"},
		"same, spaces":         {volume: "Volume = DATA:/data"},
		"same, trailing slash": {volume: "Volume=DATA:/data", dataDir: "DATA/"},
		"same, unit symlink":   {volume: "Volume=LINK:/data"},
	} {
		for _, action := range []string{"destroy", "reset"} {
			t.Run(action+" "+name, func(t *testing.T) {
				trial := instance(t, "trial-id", nil)
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(trial, link); err != nil {
					t.Fatal(err)
				}
				expand := strings.NewReplacer("DATA", trial, "LINK", link).Replace
				home := t.TempDir()
				if tc.volume != "" {
					home = installUnit(t, expand(tc.volume))
				}
				dataDir := trial
				if tc.dataDir != "" {
					dataDir = expand(tc.dataDir)
				}
				resources := []res{{"container", "ratchet-pod-t-1", "trial-id"}}
				if !tc.stopped {
					resources = append(resources, res{"container", "ratchet", ""})
				}
				removed, _, out, err := deployRun(t, cleanRun{
					home:      home,
					resources: resources,
					labels:    map[string]string{"ratchet": "PODMAN_SYSTEMD_UNIT=ratchet.service\n"},
				}, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+dataDir+"\n", action)
				if tc.refused == "" {
					if err != nil || !set(removed)["container ratchet-pod-t-1"] {
						t.Errorf("own stack: %v, removed %v\n%s", err, removed, out)
					}
					return
				}
				if err == nil || !strings.Contains(out, tc.refused) || len(removed) != 0 {
					t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
				}
				if _, err := os.Stat(filepath.Join(trial, "instance-id")); err != nil {
					t.Errorf("data dir touched: %v", err)
				}
			})
		}
	}
}

// TestDeployPodmanDestroyKeepsSharedPieces (#175): the networks and model
// cache a dev.sh stack shares with the Quadlet one stay while it exists.
func TestDeployPodmanDestroyKeepsSharedPieces(t *testing.T) {
	o, envFile := destroyRun(t, "podman", "inst-a", cleanRun{resources: []res{
		{"container", "ratchet", ""}, {"network", "ratchet-net", ""}, {"network", "ratchet-control", ""},
		{"volume", "ratchet-phonon-cache", ""}, {"volume", "ratchet-hf-cache", ""},
	}})
	removed, _, out, err := deployRun(t, o, envFile, "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed, "volume ratchet-hf-cache")
}
