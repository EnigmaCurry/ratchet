package bashgate

import "testing"

// TestSubstitutionConstructs lists the places where bash reads the text inside a
// substitution by other rules than outside, with what the gate does. The ones
// that run are compared with bash by the frames of the differential test.
func TestSubstitutionConstructs(t *testing.T) {
	checkGateCases(t, []gateCase{
		// Backquotes always ask, wherever bash would run them.
		{"echo `ls`", ActionAsk},
		{"echo \"`ls`\"", ActionAsk},
		{"echo `echo 'a`; touch MARK #'`", ActionAsk},
		{"A=`echo 'a`; touch MARK #'`", ActionAsk},
		{"echo \"`echo 'a\"{\\',b}' ; touch MARK #'`\"", ActionAsk},
		{"cat <<E\n`ls`\nE", ActionAsk},
		{"cat <<< `ls`", ActionAsk},
		{"echo $(echo `ls`)", ActionAsk},
		{"echo {a,`ls`}", ActionAsk},
		{"for i in `ls`; do echo $i; done", ActionAsk},
		{"case `ls` in a) ls;; esac", ActionAsk},
		{"echo a > `ls`", ActionAsk},
		{"echo ${A#`ls`}", ActionAsk},
		// A backquote that bash takes for text.
		{"git commit -m 'fix `foo`'", ActionAllow},
		{"echo \"a \\`b\\`\"", ActionAllow},
		{"echo a\\`b", ActionAllow},
		{"cat <<'E'\nuse `foo`\nE", ActionAllow},
		{"git commit -m \"$(cat <<'E'\nuse `foo`\nE\n)\"", ActionAllow},
		{"ls # it's `x", ActionAllow},
		// case patterns, comments and here-documents inside $(...)
		{"echo $(case a in a) ls;; esac)", ActionAllow},
		{"echo $(case a in (a) ls;; esac)", ActionAllow},
		{"echo \"$(ls # it's )\n)\"", ActionAllow},
		{"echo $(cat <<'E'\n)\nE\n)", ActionAllow},
		{"echo $(cat <<'E'\nx\nE\nls)", ActionAsk},
		{"echo $( (ls) )", ActionAllow},
		// always ask
		{"echo $((1+1))", ActionAsk},
		{"echo $((ls); ls)", ActionAsk},
		{"echo ${A#'}'}", ActionAsk},
		{"echo \"${A%\"}\"}\"", ActionAsk},
		{"echo ${A:-{a,b}}", ActionAsk},
		{"cat <(ls)", ActionAsk},
		{"tee >(cat)", ActionAsk},
		{"echo $'a'", ActionAsk},
		{"echo $\"a\"", ActionAsk},
		{"ls @(a|b)", ActionAsk},
		{"ls !(a)", ActionAsk},
		// `<&-` ends at the dash, so the rest is an argument
		{"ls <&-''", ActionAsk},
		{"ls 2>&-\"\"", ActionAsk},
		{"ls 2>&'1'", ActionAsk},
		{"ls <&-", ActionAllow},
		{"ls 2>&1", ActionAllow},
		// plain text for a shell that is not interactive
		{"echo \"$'a'\"", ActionAllow},
		{"echo !! !ls \"!$\"", ActionAllow},
		{"echo ^a^b^", ActionAllow},
	})
}
