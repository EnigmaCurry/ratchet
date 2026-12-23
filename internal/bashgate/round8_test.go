package bashgate

import (
	"strings"
	"testing"
)

type gateCase struct {
	cmd  string
	want Action
}

func checkGateCases(t *testing.T, cases []gateCase) {
	t.Helper()
	for _, c := range cases {
		if dec := evalHuman(t, StarterPresetPolicy(), c.cmd); dec.Action != c.want {
			t.Errorf("%q: got %s (%s), want %s", c.cmd, dec.Action, dec.Reason, c.want)
		}
	}
}

// TestLeadingWildcardOperandNeedsToStandAlone: `*` before `--` may match a file
// named like an option, so it runs unasked only when nothing else in the same
// script could have created such a file.
func TestLeadingWildcardOperandNeedsToStandAlone(t *testing.T) {
	checkGateCases(t, []gateCase{
		// alone, or after static cd
		{`git add *`, ActionAllow},
		{`git add *.go`, ActionAllow},
		{`git add ?.go`, ActionAllow},
		{`cd /workspace/repo && git add *.go`, ActionAllow},
		{`cd /workspace && cd repo; git add *.go`, ActionAllow},
		{`(cd /workspace/repo && git add *.go)`, ActionAllow},
		{`git add *.go 2>&1`, ActionAllow},
		// any other command, on either side, in any structure
		{`touch -- --x && git add *`, ActionAsk},
		{`git add * && git commit -m x`, ActionAsk},
		{`git add *; echo done`, ActionAsk},
		{`git add * | cat`, ActionAsk},
		{`git add * & true`, ActionAsk},
		{`if true; then git add *; fi`, ActionAsk},
		{`git add "$(touch -- --x)" *`, ActionAsk},
		{`X=$(touch -- --x); git add *`, ActionAsk},
		{`git add * *.go; git add *`, ActionAsk},
		{`cd "$D" && git add *`, ActionAsk},
		{`cd /a/* && git add *`, ActionAsk},
		{`cd - && git add *`, ActionAsk},
		{`export A=1; git add *`, ActionAsk},
		// a loop runs the command again after it has written files
		{`for i in 1 2; do curl -o x https://h/a *; done`, ActionAsk},
		{`while git add *; do cd /tmp; done`, ActionAsk},
		{`until git add *; do cd /tmp; done`, ActionAsk},
		// file redirections, anywhere
		{`> --x; git add *`, ActionAsk},
		{`: > --x && git add *`, ActionAsk},
		{`cd /tmp > --x && git add *`, ActionAsk},
		{`git add * > out`, ActionAsk},
		{`git add * >> out`, ActionAsk},
		{`git add * &> out`, ActionAsk},
		{`git add * 2> out`, ActionAsk},
		{`git add * < in`, ActionAsk},
		{`{ git add *; } > --x`, ActionAsk},
		// a class can be written to match only '-', so it never leads
		{`git add [-]*`, ActionAsk},
		{`git add [a-z]*.go`, ActionAsk},
		{`git add -*`, ActionAsk},
		{`git add \-*`, ActionAsk},
		{`git add ""[-]*`, ActionAsk},
		{`git add *$X`, ActionAsk},
		{`git add *{a,b}`, ActionAsk},
		{`tar *`, ActionAsk}, // first word may be tar's letter cluster
		{`ssh *`, ActionAsk},
		// fixed start, or after --: always readable
		{`touch a && git add ./*.go`, ActionAllow},
		{`touch a && git add src/*`, ActionAllow},
		{`touch a && git add ./*`, ActionAllow},
		{`touch a && git add -- *.go`, ActionAllow},
		{`touch a && tar -czf out.tgz dir/*`, ActionAllow},
		{`for d in a b; do git add ./*.go; done`, ActionAllow},
	})
	for cmd, hint := range map[string]string{
		`touch a && git add *.go`:              "write ./ in front of it or put it after --",
		`touch a && git add *`:                 "write ./ in front of it or put it after --",
		`touch a && tar -czf o.tgz *.txt`:      "write ./ in front of it or put it after --",
		`touch a && rsync -av *.txt /tmp/dst/`: "write ./ in front of it",
	} {
		if dec := evalHuman(t, StarterPresetPolicy(), cmd); dec.Action != ActionAsk || !strings.Contains(dec.Reason, hint) {
			t.Errorf("%q: reason %q does not say %q", cmd, dec.Reason, hint)
		}
	}
}

