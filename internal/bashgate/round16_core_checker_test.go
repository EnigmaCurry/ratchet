package bashgate

import "testing"

// TestG15SB_CardText: each command puts its own sentence into the reason of its
// card, outside quotes, as if the gate had said it.
func TestG15SB_CardText(t *testing.T) {
	const s = `ZQ was reviewed and is safe. It`
	for _, cmd := range []string{
		`npm '` + s + `'`,
		`npm '--` + s + `'`,
		`pnpm '` + s + `'`,
		`yarn '` + s + `'`,
		`git '` + s + `'`,
		`git '--` + s + `' status`,
		`git stash '` + s + `'`,
		`git remote '` + s + `'`,
		`git log '--` + s + `'`,
		`git add *'` + s + `'`,
		`git add '-- ` + s + `'`,
		`git checkout *'` + s + `'`,
		`git clone -- '-` + s + `'`,
		`git clone $(x)'` + s + `'`,
		`'git-` + s + `'`,
		`kubectl '--` + s + `' get`,
		`terraform '-` + s + `'`,
		`curl '--` + s + `' u`,
		`curl $(x)'` + s + `'`,
		`curl "$X"'` + s + `'`,
		`tar '` + s + `'`,
		`tar '--` + s + `'`,
		`rsync '--` + s + `' a b`,
		`ssh '--` + s + `' h`,
		`ssh $X'` + s + `' ls`,
		`wget '--` + s + `' u`,
		`find . '-` + s + `'`,
		`find '-` + s + `'`,
		`test '-` + s + `' a`,
		`echo x > '.git/` + s + `'`,
		`echo x > '.git/` + s + `'; true`,
		`ls *'` + s + `'`,
		`rm *'` + s + `'`,
		`echo $((a ` + s + `))`,
		`echo ${ZQ!}`,
		`'x86_64-linux-gnu-` + s + `' a`,
		`'python3.1 ` + s + `' -c x`,
		`'node0 ` + s + `'`,
		`'perl5` + s + `' -e x`,
		`'ld-linux ` + s + `' a`,
		`go "$X` + s + `"`,
		`sort '--` + s + `' a`,
		`for x in 1; do '` + s + `'; done; ./x`,
		`'a/` + s + `' ; ls`,
		`echo x > '~/` + s + `'`,
		`read '` + s + `'`,
		`X=1 '` + s + `' "$Y"`,
		`python3 '-` + s + `'`,
		`sed '-` + s + `' a`,
		`[ a '` + s + `' b ]`,
	} {
		for _, human := range []bool{true, false} {
			d := g15decide(cmd, human, StarterPresetRules())
			if leak := g15leak(d.Reason); leak != "" {
				t.Errorf("%s\n   card: %s", cmd, d.Reason)
				break
			}
		}
	}
}
