package bashgate

import (
	"regexp"
	"slices"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
)

// ---------------------------------------------------------------------------
// Programs by name
//
// testdata/programs.tsv has every program of the sandbox image with its class,
// and a test holds these lists against it. A program that is in neither (the
// owner or a bot can install more) counts as an ordinary one.
// ---------------------------------------------------------------------------

// programAliases are other names of programs that the gate treats specially.
// Such a command is read as if it had the usual name.
var programAliases = map[string]string{
	"hub": "git", "slogin": "ssh", "wget2": "wget", "rsync-ssl": "rsync", "ptar": "tar", "podman-remote": "podman",
	// GNU programs under the names they have next to others
	"gcp": "cp", "gmv": "mv", "gln": "ln", "grm": "rm", "ginstall": "install", "gtee": "tee", "gdd": "dd", "gtruncate": "truncate", "gpatch": "patch", "gtar": "tar", "glink": "link",
	"gsort": "sort", "gshuf": "shuf", "gsplit": "split", "gcsplit": "csplit", "guniq": "uniq", "gfind": "find", "gtouch": "touch", "gchmod": "chmod",
	"genv": "env", "gnice": "nice", "gnohup": "nohup", "gtimeout": "timeout", "gstdbuf": "stdbuf", "gchroot": "chroot", "gxargs": "xargs", "gtime": "time",
}

// newAliases are more of them, which the rules editor does not have yet
// (web/bash-approval.js). They belong into programAliases.
var newAliases = map[string]string{"bundler": "bundle"}

// likeRm are programs that delete, with the option of rm they come down to.
var likeRm = map[string]string{"unlink": "", "gunlink": "", "shred": "-r", "gshred": "-r", "rimraf": "-r"}

// whitelistedInterpreters accept ONLY `INTERP FILE [args...]` (static non-flag
// FILE, no piped/redirected stdin) or 2-word pure-info flags (--version/-V/--help).
const whitelistedInterpreters = "python python2 python3 pypy pypy3 node nodejs js bun perl ruby php lua luajit"

// subcommandInterpreters have commands of their own in the place of the script
// (`node inspect -e CODE`, `bun exec CODE`), so a script needs a path or extension.
var subcommandInterpreters = map[string]bool{"node": true, "nodejs": true, "js": true, "bun": true}

// versionedInterpreter is an interpreter's name with a version, and whatever
// follows it: python3.13, node22, perl5.40-x86_64-linux-gnu, gawk-5.4.1.
var versionedInterpreter = regexp.MustCompile(`^(` + strings.ReplaceAll(whitelistedInterpreters+" awk gawk mawk nawk deno cpan", " ", "|") + `)[-.]?[0-9].*$`)

// interpreterName returns the name without the version, or "" when prog is not
// one of whitelistedInterpreters.
func interpreterName(prog string) string {
	if m := versionedInterpreter.FindStringSubmatch(prog); m != nil && !hasField(whitelistedInterpreters, prog) && !strings.HasSuffix(prog, "-config") {
		prog = m[1] // python3-config prints settings
	}
	if hasField(whitelistedInterpreters, prog) {
		return prog
	}
	return ""
}

func isWhitelistedInterpreter(prog string) bool { return interpreterName(prog) != "" }

var (
	dynamicLoader = regexp.MustCompile(`^(ld-linux|ld-musl-|ld64\.so|ld-[0-9.]+\.so|ld\.so\.)`)
	archiver      = regexp.MustCompile(`^(.+-)?ar(-[0-9][0-9.]*)?$`)
)

// otherSpellings each leave out one part that distributions add to a program's
// name: a target, llvm-, the variant a package calls its own, a version. The
// web's usualProgramName has the same list, compared by a test.
var otherSpellings = []*regexp.Regexp{
	regexp.MustCompile(`^[a-z0-9_]+(?:-[a-z0-9_]+)*-(?:gnu|musl|elf|eabi|android|mingw|cygwin|darwin|uclibc)[a-z0-9_]*-(.+)$`),
	regexp.MustCompile(`^llvm-(.+)$`),
	regexp.MustCompile(`^(.+)(?:[.](?:distrib|real|orig|basic|nox|tiny|gtk[0-9]*|athena|dpkg-[a-z]+)|-(?:dbg|debug))$`),
	regexp.MustCompile(`^(.+)-[0-9][0-9.]*$`),
	regexp.MustCompile(`^(.*[^-.0-9])[-.]?[0-9][0-9.]*$`),
}