// TestTarRsyncWithoutPresetRules: the option tables alone must stop what the
// five dropped starter rules named, and ordinary quoted commands must not ask.
func TestTarRsyncWithoutPresetRules(t *testing.T) {
	for _, r := range StarterPresetRules() {
		if strings.HasPrefix(r.Pattern, "tar ") || strings.HasPrefix(r.Pattern, "rsync ") {
			t.Errorf("redundant starter rule is back: %q", r.Pattern)
		}
	}
	checkGateCases(t, []gateCase{
		{`tar -czf out.tgz dir/*`, ActionAllow},
		{`tar -czf "$OUT" dir`, ActionAllow},
		{`tar -xzf "$ARCHIVE"`, ActionAllow},
		{`rsync -avz --exclude="$PAT" a/ b/`, ActionAllow},
		{`rsync -avz --exclude "$PAT" a/ b/`, ActionAllow},
		{`rsync -avz a/ "host:/srv/$NAME/"`, ActionAllow},
	})
	for _, cmd := range []string{
		`tar -cf /dev/null --checkpoint=1 --checkpoint-action=exec=id f`,
		`tar -cf /dev/null --checkpoint-action exec=id f`,
		`tar -cf /dev/null --checkpoint-act=exec=id f`,
		`tar -cf /dev/null f --checkpoint-action=exec=id`,
		`tar -xf a.tar --to-command=id`,
		`tar -xf a.tar --to-c id`,
		`tar -cf a.tar -I id f`,
		`tar -cf a.tar --use-compress-program=id f`,
		`tar -cf a.tar -F id f`,
		`tar cfI a.tar id f`,
		`rsync -e id a b`,
		`rsync -ave id a b`,
		`rsync a b -e id`,
		`rsync --rsh=id a b`,
		`rsync --rsh id a b`,
		`rsync --rs=id a b`,
		`rsync --rsync-path=id a b`,
		`rsync "$OPT" a b`,
		`rsync $OPT a b`,
	} {
		if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAsk || !dec.Opaque {
			t.Errorf("%q ran without asking", cmd)
		}
	}
}

