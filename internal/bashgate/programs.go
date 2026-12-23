package bashgate

import (
	"fmt"
	"strings"
)

// ---------------------------------------------------------------------------
// Programs by name
//
// testdata/programs.tsv has every program of the sandbox image with its class,
// and a test holds these lists against it. A program that is in neither (the
// owner or a bot can install more) counts as an ordinary one.
// ---------------------------------------------------------------------------

type programClass string

const (
	classPlain       programClass = "plain"       // runs, if no rule asks
	classWriter      programClass = "writer"      // can write files: asks, unless an exact rule covers the whole call
	classStarter     programClass = "starter"     // starts the program named behind it: always asks
	classInterpreter programClass = "interpreter" // runs only as INTERPRETER FILE
	classTabled      programClass = "tabled"      // is read word by word; asks for what is not on its list
	classAsks        programClass = "asks"        // always asks, for another reason
)

// alwaysOpaqueLists has the programs that ask in every form: nobody reads what
// stands behind them, not even --version.
var alwaysOpaqueLists = []struct {
	class  programClass
	reason string // %s is the program
	names  string
}{
	{classAsks, "runs commands through shell %s", "sh bash dash zsh ksh ash csh tcsh fish mksh rbash"},
	{classAsks, "awk programs are not inspected", "awk gawk mawk nawk"},
	{classAsks, "deno subcommands are not inspected", "deno"},
	{classStarter, "runs an inner shell session through %s", "script"},
	{classStarter, "runs a command repeatedly through %s", "watch"},
	{classStarter, "runs another command in altered namespaces through %s", "unshare"},
	{classStarter, "runs another command in another namespace through %s", "nsenter"},
	{classStarter, "runs another command under %s", "chroot"},
	{classStarter, "runs multi-call applets through %s", "busybox toybox coreutils"},
	{classStarter, "can run another command (%s COMMAND)", "ssh-agent"},
	{classStarter, "runs another command through %s", `
		env sudo doas su runuser xargs parallel nohup time nice ionice timeout stdbuf setsid strace ltrace flock taskset prlimit chrt
		setarch linux32 linux64 uname26 i386 i486 i586 i686 x86_64 aarch64 arm64 armv7l armv8l
		setpriv runcon capsh sg gosu su-exec pkexec run0 systemd-run start-stop-daemon choom uclampset coresched numactl pipesz
		tini tini-static dumb-init catatonit fakeroot fakechroot proot dbus-run-session dbus-launch bwrap
		ld.so fstab-decode run-parts arch-chroot faketime unbuffer xvfb-run
		systemd-cat systemd-inhibit systemd-socket-activate
		npx uvx bunx pnpx corepack nyc gprofng valgrind gdb perf`},
}

var alwaysOpaquePrograms, alwaysOpaqueClass = func() (map[string]string, map[string]programClass) {
	reasons, classes := map[string]string{}, map[string]programClass{}
	for _, l := range alwaysOpaqueLists {
		for _, name := range strings.Fields(l.names) {
			reasons[name], classes[name] = strings.ReplaceAll(l.reason, "%s", name), l.class
		}
	}
	return reasons, classes
}()

// startingSubcommands are the subcommands that start a program, for programs
// that also do something else.
var startingSubcommands = map[string]string{
	"uv":                "run uvx",
	"mise":              "exec x en",
	"direnv":            "exec",
	"pipx":              "run",
	"poetry":            "run shell",
	"pdm":               "run",
	"bundle":            "exec exe ex e", // reads the beginning of a name
	"rustup":            "run",
	"dotnet":            "exec",
	"podman":            "unshare",
	"dpkg-architecture": "-c --command",
}

// commandTable lists the subcommands of a program that start nothing but what
// the project's own files name, and the options that can stand in front of them.
type commandTable struct{ flags, values, subs string }

const packageScripts = "test t tst run run-script start stop restart "