// listedAs returns the name on the gate's lists that prog is a spelling of, the
// one with the fewest parts left out, or "".
func listedAs(prog string) string {
	names := []string{prog}
	for i := 0; i < len(names); i++ {
		if name := names[i]; isListed(name) && !(opaqueBashBuiltins[name] && name != prog) {
			return name
		}
		for _, spelling := range otherSpellings {
			if m := spelling.FindStringSubmatch(names[i]); m != nil && !slices.Contains(names, m[1]) {
				names = append(names, m[1])
			}
		}
		if m := versionedInterpreter.FindStringSubmatch(names[i]); m != nil && !strings.HasSuffix(prog, "-config") {
			names = append(names, m[1])
		}
	}
	return ""
}

// isListed reports whether the gate has something to say about a program.
func isListed(prog string) bool {
	_, alias := programAliases[prog]
	_, rm := likeRm[prog]
	return alias || newAliases[prog] != "" || rm || hasField("rm chmod chown chgrp touch mkdir rmdir kill pkill", prog) || // for the owner's rules
		isSettingsReader(prog) ||
		programClassOf(prog) != classPlain
}

// usualName returns the name a program is read as, for its other names in
// programAliases and for those with a target or a version (x86_64-linux-gnu-ar,
// tar-1.35). option goes in front of its arguments.
func usualName(prog string) (name, option string) {
	if dynamicLoader.MatchString(prog) {
		return "ld.so", ""
	}
	if !isListed(prog) {
		if name := listedAs(prog); name != "" {
			prog = name
		} else if archiver.MatchString(prog) {
			prog = "ar"
		}
	}
	if option, ok := likeRm[prog]; ok {
		return "rm", option
	}
	for _, aliases := range []map[string]string{programAliases, newAliases} {
		if name, ok := aliases[prog]; ok {
			return name, ""
		}
	}
	return prog, ""
}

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
	reason cardtext.Format // %s is the program
	names  string
}{
	{classAsks, cardtext.New("runs commands through shell %s"), "sh bash dash zsh ksh ash csh tcsh fish mksh rbash"},
	{classAsks, cardtext.New("awk programs are not inspected"), "awk gawk mawk nawk igawk gawkbug"},
	{classAsks, cardtext.New("deno subcommands are not inspected"), "deno"},
	{classAsks, cardtext.New("opens an editor (%s), which can run commands"), `
		vi vim vim.tiny nvim ex view rview editor nano pico rnano select-editor sensible-editor sensible-browser sensible-pager sensible-terminal`},
	{classAsks, cardtext.New("can run code that %s reads from its arguments or files"), `
		cpan perldoc perlbug perlthanks instmodsh pydoc pdb bashbug babeljs-node babeljs-7-node tape gyp node-gyp arborist npm-arborist lto-dump
		ratchet-chromium Xvfb xkbevd ssh-add sshd unzipsfx`},
	{classAsks, cardtext.New("handles keys or passwords (%s)"), "gpg gpgsm gpgconf dirmngr gocryptfs-xray pinentry pinentry-curses"},
	{classAsks, cardtext.New("administers the system (%s)"), `
		addgroup adduser delgroup deluser groupadd groupdel groupmod useradd userdel usermod newusers update-passwd
		chage chfn chgpasswd chpasswd chsh expiry gpasswd grpck grpconv grpunconv passwd pwck pwconv pwunconv shadowconfig vigr vipw add-shell remove-shell update-shells
		faillock mkhomedir_helper pam-auth-update pam_namespace_helper pam_timestamp_check pwhistory_helper unix_chkpwd unix_update
		apt-cdrom debconf-communicate debconf-set-selections dpkg-buildtree dpkg-preconfigure dpkg-reconfigure dpkg-statoverride dpkg-trigger
		installkernel kernel-install update-ca-certificates update-fonts-alias update-fonts-dir update-fonts-scale htcacheclean
		deb-systemd-helper deb-systemd-invoke invoke-rc.d service update-rc.d busctl hostnamectl localectl loginctl networkctl systemctl timedatectl
		systemd-confext systemd-firstboot systemd-machine-id-setup systemd-mount systemd-stdio-bridge systemd-sysext systemd-sysusers systemd-tmpfiles systemd-tty-ask-password-agent systemd-umount
		arpd bridge dcb devlink genl nft nsupdate rdma sysctl tc tipc vdpa
		agetty getty blkdiscard blkzone blockdev chcpu chmem fsck fsfreeze fstrim fusermount fusermount3 ldattach losetup mkfs mkswap mount partx pivot_root readprofile rtcwake swaplabel swapoff swapon switch_root umount wipefs zramctl
		chcon killall5 rmt rmt-tar setcap`},
	{classStarter, cardtext.New("runs an inner shell session through %s"), "script"},
	{classStarter, cardtext.New("runs a command repeatedly through %s"), "watch"},
	{classStarter, cardtext.New("runs another command in altered namespaces through %s"), "unshare"},
	{classStarter, cardtext.New("runs another command in another namespace through %s"), "nsenter"},
	{classStarter, cardtext.New("runs another command under %s"), "chroot"},
	{classStarter, cardtext.New("runs multi-call applets through %s"), "busybox toybox coreutils"},
	{classStarter, cardtext.New("can run another command (%s COMMAND)"), "ssh-agent"},
	{classStarter, cardtext.New("runs another command through %s"), `
		env sudo doas su runuser xargs parallel nohup time nice ionice timeout stdbuf setsid strace ltrace flock taskset prlimit chrt
		setarch linux32 linux64 uname26 i386 i486 i586 i686 x86_64 aarch64 arm64 armv7l armv8l
		setpriv runcon capsh sg gosu su-exec pkexec run0 systemd-run start-stop-daemon choom uclampset coresched numactl pipesz
		tini tini-static dumb-init catatonit fakeroot fakechroot proot dbus-run-session dbus-launch bwrap
		ld.so fstab-decode run-parts arch-chroot faketime unbuffer xvfb-run
		systemd-cat systemd-inhibit systemd-socket-activate
		npx uvx bunx pnpx corepack nyc istanbul prove valgrind gdb perf make-first-existing-target
		gprofng gprofng-archive gprofng-collect-app gprofng-display-html gprofng-display-src gprofng-display-text gp-collect-app gp-display-html gp-display-src gp-display-text
		login newgrp sulogin scriptlive tmux socat socat-broker.sh socat-chain.sh socat-mux.sh ssh-argv0 ssh-copy-id rrsync varlinkctl systemd-notify
		debconf debconf-apt-progress dpkg-buildpackage dpkg-maintscript-helper diff3 sdiff fcgistarter rotatelogs gocryptfs gpg-agent gpg-connect-agent mount.fuse mount.fuse3`},
}

