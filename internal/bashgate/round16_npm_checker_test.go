package bashgate

import "testing"

// Tables checker, round 15: every row must ask. Each npm row was run with npm 11.20.0 and started the program.
func TestG15SA_Findings(t *testing.T) {
	for _, cmd := range []string{
		"npm run -- env touch F1", "npm run-script -- env touch F1", "npm rum -- env touch F1", "npm urn -- env touch F1",
		"npm --prefix . run -- env touch F1", "npm run -if-present -- env touch F1", "npm run -- env rm -rf p",
		"npm run -- env cp cfg .git/config; git status",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{"npm run build", "npm run -- build", "npm run build -- env", "npm run -s build"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks: %q", cmd)
		}
	}
}

// TestG15SB_NpmRunEnv: npm drops the `--`, so this is `npm run env cp a b`, which
// runs cp (npm has a built-in script "env").
func TestG15SB_NpmRunEnv(t *testing.T) {
	for _, cmd := range []string{`npm run env cp a b`, `npm run -- env cp a b`, `npm run -s -- env cp a b`, `npm run-script -- env rm -rf d`} {
		if d := g15decide(cmd, true, StarterPresetRules()); d.Action == ActionAllow {
			t.Errorf("runs unasked: %s", cmd)
		}
	}
}

// `npm run env CMD` is the env program (it asks); `--` in front of env does not
// change that: npm 11 runs `env touch M` for both.
func TestRound15NpmRunEnvBehindDashes(t *testing.T) {
	for _, c := range []string{
		"npm run env touch M", // asks today
		"npm run -- env touch M",
		"npm run -s -- env touch M",
		"npm run-script -- env rm -rf src",
	} {
		if d := judgeIn(t, c, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs unasked: %s", c)
		}
	}
}