// commandTables has programs that find a command by the beginning of its name,
// or take an unknown one for a program to start.
var commandTables = map[string]commandTable{
	"npm": {
		flags:  "-s --silent -q --quiet -d --verbose -f --force -g --global --offline --prefer-offline --no-audit --no-fund --no-progress --no-color --legacy-peer-deps --if-present --json -ws --workspaces --include-workspace-root -v --version -h --help",
		values: "-C --prefix -w --workspace --loglevel --registry",
		subs: packageScripts + "rum urn i in ins inst insta instal install isnt isnta isntal isntall add ci ic clean-install install-clean isntall-clean it install-test cit un unlink remove rm r uninstall up upgrade update udpate link ln " +
			"ls list la ll explain why query outdated view info show v search s se find audit fund prune dedupe ddp rebuild rb pack publish version verison diff doctor ping root prefix whoami sbom help get",
	},
	"pnpm": {
		flags:  "-r --recursive -s --silent -w --workspace-root --offline --frozen-lockfile -v --version -h --help",
		values: "-C --dir -F --filter",
		subs:   packageScripts + "build dev lint install i add remove rm un uninstall update up upgrade list ls ll la outdated audit why licenses prune dedupe rebuild rb link ln unlink store pack publish fetch import help",
	},
	"yarn": {
		flags:  "-s --silent --offline --frozen-lockfile --immutable -v --version -h --help",
		values: "--cwd",
		subs:   packageScripts + "build dev lint install add remove upgrade up list info outdated audit why licenses dedupe link unlink pack publish version help",
	},
}

func hasField(list, word string) bool {
	return word != "" && strings.Contains(" "+list+" ", " "+word+" ")
}

// startsProgram says why a command can start another program, or returns "".
func startsProgram(prog string, words []parsedWord) string {
	if subs, ok := startingSubcommands[prog]; ok {
		return startsBySubcommand(prog, words[1:], subs)
	}
	if t, ok := commandTables[prog]; ok {
		return t.unlisted(prog, words[1:])
	}
	return ""
}

// startsBySubcommand: nobody reads the options in front of the subcommand, so
// behind one any word can be it.
func startsBySubcommand(prog string, args []parsedWord, subs string) string {
	if prog == "uv" && len(args) > 0 && args[0].text == "tool" {
		args = args[1:]
	}
	options := false
	for _, w := range args {
		if !isFixedWord(w) || hasField(subs, w.text) {
			return "can start another program through " + prog
		}
		if strings.HasPrefix(w.text, "-") && w.text != "-" {
			options = true
		} else if !options && w.text != "" && w.text != "-" {
			return "" // another subcommand
		}
	}
	return ""
}

func (t commandTable) unlisted(prog string, args []parsedWord) string {
	sub := 0
	for ; sub < len(args); sub++ {
		w := args[sub]
		if !isFixedWord(w) {
			return fmt.Sprintf("%s has a variable or wildcard in front of its command, or as its command; write that part out", prog)
		}
		if !strings.HasPrefix(w.text, "-") {
			break
		}
		name, _, joined := strings.Cut(w.text, "=")
		switch {
		case hasField(t.values, name):
			if joined {
				break
			}
			if sub++; sub < len(args) && !isSafeSingleWordValue(args[sub]) {
				return fmt.Sprintf("%s option %q has a value that can become several words; put it in double quotes", prog, name)
			}
		case !hasField(t.flags, w.text):
			return fmt.Sprintf("%s is not on the gate's list for %s before the command", name, prog)
		}
	}
	if sub >= len(args) {
		return ""
	}
	if !hasField(t.subs, args[sub].text) {
		return fmt.Sprintf("runs %s %s, which is not on the gate's list of %s commands and could start another program", prog, args[sub].text, prog)
	}
	switch args[sub].text {
	case "run", "run-script", "rum", "urn":
	default:
		return ""
	}
	// `npm run env CMD` is the env program.
	options := false
	for _, w := range args[sub+1:] {
		switch {
		case !isFixedWord(w):
			return fmt.Sprintf("%s run has a variable or wildcard in the place of the script name; write it out", prog)
		case w.text == "env":
			return fmt.Sprintf("can start another program through %s run env", prog)
		case w.text == "--":
			return ""
		case strings.HasPrefix(w.text, "-"):
			options = true // the next word can be its value
		case !options:
			return ""
		}
	}
	return ""
}