var alwaysOpaquePrograms, alwaysOpaqueClass = func() (map[string]cardtext.Text, map[string]programClass) {
	reasons, classes := map[string]cardtext.Text{}, map[string]programClass{}
	for _, l := range alwaysOpaqueLists {
		for _, name := range strings.Fields(l.names) {
			reasons[name], classes[name] = l.reason.With(cardtext.Name(name, map[string]bool{name: true})), l.class
		}
	}
	return reasons, classes
}()

// startingSubcommands are the subcommands that start the program named behind them
// or do as much harm, for programs that also do something else. No rule can allow
// them. See hiddenSubcommands for those that an exact rule can.
var startingSubcommands = map[string]string{
	"uv":                "run, uvx, tool run, tool uvx",
	"mise":              "exec, x, en, edit, watch, w, tool-stub",
	"direnv":            "exec",
	"pipx":              "run",
	"poetry":            "run, shell",
	"pdm":               "run",
	"bundle":            "exec, exe, ex, e", // reads the beginning of a name
	"rustup":            "run",
	"dotnet":            "exec",
	"podman":            "unshare",
	"dpkg-architecture": "-c, --command",
}

// commandTable lists the subcommands of a program that start nothing but what the
// project's own files name, and its harmless options. The program takes options
// anywhere, so its command is read to the end, and any other option asks: some
// name a program to run (npm --script-shell, --git, --node-options). Behind --
// every option asks, because npm can hand it to another npm (npm restart).
type commandTable struct {
	flags, values, subs string
	scripts             string // what `run` may be followed by; "" for any name but env
	takesNext           bool   // an option takes the next word as its value whatever it is
	danger              cardtext.Text
}