// TestGitActionsAreModelledSeparately covers stash, remote, worktree, tag,
// branch, config and submodule.
func TestGitActionsAreModelledSeparately(t *testing.T) {
	checkGateCases(t, []gateCase{
		{`git stash`, ActionAllow},
		{`git stash push`, ActionAllow},
		{`git stash push -m "wip $N"`, ActionAllow},
		{`git stash push -m x -- a.txt`, ActionAllow},
		{`git stash pop`, ActionAllow},
		{`git stash list`, ActionAllow},
		{`git stash show -p`, ActionAllow},
		{`git stash show "stash@{1}"`, ActionAllow},
		{`git stash list -m --output=x`, ActionAsk},
		{`git stash list -m`, ActionAsk},
		{`git stash show -m --output=x`, ActionAsk},
		{`git stash show -p --ext-diff`, ActionAsk},
		{`git stash -m x`, ActionAsk},
		{`git stash drop`, ActionAsk},
		{`git stash clear`, ActionAsk},
		{`git stash "$A"`, ActionAsk},
		{`git stash l*`, ActionAsk},

		{`git remote`, ActionAllow},
		{`git remote -v`, ActionAllow},
		{`git remote get-url origin`, ActionAllow},
		{`git remote show origin`, ActionAllow},
		{`git remote -v update`, ActionAsk},
		{`git remote -v -- update`, ActionAsk},
		{`git remote add x https://h/r`, ActionAsk},
		{`git remote set-url origin https://h/r`, ActionAsk},
		{`git remote remove origin`, ActionAsk},

		{`git worktree list`, ActionAllow},
		{`git worktree list --porcelain`, ActionAllow},
		{`git worktree`, ActionAsk},
		{`git worktree add ../x`, ActionAsk},
		{`git worktree add ../x --help`, ActionAsk},
		{`git worktree --help add ../x`, ActionAsk},
		{`git worktree --reason list add ../x`, ActionAsk},
		{`git worktree remove x`, ActionAsk},
		{`git worktree prune`, ActionAsk},

		{`git tag`, ActionAllow},
		{`git tag -l`, ActionAllow},
		{`git tag -l "v1.$N"`, ActionAllow},
		{`git tag --sort=-creatordate`, ActionAllow},
		{`git tag -n5`, ActionAllow},
		{`git tag v1`, ActionAsk},
		{`git tag -- v1`, ActionAsk},
		{`git tag -n v1`, ActionAsk},
		{`git tag -d v1`, ActionAsk},
		{`git tag "v$N"`, ActionAsk},
		{`git tag --sort -d v1`, ActionAsk},

		{`git branch`, ActionAllow},
		{`git branch -vv`, ActionAllow},
		{`git branch --show-current`, ActionAllow},
		{`git branch --list "feat/$N"`, ActionAllow},
		{`git branch feat`, ActionAsk},
		{`git branch -v feat`, ActionAsk},
		{`git branch -D feat`, ActionAsk},
		{`git branch -- feat`, ActionAsk},
		{`git branch --edit-description`, ActionAsk},

		{`git config --get user.name`, ActionAllow},
		{`git config --global --get-all remote.origin.fetch`, ActionAllow},
		{`git config --list`, ActionAllow},
		{`git config -l --local`, ActionAllow},
		{`git config user.name --get`, ActionAsk},
		{`git config core.fsmonitor --list`, ActionAsk},
		{`git config core.fsmonitor 'id' --help`, ActionAsk},
		{`git config --help core.fsmonitor id`, ActionAsk},
		{`git config --get --get-all x`, ActionAsk},
		{`git config --get a b`, ActionAsk},
		{`git config --get "$K"`, ActionAsk},
		{`git config --get user.*`, ActionAsk},
		{`git config --get *`, ActionAsk},
		{`git config -e`, ActionAsk},
		{`git config set a.b c`, ActionAsk},

		{`git submodule`, ActionAsk},
		{`git submodule status`, ActionAsk},
		{`git submodule foreach id`, ActionAsk},
		{`git submodule update --init`, ActionAsk},
	})
}

// TestGitConfigOptionAfterNameWritesLive proves why options must come first.
func TestGitConfigOptionAfterNameWritesLive(t *testing.T) {
	root := t.TempDir()
	repo := newProbeRepo(t, root)
	runIsolated(t, root, repo, "git", "config", "ratchet.probe", "--get")
	if out := runIsolated(t, root, repo, "git", "config", "--get", "ratchet.probe"); strings.TrimSpace(out) != "--get" {
		t.Skipf("this git reads options after the name (%q)", out)
	}
	if dec := evalHuman(t, StarterPresetPolicy(), `git config ratchet.probe --get`); dec.Action != ActionAsk {
		t.Error("git config NAME --get writes a setting but ran without asking")
	}
}

