package bashgate

import "testing"

// TestKeywordsAreNotPrograms: bash reads the text of $(...) twice.
func TestKeywordsAreNotPrograms(t *testing.T) {
	for k := range shellKeywords {
		for _, cmd := range []string{"'" + k + "' x", "<f '" + k + "' x", "echo $(<f '" + k + "' x)", "A=1 '" + k + "'"} {
			if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
				t.Errorf("runs: %q", cmd)
			}
		}
	}
	for _, cmd := range []string{"echo $(<f ! evil)", "echo $(<f time -p evil)", "echo $(<f A=1 ! evil)", "echo $(<f coproc evil)", "echo $(<f if evil)", "<f ! evil", "\\! evil", "echo $(<f f() { evil; })", "echo <(<f ! evil)", "echo `<f ! evil`"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{"! evil", "echo $(! evil)", "echo $(<f evil !)", "echo ! if time", "echo $(<f A=1 evil)", "if ! evil; then ok; fi"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}
