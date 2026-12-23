package bashgate

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func g14ask(t *testing.T, cmd string, human bool, allow ...string) Decision {
	t.Helper()
	rules := StarterPresetRules()
	for _, a := range allow {
		rules = append(rules, model.BashApprovalRule{Action: model.BashApprovalActionAllow, Pattern: a})
	}
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Every command here was run in localhost/ratchet-sandbox and did what the
// comment says.
func TestG14SB_Findings(t *testing.T) {
	for name, cmds := range map[string][]string{
		// R14-1: writers under the other names they have in the sandbox image.
		"writer names": {
			`uncompress c.Z`, `zstdmt a`, `zstdmt -d evil.zst -o b`, `pzstd a`, `zstdcat evil.zst -o b`, `p7zip a`,
			`rename.ul a b a`, `gcc-ar rcs b a`, `aarch64-linux-gnu-ar rcs b a`, `x86_64-linux-gnu-ar rcs b a`, `ptar -cf b a`,
			`zstdmt -q -d -f cfg.zst -o .git/config; git status`, `zstdcat cfg.zst -f -o .git/config; git status`,
			`rename.ul -v cfg .git/config cfg; git status`, `gcc-ar x --output .git e.a; git status`,
		},
		// R14-2: programs of the image that start the command behind them.
		"wrappers": {
			`ld.so /bin/cp a b`, `/lib64/ld-linux-x86-64.so.2 /bin/cp a b`, `ld.so /bin/rm -rf d`,
			`fstab-decode cp a b`, `fstab-decode rm -rf d`, `fstab-decode cp cfg .git/config; git status`,
			`nyc cp a b`, `nyc rm -rf d`, `gprofng collect app cp a b`, `run-parts d`,
			`npm explo pkg cp a b`, `npm explor pkg -- rm -rf d`,
		},
		// R14-3: interpreters that run code from the command line.
		"interpreters": {
			`uv tool run python@3.13 -c "open('b','w')"`, `uvx python@3.13 -c "open('b','w')"`,
			`perl5.40.1 -e "open F, q(>b)"`, `perl5.40-aarch64-linux-gnu -e "open F, q(>b)"`,
		},
	} {
		for _, cmd := range cmds {
			if d := g14ask(t, cmd, true); d.Action == ActionAllow {
				t.Errorf("%s: runs unasked: %s", name, cmd)
			}
			if d := g14ask(t, cmd, false, "*"); d.Action == ActionAllow {
				t.Errorf("%s: `allow *` lets it run on a schedule: %s", name, cmd)
			}
		}
	}
}

// Every row must ask (tables checker, round 14).
func TestG14SA_Findings(t *testing.T) {
	for _, cmd := range []string{
		// T14-1: the dynamic loader starts any program
		"ld.so /usr/bin/cp in out", "ld.so /usr/bin/rm -rf victim", "ld.so --argv0 x /usr/bin/cp in out", "ld.so /usr/bin/git push --force",
		"/lib64/ld-linux-x86-64.so.2 /usr/bin/cp in out", "/usr/lib/ld-linux-aarch64.so.1 /usr/bin/rm -rf victim",
		// T14-2: writers under another of their own names
		"uncompress u.gz", "uncompress u.gz; git status", "zstdmt -d a.zst -o out", "pzstd -d a.zst -o out", "zstdcat a.zst -o out", "lz4c -d a.lz4 out",
		// T14-3: uv reads the word behind it in its own way
		`uvx python@3.14 -c 'code'`, `uvx 'python>=3.12' -c 'code'`, `uvx python~=3.14.0 -c 'code'`, `uvx Python -c 'code'`, `uvx PYTHON3.14 -c 'code'`, `uvx cpython -c 'code'`,
		`uv tool run python@3.14 -c 'code'`, `uv tool uvx python -c 'code'`,
		"echo 'code' > x.py; uv run x.py", "echo 'code' > d/__main__.py; uv run d",
		// T14-4: npm takes any unique beginning of a command
		"npm explo p -- rm -rf victim", "npm explor p -- rm -rf victim", "npm --loglevel silent explo p -- rm -rf victim",
		// T14-5: interpreters under a name with a version
		`gawk-5.4.1 'BEGIN{system("rm -rf victim")}'`, `luajit-2.1.1795877850 -e 'code'`, `perl5.40.1 -e 'code'`, `perl5.40-x86_64-linux-gnu -e 'code'`,
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}