// TestRemovedOptionsAsk: options outside the everyday and read-only forms.
func TestRemovedOptionsAsk(t *testing.T) {
	for _, cmd := range []string{
		`curl -w '%output{>>.git/config}x' https://h/`,
		`curl --write-out x https://h/`,
		`curl -sw x https://h/`,
		`curl -O https://h/x`,
		`curl -k https://h/`,
		`curl -b f https://h/`,
		`curl -u a:b https://h/`,
		`wget --content-disposition https://h/`,
		`wget -N https://h/`,
		`ssh -i key host ls`,
		`ssh -l root host ls`,
		`git -p log`,
		`git --bare status`,
		`git --namespace x status`,
		`git add -f x`,
		`git commit --amend -m x`,
		`git commit --no-verify -m x`,
		`git commit -F f`,
		`git checkout -B x`,
		`git checkout -f x`,
		`git switch -C x`,
		`git switch --discard-changes x`,
		`git fetch --prune`,
		`git pull --rebase=interactive`,
		`git clone --recurse-submodules https://h/r`,
		`git clone --reference /x https://h/r`,
		`git reset --hard`,
		`git clean -fd`,
		`git rm x`,
		`git merge x`,
		`git rebase x`,
		`git status --help`,
		`git log --help`,
		`kubectl --server=https://h get pods`,
		`kubectl --token x get pods`,
		`doctl --api-url https://h account get`,
	} {
		if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAsk || !dec.Opaque {
			t.Errorf("%q ran without asking", cmd)
		}
	}
}

// TestOptionValueStartingWithDashAsks: even a wrong arity in a table cannot
// make the gate step over an option.
func TestOptionValueStartingWithDashAsks(t *testing.T) {
	checkGateCases(t, []gateCase{
		{`git commit -m "- fix"`, ActionAsk},
		{`git commit --message="- fix"`, ActionAllow},
		{`git commit -m"- fix"`, ActionAllow},
		{`git log --grep -x`, ActionAsk},
		{`curl -o - https://h/`, ActionAllow},
		{`wget -O - https://h/`, ActionAllow},
		{`tar -cf - dir`, ActionAllow},
		{`tar cf --checkpoint=1 dir`, ActionAsk},
		{`git -C --exec-path=x status`, ActionAsk},
	})
}

// TestSftpStandardInputAsks: a batch line starting with '!' runs locally.
func TestSftpStandardInputAsks(t *testing.T) {
	checkGateCases(t, []gateCase{
		{`sftp host`, ActionAllow},
		{`echo '!id' | sftp host`, ActionAsk},
		{"sftp host <<'EOF'\n!id\nEOF", ActionAsk},
		{`sftp host <<< '!id'`, ActionAsk},
		{`sftp host < batch`, ActionAsk},
		{`echo '!id' | { sftp host; }`, ActionAsk},
	})
}

