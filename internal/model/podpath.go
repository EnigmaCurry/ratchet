package model

import "strings"

// PodHome is the home folder inside every Pod.
const PodHome = "/workspace/home"

// PodPathDirs is the PATH inside every Pod, in order. The container gets its
// PATH from here, and the approval gate asks when a script writes into one of
// these folders.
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

// PodPath is the value of PATH inside every Pod.
func PodPath() string { return strings.Join(PodPathDirs, ":") }

// PodPathVars are the variables of every Pod that name a folder holding
// programs or settings. Scripts cannot set them without asking.
var PodPathVars = map[string]string{
	"HOME":              PodHome,
	"GOPATH":            PodHome + "/go",
	"CARGO_HOME":        PodHome + "/.cargo",
	"NPM_CONFIG_PREFIX": PodHome + "/.local",
	"MISE_DATA_DIR":     PodHome + "/.local/share/mise",
	"MISE_CONFIG_DIR":   PodHome + "/.config/mise",
}
