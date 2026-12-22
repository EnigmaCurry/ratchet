package model

import (
	"maps"
	"path"
	"strings"
)

// PodHome is the home folder inside every Pod.
const PodHome = "/workspace/home"

// PodPathDirs is the PATH inside a Pod that does not set its own, in order. The
// container gets its PATH from here, and the approval gate asks when a script
// writes into one of these folders.
var PodPathDirs = []string{
	PodHome + "/.local/share/mise/shims",
	PodHome + "/.local/bin",
	PodHome + "/go/bin",
	PodHome + "/.cargo/bin",
	"/usr/local/sbin",
	"/usr/local/bin",
	"/usr/sbin",
	"/usr/bin",
	"/sbin",
	"/bin",
}

// PodPath is the default value of PATH inside a Pod.
func PodPath() string { return strings.Join(PodPathDirs, ":") }

// PodPathVars are the default variables of a Pod that name a folder holding
// programs or settings. Scripts cannot set them without asking.
var PodPathVars = map[string]string{
	"HOME":              PodHome,
	"GOPATH":            PodHome + "/go",
	"CARGO_HOME":        PodHome + "/.cargo",
	"NPM_CONFIG_PREFIX": PodHome + "/.local",
	"MISE_DATA_DIR":     PodHome + "/.local/share/mise",
	"MISE_CONFIG_DIR":   PodHome + "/.config/mise",
}

// PodPaths is what the approval gate has to know about the folders of one Pod.
type PodPaths struct {
	Home string            // what ~ and $HOME stand for
	Dirs []string          // the folders on PATH, as the owner wrote them
	Vars map[string]string // the variables of PodPathVars
}

// PodPathsFor returns the folders for a command in a Pod with the given Env, run
// by a bot with the given Env. The bot's variables win over the Pod's, and these
// over the defaults, as in the container. When both set PATH, Dirs has the
// folders of both.
func PodPathsFor(podEnv, botEnv map[string]string) PodPaths {
	pod, _ := SanitizePodEnv(podEnv)
	out := PodPaths{Vars: maps.Clone(PodPathVars)}
	for _, env := range []map[string]string{pod, botEnv} {
		for name := range PodPathVars {
			if v, ok := env[name]; ok {
				out.Vars[name] = v
			}
		}
		if v, ok := env["PATH"]; ok {
			out.Dirs = append(out.Dirs, strings.Split(v, ":")...)
		}
	}
	out.Home = path.Clean(out.Vars["HOME"])
	if out.Dirs == nil {
		out.Dirs = PodPathDirs
	}
	return out
}