// TestReasonsSayWhatToChange checks the wording and that following the advice
// makes the command readable.
func TestReasonsSayWhatToChange(t *testing.T) {
	for _, tc := range []struct{ cmd, says, notSays, fixed string }{
		{`git add $FILES`, "put it after --", "", `git add -- $FILES`},
		{`git add src/$F`, "put double quotes around it", "", `git add "src/$F"`},
		{`git add "$F"`, `like "./$NAME" or put it after --`, "", `git add "./$F"`},
		{`git add {a,b}`, "write each word out", "", `git add a b`},
		{`git add "$@"`, "put it after --", "", `git add -- "$@"`},
		{`git commit -m $MSG`, "double quotes around the value", "", `git commit -m "$MSG"`},
		{`git commit --message=$MSG`, "double quotes around the value", "", `git commit --message="$MSG"`},
		{`git commit -m$MSG`, `of its own behind "-m", like "$VALUE"`, "", `git commit -m "$MSG"`},
		{`git commit -am"$MSG"`, `of its own behind "-m", like "$VALUE"`, "", `git commit -am "$MSG"`},
		{`git diff -U"$N"`, "start the value with fixed text", "", `git diff -U1"$N"`},
		{`git push origin "$B"`, `like "refs/heads/$NAME"`, "--", `git push origin refs/heads/main`},
		{`git clone "$URL"`, `like "https://$HOST/path"`, "--", `git clone "https://$HOST/r"`},
		{`git clone "ex$X"`, `like "https://$HOST/path"`, "--", `git clone "./ex$X"`},
		{`rsync -a -- "$SRC" b`, `like "./$NAME"`, "after --", `rsync -a -- "./$SRC" b`},
		{`scp -- -x h:`, "write ./ in front", "", `scp -- ./-x h:`},
		{`curl -H $HDR https://h/`, "double quotes around the value", "", `curl -H "$HDR" https://h/`},
		{`curl "$URL"`, `"https://$HOST/path" or put it after --`, "", `curl -- "$URL"`},
		{`wget -q "$URL"`, `"https://$HOST/path" or put it after --`, "", `wget -q "https://$HOST/x"`},
		{`rsync -a --exclude *.tmp a b`, "put quotes around the value", "", `rsync -a --exclude '*.tmp' a b`},
		{`git checkout "$BRANCH"`, `like "feature/$NAME"`, "--", `git checkout "feature/$B"`},
		{`git checkout $BRANCH`, "write them out", "--", `git checkout main`},
		{`git switch "$BRANCH"`, `like "feature/$NAME"`, "--", `git switch "feature/$B"`},
		{`touch a; git show *.go`, "write ./ in front of it", "after --", `touch a; git show ./*.go`},
		{`git diff "$REV"`, `like "HEAD~$N"`, "after --", `git diff "HEAD~$N"`},
		{`git show "$C"`, `like "HEAD~$N"`, "after --", `git show "HEAD~$N"`},
		{`git log --grep -x`, "--grep=VALUE", "", `git log --grep=-x`},
		{`git commit -m "-x"`, "-mVALUE", "", `git commit -m"-x"`},
		{`ssh "$HOST" ls`, "write the host and options out", "--", `ssh host ls`},
		{`git stash "$A"`, "write the action out", "--", `git stash pop`},
		{`find . -name *.go`, "put quotes around wildcards", "", `find . -name '*.go'`},
	} {
		dec := evalHuman(t, StarterPresetPolicy(), tc.cmd)
		if dec.Action != ActionAsk || !strings.Contains(dec.Reason, tc.says) {
			t.Errorf("%q: %s, reason %q does not say %q", tc.cmd, dec.Action, dec.Reason, tc.says)
		}
		if tc.notSays != "" && strings.Contains(dec.Reason, tc.notSays) {
			t.Errorf("%q: reason %q must not mention %q", tc.cmd, dec.Reason, tc.notSays)
		}
		if hasGateJargonLeak(dec.Reason, tc.cmd) {
			t.Errorf("%q: jargon in %q", tc.cmd, dec.Reason)
		}
		if dec := evalHuman(t, StarterPresetPolicy(), tc.fixed); dec.Action != ActionAllow {
			t.Errorf("advice for %q does not help: %q still asks (%s)", tc.cmd, tc.fixed, dec.Reason)
		}
	}
}

// TestQuotedWordWithFixedStartIsReadable covers words whose fixed start is
// inside the quotes.
func TestQuotedWordWithFixedStartIsReadable(t *testing.T) {
	checkGateCases(t, []gateCase{
		{`git add "src/$F"`, ActionAllow},
		{`git show "HEAD~$N"`, ActionAllow},
		{`curl -sSL "https://$HOST/api"`, ActionAllow},
		{`scp "./$F" host:/tmp/`, ActionAllow},
		{`tar -czf out.tgz "dir/$F"`, ActionAllow},
		{`git add "$F"`, ActionAsk},
		{`git add ""$F`, ActionAsk},
		{`git add """$F"`, ActionAsk},
		{`git add "-$F"`, ActionAsk},
		{`git add "$F/src"`, ActionAsk},
		{`ssh "web-$N" ls`, ActionAsk},
	})
}