const packageScripts = "test t tst run run-script start stop restart "

// harmlessScripts are the usual names of a project's own scripts. pnpm and yarn
// take any other name for a program in node_modules/.bin as well, with run in front
// of it or not. (npm run finds only scripts, and env.)
const harmlessScripts = "test start stop restart build dev lint"

var startsOther = say("could start another program")

const aptFlags = "-a --all-versions -q -qq --quiet -n --names-only -f --full --installed --upgradable --upgradeable --manual-installed --no-all-versions -i --important --recurse -v --version -h --help"

// commandTables has programs that find a command by the beginning of its name,
// or take an unknown one for a program to start, or do much more than read.
var commandTables = map[string]commandTable{
	"npm": {
		flags: "-s --silent -q --quiet -d --verbose -f --force -g --global --offline --prefer-offline --no-audit --no-fund --no-progress --no-color --legacy-peer-deps --if-present --json -ws --workspaces --include-workspace-root -v --version -h --help " +
			"-D --save-dev -P --save-prod -O --save-optional -E --save-exact -S --save --no-save --production --package-lock-only --no-package-lock --ignore-scripts --dry-run --strict-peer-deps --foreground-scripts --no-git-tag-version -a --all -l --long -p --parseable -y --yes",
		values: "-C --prefix -w --workspace --loglevel --registry --omit --include --depth --tag --access --audit-level -m --message",
		subs: packageScripts + "rum urn i in ins inst insta instal install isnt isnta isntal isntall add ci ic clean-install install-clean isntall-clean it install-test cit un unlink remove rm r uninstall up upgrade update udpate link ln " +
			"ls list la ll explain why query outdated view info show v search s se find audit fund prune dedupe ddp rebuild rb pack publish version verison diff doctor ping root prefix whoami sbom help get",
		takesNext: true, danger: startsOther,
	},
	"pnpm": {
		flags: "-r --recursive -s --silent -w --workspace-root --offline --prefer-offline --frozen-lockfile --no-frozen-lockfile -v --version -h --help " +
			"-D --save-dev -P --save-prod -O --save-optional -E --save-exact --prod --dev --no-optional --ignore-scripts --if-present --parallel --stream --no-bail -L --latest -g --global --json --long --parseable --dry-run",
		values:  "-C --dir -F --filter --depth --registry --tag --access",
		subs:    packageScripts + "build dev lint install i add remove rm un uninstall update up upgrade list ls ll la outdated audit why licenses prune dedupe rebuild rb link ln unlink store pack publish fetch import help",
		scripts: harmlessScripts, danger: startsOther,
	},
	"yarn": {
		flags: "-s --silent --offline --prefer-offline --frozen-lockfile --immutable -v --version -h --help " +
			"-D --dev -P --peer -O --optional -E --exact -T --tilde -C --caret --production --ignore-scripts --json --latest --check-files --non-interactive --no-progress --verbose -A --all",
		values:  "--cwd --pattern --depth --registry --tag --access",
		subs:    packageScripts + "build dev lint install add remove upgrade up list info outdated audit why licenses dedupe link unlink pack publish version help",
		scripts: harmlessScripts, danger: startsOther,
	},
}

// aptTables have the forms of apt that only read. The others count as writing: an
// exact rule can allow them.
var aptTables = map[string]commandTable{
	"apt":     {flags: aptFlags, values: "-t --target-release", subs: "list search show policy depends rdepends madison help", takesNext: true},
	"apt-get": {flags: aptFlags, values: "-t --target-release", subs: "indextargets help", takesNext: true},
}

// programClassOf returns the class of a program that goes by its usual name.
func programClassOf(prog string) programClass {
	if class, ok := alwaysOpaqueClass[prog]; ok {
		return class
	}
	_, starts := startingSubcommands[prog]
	_, listed := commandTables[prog]
	_, output := outputOptionTables[prog]
	_, forms := optionFormTables[prog]
	_, hidden := hiddenSubcommands[prog]
	_, subs := subcommandTables[prog]
	less := hasField(lessPrograms, prog)
	_, apt := aptTables[prog]
	_, settings := settingsCommands[prog]
	switch {
	case opaqueBashBuiltins[prog], strings.HasPrefix(prog, "git-"), prog == "scalar":
		return classAsks
	case isWhitelistedInterpreter(prog):
		return classInterpreter
	case hasOptionTable(prog), starts, listed, output, forms, hidden, subs, less, apt, settings, prog == "ip", prog == "sqlite3", prog == "sed", prog == "gsed", prog == "find", prog == "go", prog == "cargo":
		return classTabled
	case fileWriters[prog], prog == "ed", prog == "sponge":
		return classWriter
	}
	return classPlain
}

