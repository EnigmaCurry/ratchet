package bashgate

import (
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestOtherSpellingsOfPrograms: a target, a variant or a version in a name does
// not hide the program, and a name that only looks like one stays as it is.
func TestOtherSpellingsOfPrograms(t *testing.T) {
	for name, want := range map[string]string{
		"bzip2-1.0.8": "bzip2", "bunzip2-1.0.8": "bunzip2", "lz4-1.9.4": "lz4", "tar-1.35": "tar", "sort9": "sort", "wget2-2.2": "wget2",
		"llvm-strip": "strip", "llvm-objcopy": "objcopy", "llvm-strip-19": "strip", "llvm-ar-19": "ar", "x86_64-w64-mingw32-strip": "strip", "x86_64-w64-mingw32-gcc-ar-14": "ar",
		"i686-w64-mingw32-objcopy": "objcopy", "arm-none-eabi-strip-2.44": "strip", "x86_64-linux-gnu-llvm-strip": "strip",
		"sh.distrib": "sh", "vim.basic": "vim", "vim.nox": "vim", "vim.gtk3": "vim", "cp.real": "cp", "python-dbg": "python", "ruby.distrib": "ruby",
		"rm-9.5": "rm", "grm-9.5": "rm", "chmod-9.5": "chmod", "ssh-10": "ssh", "git-2.50": "git-2.50", "sqlite3-3.46": "sqlite3", "fdfind-10": "fdfind", "bash-5.3": "bash",
		// Not the program they begin with.
		"python3-config": "python3-config", "python3.13-config": "python3.13-config", "x86_64-linux-gnu-python3.13-config": "x86_64-linux-gnu-python3.13-config",
		"install.sh": "install.sh", "tar.sh": "tar.sh", "llvm-config-19": "llvm-config-19", "gcc-14": "gcc-14", "x86_64-linux-gnu-gcc-14": "x86_64-linux-gnu-gcc-14", "test-1": "test-1", "eval-2": "eval-2",
	} {
		got, _ := usualName(name)
		if got != want && got != programAliases[want] {
			t.Errorf("%s is read as %s, not %s", name, got, want)
		}
	}
	for cmd, want := range map[string]Action{
		"python3-config --includes": ActionAllow, "python3.13-config --ldflags": ActionAllow, "python3-dbg": ActionAsk, "python-dbg -c x": ActionAsk, "python3.13-dbg a.py": ActionAllow,
		"rm-9.5 -rf a": ActionAsk, "rm-9.5 a": ActionAllow, "ssh-10 -oProxyCommand=x h": ActionAsk, "vim.nox a": ActionAsk, "sh.distrib a.sh": ActionAsk,
	} {
		if d := engineAsks(t, NewRuleEngine(), cmd, true, append([]model.BashApprovalRule{}, StarterPresetRules()...)...); d.Action != want {
			t.Errorf("%s: %s %s", cmd, d.Action, d.Reason)
		}
	}
}
