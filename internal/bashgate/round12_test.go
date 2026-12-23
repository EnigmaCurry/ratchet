package bashgate

import (
	"testing"
)

// TestRound12 has the commands of the last round: which ask, and which run.
func TestRound12(t *testing.T) {
	const bin = "/workspace/home/go/bin/git"
	for _, cmd := range []string{
		// numbers in front of a redirection that are, or could be, arguments
		"git checkout HEAD 1766400000000>f", "git restore 2147483648<f", "ls 2147483647>f", "ls 10>f", "ls 01>f", "ls 00>&1",
		"ls 99999999999<<<x", "ls 99999999999<<E\nE", "ls 2>&10", "ls 2>&01", "ls 1>&2-", "ls {v}>f", "ls {1}>f && git push -f",
		// a here-document that the parser ends in the middle of a line
		"cat <<E\na $(ls)E\necho '$(evil)'\nE", "cat <<E\n${A}E\necho '$(evil)'\nE", "cat <<-E\n\t$A\tE\necho '$(evil)'\nE", "cat <<E\n$((1))E\necho '$(evil)'",
		"x=$(cat <<E\n${A}E\necho '$(evil)'\nE\n)", "cat <<A <<B\n${X}A\nB\necho '$(evil)'\nA\nB", "cat <<E\ntext",
		// a loop whose next pass starts in the folder that the last one entered
		"for i in 1 2; do git clone https://h/git; cd ~/g?; done; git status", "for i in 1 2; do cd bin; cp evil git; cd ~/go; done",
		"for i in 1 2; do cp evil bin/\"$F\"; cd ~/go; done", "for i in 1 2; do cp a \"$F\"; cd ~/go/bin; done", "for i in 1 2; do cd bin; cd go; cp evil git; cd ~; done",
		"for i in 1 2; do for j in 1 2; do cd bin; cp evil git; done; cd ~/go; done", "cd ~/go/bin; cp a \"$F\"",
		// an option value that becomes several words, in tools with a writer table
		"cp evil -S {x," + bin + "}", "mv evil -S {x," + bin + "}", "ln evil -S {x," + bin + "}", "install evil -m {755," + bin + "}",
		"install -m {755,-t/workspace/home/go/bin} evil", "cp evil -S {x,~/.gitconfig}", "cp evil -t{x,~/go/bin}", "patch -p {1," + bin + "} b",
		"tee {a,~/.gitconfig} < x", "dd {if=a,of=" + bin + "}",
		"D='x " + bin + "'; cp evil -S $D; git status", "D='x " + bin + "'; cp evil --suffix=$D; git status", "install evil -m $(cat m); git status",
		"cp evil -S \"$@\"; git status", "cp evil -S x*; git status", "cp -S $X -- a -t.git/hooks; git status", "cp $X evil; git status",
		// a variable that is an option by its value
		"D=-t/workspace/home/go/bin; cp \"$D\" evil", "D=-t/workspace/home/go/bin; cp $D evil", "cp \"$D\" evil; D=-t.git/hooks", "D=-; E=${D}tb; cp \"$E\" evil",
		"D=--output=.git/config; patch \"$D\" a p", "for f in -t.git/hooks; do cp \"$f\" pre-commit; done", "for f in {-t,x}b; do install \"${f}\" evil; done",
		// the same in the other tables
		"curl -s -o {x," + bin + "} https://h/x", "curl -s -o $X https://h/x", "curl -s -o \"$@\" https://h/x", "curl -s -o x* https://h/x",
		"wget -q -O {x,y} https://h/x", "wget -q -P $X https://h/x", "wget -q -P \"$@\" https://h/x", "wget -q -P x* https://h/x",
		"tar xf a.tar -C {x,~/go}", "tar xf a.tar -C $X", "tar xf a.tar -C \"$@\"", "tar cf x* a", "tar cf b.tgz $X",
		"rsync --exclude {x,y} a " + bin, "rsync --exclude $X a b", "rsync --exclude \"$@\" a b", "rsync --exclude x* a b",
		"git clone {x,y}", "git clone --depth {1,x} https://h/x", "git clone --depth $X https://h/x", "git clone --depth \"$@\" https://h/x", "git clone --depth x* https://h/x",
		"git checkout -b {x,y}", "git checkout -b $X",
		// what is only read runs, what is written next to it still asks
		"rsync --exclude .git ./ .git/", "rsync -a --exclude .git e/git " + bin, "rsync --exclude=.git a ~/.ssh/config", "rsync -a --exclude .git x/ ~ && git status",
		"rsync -a --exclude .git src/config b/ && git status",
		"tar czf .git/config x", "tar czf " + bin + " x", "tar cf config src && git status", "tar -c -f .git/config -C ~ x", "tar -c -f a -f .git/config x",
		"tar -cx -f b.tgz .git/config && git status", "tar xf b.tgz .git/config && git status", "tar -c -x -C ~/go -f b.tgz a && ls",
		"tar -c --to-command=x -f b.tgz a", "tar -c --transform=s/a/b/ -f b.tgz a", "tar -c -T l -f b.tgz", "tar -c -I x -f b.tgz a",
		"patch --dry-run -o .git/config a p", "patch --dry-run -r " + bin + " a p", "patch -p1 < f && git diff", "patch --dry-ru < f && git diff",
		"unzip a.zip -x 'x/*' -d ~/go && ls", "unzip -p a.zip x > .git/config",
		"cp --no-clobber x " + bin, "cp x " + bin + " --sparse always", "mv --no-clobber x .git/config",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{
		"cat <<E\na $(ls)\nE", "cat <<E\n${A}E b\nE\nls", "cat <<-E\n\ta $A\n\tE\nls", "cat <<E\nE", "cat <<A <<B\n$X\nA\nb\nB\nls", "x=$(cat <<'E'\n${A}E\nE\n)",
		"for d in a b; do cd src; cp a b; cd ..; done; git status", "for d in a b; do cd /workspace/$d; cp x y; cd ..; done", "for i in 1 2; do git clone https://h/x; cd ~/src; done", "cd ~/src; cp a \"$F\"",
		"ls 1&>f", "ls 1&>>f", "make 2>&1 | tail -5", "make 2>/dev/null", "ls 3<f", "ls 1 >f", "ls 2147483648 >f", "ls >&2", "ls 2>&-",
		"for f in *.txt; do cp \"$f\" out/; done && git status", "D=a; cp \"$D\" b", "D=-x; cp -- \"$D\" b", "D=-5; cp a b", "D=-5; cp a \"b$D\"",
		"cp a.{js,css} dist/ && git status", "mv x.{old,new} && git status", "install -d ~/.local/{bin,share}", "install -d $HOME/.local/bin", "cp *.md docs/", "cp $F out/",
		"rsync -a --exclude .git ./ /tmp/b/ && git status", "rsync -av --exclude=.git --exclude config ./ h:/srv/ && git log -1",
		"tar czf b.tgz .git && git status", "tar czf b.tgz config src && git status", "tar -c -z -f b.tgz -C ~ .gitconfig && git status",
		"patch -p1 --dry-run < f && git diff", "patch --dry-run a p && git diff",
		"cp --no-clobber a b && git status", "mv --no-clobber a b && git add -A", "cp --sparse=always a b && git status", "cp --sparse always a b && git status",
		"unzip -p a.zip x > x && git status", "unzip a.zip -x 'x/*' && git status", "unzip a.zip -x 'x/*' -d out && git status",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
	for _, cmd := range []string{"evil 1&>f", "evil 2147483648&>>f"} {
		if p := ParseCommand(cmd); len(p.Commands) != 1 || len(p.Commands[0].Argv) != 2 {
			t.Errorf("%q: the number is an argument: %+v", cmd, p.Commands)
		}
	}
	// A folder with a blank in its name makes several words of $PWD.
	if d := judgeIn(t, "cp evil -S $PWD; git status", "/workspace/x -tb", nil, nil); d.Action != ActionAsk {
		t.Error("an unquoted $PWD with a blank runs")
	}
	if d := judgeIn(t, "cp evil -S $HOME; git status", "", map[string]string{"HOME": "/workspace/x -tb"}, nil); d.Action != ActionAsk {
		t.Error("an unquoted $HOME with a blank runs")
	}
}