func hasField(list, word string) bool {
	return word != "" && strings.Contains(" "+list+" ", " "+word+" ")
}

// startsProgram says why a command can start another program, or returns "".
func startsProgram(prog string, words []parsedWord) cardtext.Text {
	if subs, ok := startingSubcommands[prog]; ok {
		if _, reaches := reachesSubcommand(words[1:], subs); reaches {
			return say("can start another program through %s", progText(prog))
		}
	}
	if t, ok := commandTables[prog]; ok {
		unlisted, _ := t.unlisted(prog, words[1:])
		return unlisted
	}
	return none
}

// unlisted reads a command to its end and says what is not on the table. option is
// for a command that is on it but for an option behind --.
func (t commandTable) unlisted(prog string, args []parsedWord) (reason, option cardtext.Text) {
	reason = t.read(prog, args, &option)
	return reason, option
}

func (t commandTable) read(prog string, args []parsedWord, behindDashes *cardtext.Text) cardtext.Text {
	name := progText(prog)
	sub, script := "", false
	dashes, behindOption := false, false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if isFixedWord(w) && w.text == "--" && !dashes {
			dashes, behindOption = true, false
			continue
		}
		option := ""
		if long := staticLongOptionName(w); long != "" && !isFixedWord(w) {
			option = long // --prefix="$DIR"
		} else if isFixedWord(w) && strings.HasPrefix(w.text, "-") && (dashes || len(w.text) > 1) {
			option = w.text
		}
		if option != "" {
			if dashes {
				if *behindDashes == none {
					*behindDashes = say("%s with the option %s behind --, which can reach another command that %s starts", name, word(option), name)
				}
				continue
			}
			option, _, joined := strings.Cut(option, "=")
			joined = joined || !isFixedWord(w)
			switch {
			case joined && hasField(t.values, option):
				if !isFixedWord(w) && !isSafeSingleWordValue(w) {
					return optionValueReason(prog, w)
				}
			case !joined && hasField(t.values, option):
				if i++; i >= len(args) {
					break
				}
				if v := args[i]; !isSafeSingleWordValue(v) {
					return optionValueReason(prog, v)
				} else if isFixedWord(v) && strings.HasPrefix(v.text, "-") || !isFixedWord(v) && !t.takesNext && !startsStaticNonDash(v) {
					return say("%s option %s has a value that could be read as an option; join them as in %s", name, word(option), word(option+"=VALUE"))
				}
			case joined || !hasField(t.flags, option):
				return say("%s is not on the gate's list for %s, and some of its options can run a command", word(option), name)
			}
			behindOption = true
			continue
		}
		if behindOption && isFixedWord(w) && hasField("true false null", w.text) {
			return say("%s could take %s for the value of the option in front of it, and then the next word counts; leave it out", name, word(w.text))
		}
		behindOption = false
		runs := hasField("run run-script rum urn", sub)
		switch {
		case sub == "" && !isFixedWord(w):
			return say("%s has a variable or wildcard in front of its command, or as its command; write that part out", name)
		case sub == "":
			if !hasField(t.subs, w.text) {
				return say("runs %s %s, which is not on the gate's list of %s commands and %s", name, word(w.text), name, t.danger)
			}
			sub = w.text
		case runs && !script:
			script = true
			switch {
			case !isFixedWord(w):
				return say("%s run has a variable or wildcard in the place of the script name; write it out", name)
			case w.text == "env":
				return say("can start another program through %s run env", name)
			case t.scripts != "" && !hasField(t.scripts, w.text):
				return say("runs %s run %s, which can be a program in node_modules and not only a script of the project", name, word(w.text))
			}
		case isFixedWord(w), cannotBeOption(w):
		default:
			return say("%s has %s, which could be read as an option; start it with fixed text", name, word(w.text))
		}
	}
	return none
}
