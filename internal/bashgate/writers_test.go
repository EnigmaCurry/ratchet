package bashgate

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func judgeIn(t testing.TB, cmd, cwd string, pod, bot map[string]string) Decision {
	t.Helper()
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: cwd, Tool: "bash", HumanStarted: true, PodEnv: pod, BotEnv: bot,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: StarterPresetRules()}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// writerCommands has every program of fileWriters, and the subcommands, in
// forms that write and in forms that only read: there is no difference.
var writerCommands = []string{
	"cp a b", "mv a b", "ln -s a b", "install a b", "install -d a", "tee a", "truncate -s 0 a", "patch -p1", "patch --dry-run a p",
	"curl -s https://h/x", "curl -so x https://h/x", "wget -q https://h/x", "wget -qO- https://h/x", "wget --spider https://h/x", "scp h:a b", "rsync -a a b", "rsync -n a b", "sftp h:a b",
	"tar xf a.tar", "tar tf a.tar", "tar cf a.tar b", "unzip a.zip", "unzip -l a.zip", "unzip -p a.zip x",
	"git clone https://h/x", "git -C d clone https://h/x", "git worktree list", "go install ./...", "go -C d install ./a", "go \"$X\" ./a", "cargo install a", "cargo +nightly install a",
	"rename x y a", "link a b", "rcp h:a b", "cpio -i", "bsdtar xf a", "ar x a", "gzip a", "gunzip a.gz", "bzip2 a", "bunzip2 a.bz2", "xz a", "unxz a.xz", "zstd a", "unzstd a.zst",
	"7z x a", "7za x a", "7zr x a", "zip a b", "dpkg -x a b", "dpkg-deb -x a b", "sort -o b a", "shuf -ob a", "split a", "csplit a 1", "uniq a b", "iconv -o b a", "sort $X", "gsort --outp=b a",
	"kubectl cp p:/a b", "kubectl -n x cp p:/a b", "kubectl \"$X\" p:/a b", "kubectl \"\" cp p:/a b", "kubectl - cp p:/a b", "kubectl {cp,x} b", "kubectl --context $X cp p:/a b", "go -C d \"$X\" ./a", "go -C d {install,-v} ./a", "go -C d in\"$X\"stall ./a", "cargo +nightly $X a", "cargo -q $X a",
	"gcp a b", "gmv a b", "gtar xf a", "wget2 https://h/x", "hub clone https://h/x", "./gcp a b", "uv run cp a b", "uv tool run cp a b", "uvx cp a b", "npx cp a b", "mise exec -- cp a b", "mise x -- gcp a b",
	"uncompress c.Z", "zstdmt -d a.zst -o b", "zstdcat a.zst -o b", "pzstd a", "lz4c -d a b", "lz4cat a.lz4 b", "p7zip a", "rename.ul a b c", "gcc-ar rcs b a", "llvm-ar-19 x a", "aarch64-linux-gnu-ar rcs b a", "x86_64-linux-gnu-gcc-ar-14 rcs b a", "ptar -cf b a", "gpgtar -x a", "gio copy a b", "rclone copy a b", "gzexe a", "bzexe a", "savelog a", "fallocate -l 9 a", "tar-1.35 xf a", "go1.22 install ./a",
	"tree -o f", "tree -aLo 2 f", "tree -R -H . -L 1", "less -o f a", "less --log f a", "file -C -m a", "file --comp -m a", "inotifywait -mo f a", "fsnotifywait --outfile=f a", "ab -n 1 -e f https://h/", "ss -D f", "ss --diag=f", "gprof -s a", "journalctl --cursor-file=f",
	"eslint --fix a", "eslint -o f a", "yq -i .a=1 cfg", "yq eval --inplace .a=1 cfg", "yq -yi .a=1 cfg", "yq --in-p .a=1 cfg", "yq -s .a cfg", "yq --split-exp-file e . f", "xxd a cfg", "xxd -r -p a cfg", "xxd -ps a cfg", "xxd -- a cfg", "setterm --dump 1", "setterm -append 1", "apt install x", "apt-get update", "apt-get -y upgrade", "apt remove x", "apt -o Dpkg::Pre-Invoke::=x list", "apt-get -c f check", "apt edit-sources", "inotifywait --o f a", "fsnotifywait --out f a", "file --c -m a", "gprof --s a", "journalctl --cu f", "journalctl --rotate", "journalctl --vacuum-size=1M", "journalctl --vac 1",
	"ss -K dst 1", "ss --ki dst 1", "ss --d f", "eslint --f a", "setterm --dum 1", "setterm -d 1", "tree --output=f", "tree --o f", "less -h5of a", "less -Pxo a", "less --log f a", "openssl rehash d", "openssl ca -in a", "openssl x509 -in a -outform DER", "openssl ec -in a -outpubkey f",
	"openssl ocsp -reqout f", "openssl", "openssl srp -add u", "openssl cms -verify -signer s", "openssl frob", "openssl req -x509", "openssl x509 -req -CA b", "openssl s_client -msgfile f", "openssl dgst -provider ./x a", "less '+!touch m' a", "less -- '+s m' a", "less ++o a", "less '-N+!./x' a", "less -N+G a", "less --cmd='!./x' a", "less --cm x a", "less -kf a", "less --lesskey-src=f a", "less --lesskey-c x a", "zless '-X+!./x' a", "lz4less +x a", "zstless +x a", "less \"+$X\" a", "zless -om a", "xzless -om a", "pager -o m a", "openssl req -config f", "openssl dgst -engine ./x a", "openssl list -provider-path=d", "openssl kdf -secret f", "ffprobe -v error a.mp4", "ffprobe -o f a", "ffprobe -report a", "openssl genrsa -out f 2048", "openssl req -x509 -newkey rsa:2048 -keyout f", "openssl rand --out=f 8", "ffmpeg -i a b", "ffmpeg -version",
	"gh repo clone o/r", "gh -R o/r release download v1", "gh release download", "gh run download 1", "gh gist clone 1", "gh repo --help clone o/r",
	"kubectl kustomize . -o f", "kubectl kustomize -of .", "kubectl kustomize --output=f .", "kubectl cluster-info dump --output-directory=d", "kubectl cluster-info dump --output-directory d",
	"/bin/cp a b", "FOO=1 cp a b", "'cp' a b", "c\"p\" a b",
}

// TestAWriterNextToATabledProgramAsks: whatever its arguments, in any order and
// nesting. dd is left out: a starter rule asks about it anyway.
func TestAWriterNextToATabledProgramAsks(t *testing.T) {
	forms := []string{"%s; %s", "%s && %s", "%s || %s", "%s | %s", "%s & %s", "%s\n%s", "(%s); %s", "{ %s; }; %s", "if %s; then %s; fi", "for i in 1 2; do %s; %s; done", "while %s; do %s; done", "%s \"$(%s)\"", "x=$(%s); %s", "case x in x) %s;; esac; %s", "export X=$(%s); %s", "for i in $(%s); do %s; done", "cat <<E\n$(%s)\nE\n%s", "cat <<< \"$(%s)\"; %s", "! %s; %s", "until %s; do %s; done"}
	n := 0
	for _, w := range writerCommands {
		for _, other := range []string{"git status", "git --version", "curl -s https://h/y", "wget -q https://h/y", "ssh h ls", "scp a h:b", "sftp h:a", "rsync a h:b", "tar tf b.tar", "kubectl get pods", "terraform plan", "doctl account get", "hub status", "slogin h ls", "uv run git status", "mise x -- git status"} {
			for _, form := range forms {
				for _, cmd := range []string{fmt.Sprintf(form, w, other), fmt.Sprintf(form, other, w)} {
					n++
					if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
						t.Errorf("runs: %q", cmd)
					}
				}
			}
		}
	}
	t.Logf("%d scripts", n)
	for _, prog := range []string{"git", "curl", "wget", "ssh", "scp", "sftp", "rsync", "tar", "kubectl", "terraform", "doctl"} {
		if !hasOptionTable(prog) {
			t.Errorf("%s has no option table any more", prog)
		}
	}
	for cmd, want := range map[string]string{
		"cp a b && git status":                      "Runs cp, which can write files, in the same command as git; a file written first could change what that program runs.",
		"curl -s https://h/x; curl -s https://h/y":  "Runs curl, which can write files, in the same command as another curl; ",
		"until curl -s https://h/x; do true; done":  "Runs curl, which can write files, in a loop; a file written by one pass could change what curl runs in the next. ",
		"git clone https://h/x && git -C x status":  "Runs git clone, which writes files, in the same command as another git; ",
		"echo x > b/config && cp a b && git status": "Runs cp, ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, want) {
			t.Errorf("%q: %s, want %q", cmd, d.Reason, want)
		}
	}
}

// curlPrints are curl commands that write no file; next to another tabled program
// they ask, alone they run.
var curlPrints = []string{
	"curl https://h/x", "curl -s https://h/x", "curl -fsSL https://h/x", "curl -sSL -H 'A: b' https://h/x", "curl -XPOST -d '{\"o\":1}' https://h/x", "curl -X POST --data 'a' https://h/x", "curl -HOost:x https://h/x",
	"curl -I https://h/x", "curl --head --silent https://h/x", "curl -- https://h/-o", "curl -d - https://h/x", "/usr/bin/curl -s https://h/x", "FOO=1 curl https://h/x", "curl --version", "curl -o /dev/null https://h/x", "curl -s -o /dev/null https://h/x", "curl https://h/x -o -", "curl --output /dev/null https://h/x", "curl --output - https://h/x", "curl --output=/dev/null https://h/x", "curl -o/dev/null https://h/x", "curl -o- https://h/x", "curl '-o' \"/dev/null\" https://h/x", "curl -o /dev/null -o - https://h/x https://h/y", "curl https://h/x?a=1", "curl -s \"https://h/$ID\"", "curl https://h/\"$ID\"/x", "curl https://\"$H\"/x?a=*", "curl -H \"Authorization: Bearer $TOKEN\" https://h/x", "curl -H \"$A\" https://h/x", "curl -sH \"$A\" --data \"$(cat f)\" \"https://h/${ID}?q=$Q\"", "curl -X \"$M\" https://h/x", "curl -d @\"$F\" https://h/x", "curl \"https://h/$ID\" -o /dev/null", "curl -- \"h$X\"",
	"curl -so /dev/null https://h/x", "curl -sSo- https://h/x", "curl -fsSLo - https://h/x", "curl -- \"$X\"", "curl -s -- \"$X\" \"$Y\"", "curl -- $X", "curl -- https://h/{a,b}", "curl -- -o f", "curl -so /dev/null -w '%{http_code}' https://h/x", "curl -w'%{http_code}\\n' -s https://h/x", "curl --write-out x -H \"$A\" -- \"$X\"",
}

// TestAWriterAloneAsks: a program that can write files asks whatever its
// arguments are, and curl when it can write a file.
func TestAWriterAloneAsks(t *testing.T) {
	cmds := []string{
		"cp ~/Downloads/*.pdf .", "cp $F out/", "cp a b && make", "cp a b; mv b c; ls c", "for f in *.txt; do cp \"$f\" out/; done", "FLAGS=-v; go test ./... && cp \"$F\" out/", "go install ./... && go vet ./...", "cd x && make && cp a b",
		"cp x ~/.bashrc", "cp x .git/config", "tee ~/.gitconfig < x", "cp evil/bootstrap.sh /workspace/etc/", "tar xf a.tar -C ~", "patch -o ~/.gitconfig a p", "cp evil ~/go/bin/ls; ls", "go install ./a && a", "truncate -s 0 ~/go/bin/gosec; gosec ./...",
		"ls | sort -o f", "make | tee log", "echo $(cp a b)", "cp a b &", "{ cp a b; }", "if cp a b; then ls; fi", "! cp a b", "cp --version", "wget -qO- https://h/x", "cp a b; gh pr create",
		"curl -o f https://h/x", "curl -so /dev/nul https://h/x", "curl -sSo f https://h/x", "curl -sXo /dev/null https://h/x -O", "curl -s -w '%output{f}x' https://h/x", "curl -w%output{f} https://h/x", "curl -sw @fmt https://h/x", "curl -w@fmt https://h/x", "curl --write-out=@fmt https://h/x", "curl -w \"%{x}$F\" https://h/x", "curl -w \"$F\" https://h/x", "curl -w\"x$F\" https://h/x", "curl -w -o https://h/x", "curl -H -- \"$X\"", "curl \"$X\" -- https://h/x", "curl -o f -- \"$X\"", "curl -o /dev/null -o f https://h/x https://h/y", "curl -o -o /dev/null https://h/x", "curl -o /dev/null -O https://h/x", "curl -o /dev/null --output-dir d https://h/x", "curl -o /dev/./null https://h/x", "curl -o /dev/nul https://h/x", "curl -o /dev/null/ https://h/x", "curl -o /dev/stdout https://h/x", "curl -o ./- https://h/x", "curl --output=- https://h/x", "curl --out /dev/null https://h/x", "curl -o $NULL https://h/x", "curl -o /dev/nul? https://h/x", "curl -o {-,f} https://h/x", "curl $O /dev/null https://h/x", "wget -O - https://h/x", "wget -O /dev/null https://h/x", "curl -of https://h/x", "curl -sSLo f https://h/x", "curl --output f https://h/x", "curl --output=f https://h/x", "curl -O https://h/x", "curl -sO https://h/x", "curl --remote-name-all https://h/x",
		"curl --output-dir d https://h/x", "curl -D h https://h/x", "curl --dump-header h https://h/x", "curl -c j https://h/x", "curl --cookie-jar j https://h/x", "curl --trace t https://h/x", "curl --trace-ascii t https://h/x", "curl --stderr e https://h/x", "curl --libcurl c https://h/x",
		"curl --etag-save e https://h/x", "curl --hsts h https://h/x", "curl --alt-svc a https://h/x", "curl --ssl-sessions s https://h/x", "curl -J https://h/x", "curl -K c https://h/x", "curl --config c https://h/x", "curl -w '%output{f}' https://h/x", "curl --outpu f https://h/x", "curl --next https://h/x", "curl -Z https://h/x",
		"curl \"$U\"", "curl $U", "curl https://h/$ID", "curl https://h/{a,b}", "curl https://h/{a,b}\"$X\"", "curl -H $A https://h/x", "curl -H {a,b} https://h/x", "curl -H \"$@\" https://h/x", "curl https://h/\"$@\"", "curl -H\"$A\" https://h/x", "curl --header=\"$A\" https://h/x", "curl -d -H \"$X\" https://h/x", "curl -s \"$X\" https://h/x", "curl *", "curl ?https://h/x", "curl [h]ttps://h/x", "curl \"\"$X", "curl \"$X\"https://h/x", "curl -\"$X\" https://h/x", "curl -o \"$F\" https://h/x", "curl -o /dev/\"$F\" https://h/x", "curl -K \"$F\"", "O=-of; curl $O https://h/x", "curl -s https://h/x -o f", "curl https://h/x | tee f", "curl -s https://h/x | sort -o f",
	}
	for _, w := range writerCommands {
		if !strings.HasPrefix(w, "curl -s ") {
			cmds = append(cmds, w)
		}
	}
	policies := map[string][]model.BashApprovalRule{"starter": StarterPresetRules(), "allow *": {{Action: "allow", Pattern: "*"}}, "wildcards": {{Action: "allow", Pattern: "cp *"}, {Action: "allow", Pattern: "curl *"}, {Action: "allow", Pattern: "* *"}, {Action: "allow", Pattern: "c[pu]*"}}}
	for name, rules := range policies {
		for _, human := range []bool{true, false} {
			for _, cmd := range cmds {
				if d := engineAsks(t, NewRuleEngine(), cmd, human, rules...); d.Action != ActionAsk {
					t.Errorf("%s, human=%v: runs %q", name, human, cmd)
				}
			}
		}
	}
	for _, cmd := range append([]string{
		"curl -s https://h/x | jq .", "curl -s https://h/x > f", "git status && git diff && git add ./x", "ssh h ls && kubectl get pods", "git pull && make", "go test ./... && git status", "go test $FLAGS ./...", "go test -run \"$T\" ./... && git diff", "cargo test \"$T\" && git status", "cargo +nightly test \"$T\"",
		"go vet ./*", "echo x > f", "mkdir -p a/b", "rm a", "make", "cat a", "zcat a.gz", "kubectl logs \"$POD\"", "kubectl -n x logs -f \"$POD\"", "kubectl get cp", "for p in $L; do kubectl logs \"$p\"; done", "kubectl get pods; kubectl logs \"$POD\" | sort", "git status; kubectl describe pod/\"$P\"", "du -sh * | sort -h", "git log | sort", "curl -s https://h/x | sort -u", "kubectl get pods",
	}, curlPrints...) {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
	for cmd, want := range map[string]string{
		"cp a b":                 "Runs cp, which can write files; the gate does not check where they go. Only an allow rule for exactly this command, without wildcards, lets it run unasked.",
		"cp $X b":                "Runs cp, which can write files; the gate does not check where they go.",
		"cd x; cp a b":           "Runs cp, which can write files; the gate does not check where they go. An allow rule for exactly this command counts only when nothing else is in the call.",
		"gcp a":                  "Runs cp, ",
		"git clone https://h/x":  "Runs git clone, which writes files; the gate does not check where they go. Only an allow rule",
		"git -C d worktree list": "Runs git worktree, which can write files; ",
		"go -C d install ./a":    "Runs go install, which writes files; ",
		"go -C d \"$X\"":         `Runs go with a variable or wildcard ("$X") that could be install, which writes files; `,
		"kubectl -n x cp p:/a b": "Runs kubectl cp, which writes files; ",
		"sort -o f a":            "Runs sort with -o, which writes files; ",
		"sort --output=f a":      "Runs sort with --output, which writes files; ",
		"sort -T d a":            `Runs sort with "-T", which is not on the gate's list of options that write no files; `,
		"uniq a b":               "Runs uniq with two file names, which writes files; ",
		"sort *.txt":             `Runs sort with a variable or wildcard ("*.txt") that could make it write files; the gate does not check where they go.`,
		"curl -so f https://h/x": "Runs curl with -o, which writes files; ",
		"sort '--x (((' a":       `Runs sort with "--x (((", which is not on the gate's list`,
		"python3.13":             "Interactive or standard-input python invocation. ",
		"node0'((('":             "Interactive or standard-input node invocation. ",
		"curl *":                 `Runs curl with a variable or wildcard ("*") that could make it write files; the gate does not check where they go.`,
		"sort $X; git status":    `Runs sort with a variable or wildcard ("$X") that could make it write files, in the same command as git; `,
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Opaque != (strings.Contains(cmd, "; git") || strings.HasPrefix(want, "Interactive")) || !strings.HasPrefix(d.Reason, want) {
			t.Errorf("%q: %s", cmd, d.Reason)
		}
	}
}

// TestDeletingProgramsAreReadAsRm: unlink like rm, shred and rimraf like rm -r.
func TestDeletingProgramsAreReadAsRm(t *testing.T) {
	for cmd, want := range map[string]Action{
		"unlink a": ActionAllow, "unlink ../a": ActionAsk, "/usr/bin/unlink a/../b": ActionAsk, "shred a": ActionAsk, "shred -u a": ActionAsk, "gshred a": ActionAsk, "rimraf d": ActionAsk, "./node_modules/.bin/rimraf d": ActionAsk, "/bin/shred \"$X\"": ActionAsk, "shred /tmp/a": ActionAsk,
	} {
		d := judgeIn(t, cmd, "", nil, nil)
		if d.Action != want || want == ActionAsk && !strings.Contains(d.Reason, "rule #") {
			t.Errorf("%q: %s %q", cmd, d.Action, d.Reason)
		}
	}
	if d := engineAsks(t, NewRuleEngine(), "shred a", false, model.BashApprovalRule{Action: "allow", Pattern: "shred a"}); d.Action != ActionAllow {
		t.Error("a rule for shred itself must count")
	}
}

// TestInterpretersWithAVersion: only as INTERPRETER FILE, like the plain names.
func TestInterpretersWithAVersion(t *testing.T) {
	for _, prog := range []string{"perl5.40.1", "perl5.40-x86_64-linux-gnu", "perl-5.40", "python3.13", "python3.14t", "pypy3.10", "node22", "nodejs20", "js", "js115", "ruby3.3", "php8.4", "lua5.4", "luajit-2.1.1795877850"} {
		for _, args := range []string{"", " -e x", " -c x", " -", " \"$X\""} {
			if d := judgeIn(t, prog+args, "", nil, nil); d.Action != ActionAsk {
				t.Errorf("runs %q", prog+args)
			}
		}
		if d := judgeIn(t, prog+" ./x", "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", prog+" ./x", d.Reason)
		}
	}
	for _, cmd := range []string{"node22 inspect x", "gawk-5.4.1 'BEGIN{}'", "mawk1.3 x", "gawk5 --version", "ld.so /bin/ls", "/lib64/ld-linux-x86-64.so.2 /bin/ls", "/lib/ld-linux-aarch64.so.1 ls", "/lib/ld-musl-x86_64.so.1 ls", "ld64.so.2 ls", "ld-2.31.so ls", "x86_64-linux-gnu-env ls"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs %q", cmd)
		}
	}
	for _, cmd := range []string{"js-yaml a", "sha1sum a", "type2 a", "gcc-14 a.c", "gcc-nm a", "aarch64-linux-gnu-nm a", "ld.bfd a", "pyproject a", "md5sum a", "base64 a"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}

// TestOutputFormsAgainstTheRealPrograms runs sort, uniq, shuf, iconv and xxd with
// random words: whenever a file appears or changes, the command must ask, alone
// and next to git. Usual forms that only print must run.
func TestOutputFormsAgainstTheRealPrograms(t *testing.T) {
	for _, cmd := range []string{
		"sort", "sort a", "sort -k2,2n -t , a b", "sort -t: -k3 a", "sort -rnu", "sort --reverse --key=2 a", "sort -c a", "sort --check=quiet a", "sort -S 1M --parallel=2 a", "gsort -h", "sort --sort version a",
		"uniq", "uniq -c", "uniq a", "uniq -f 1 a", "uniq -cf1 a", "uniq --skip-fields 1 a", "uniq --group=both a", "uniq -", "uniq -w 3 -", "shuf a", "shuf -n 1 a", "shuf -i 1-9 -n1", "shuf -e a b c", "iconv -f latin1 -t utf-8 a", "iconv -l", "iconv -c -t ascii//TRANSLIT a b", "xxd a", "xxd -c 8 a", "xxd -r -p a", "xxd -n x -g1 a", "xxd -ps a", "xxd -",
	} {
		for _, c := range []string{cmd, "git log | " + cmd, "for i in 1 2; do git status | " + cmd + "; done"} {
			if d := judgeIn(t, c, "", nil, nil); d.Action != ActionAllow {
				t.Errorf("asks %q: %s", c, d.Reason)
			}
		}
	}
	for _, cmd := range []string{
		"sort -T d a", "sort --compress-program=x a", "sort --files0-from=a", "sort --random-source=a", "sort -no f a", "sort -t -o f", "sort a -- -o f", "sort --o=f a", "uniq -- a b", "uniq -- -c a", "uniq - f", "uniq +1 a", "uniq -1 a", "uniq --skip-f 1 a", "uniq a -c b", "uniq ''  f", "shuf --output f a", "iconv a -of", "iconv --out f a", "iconv -cof a", "xxd a b", "xxd -ps a f", "xxd -cols 8 a", "xxd -c8 -- a f", "xxd - f", "xxd $X", "xxd -frob a",
		"sort *", "uniq $X", "shuf {a,-of}", "iconv \"$X\" a", "sort $(ls)",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs %q", cmd)
		}
	}

	words := map[string]string{
		"sort":  "-o -of -ro -nof -k -k1 -t -t, --output --output=f --out --outp=f --key --key=1 -- - a b f -u -c --check --check=quiet -S 1 1M --sort numeric --parallel 2 +1 -1 -rk -uk1o --rev --stable -m -s -T d --files0-from=a",
		"uniq":  "-f -f1 -s 1 2 -w -c -d -cf --skip-fields --skip-fields=1 --skip-f --group --group=both --all-repeated -- - a b f -1 +1 -D -z -u -cw1 --count",
		"shuf":  "-o -of -eo -zof -e -n -n1 1 --output --output=f --out=f -- - a b f -i 1-3 -i1-3 --echo --head-count --head-count=1 --input-range=1-3 -z -zn2",
		"iconv": "-o -of -co -cof -f -t utf-8 -futf-8 -tlatin1 -c -s -l --output --output=f --out f --outp=f --from-code --from-code=utf-8 --to-code=utf-8 -- - a b --verbose --silent",
		"xxd":   "-a -b -C -c -c8 -cols -d -e -E -g -g1 -h -i -l -l2 -len -n -name -o -off -p -ps -plain -postscript -r -s -s1 -seek -t -u -v -R -Rnever -rp -autoskip -bits -include -revert 1 2 never -- - a b f +1 -1",
	}
	secs, _ := strconv.Atoi(os.Getenv("RATCHET_OUTPUT_SECONDS"))
	if secs == 0 {
		secs = 3
	}
	dir := t.TempDir()
	content := map[string]string{"a": "b 1\na 2\na 2\n", "b": "c\n", "f": "old\n"}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	ran, wrote, allowed := 0, 0, 0
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end); {
		for prog, list := range words {
			path, err := exec.LookPath(prog)
			if err != nil {
				continue
			}
			for name, text := range content {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			pick, args := strings.Fields(list), []string{}
			for n := r.Intn(6); n >= 0; n-- {
				args = append(args, pick[r.Intn(len(pick))])
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, path, args...)
			cmd.Dir, cmd.Env = dir, []string{"LC_ALL=C"}
			_ = cmd.Run()
			cancel()
			ran++
			changed := false
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				got, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if want, known := content[e.Name()]; !known || want != string(got) {
					changed = true
				}
				if _, known := content[e.Name()]; !known {
					if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			line := prog + " " + strings.Join(args, " ")
			asks := judgeIn(t, line, "", nil, nil).Action == ActionAsk && judgeIn(t, "git log | "+line, "", nil, nil).Action == ActionAsk
			if changed {
				wrote++
				if !asks {
					t.Errorf("wrote a file unasked: %q", line)
				}
			}
			if !asks {
				allowed++
			}
		}
	}
	t.Logf("%d run, %d wrote a file, %d allowed", ran, wrote, allowed)
	if ran > 0 && (wrote == 0 || allowed == 0) {
		t.Error("the test does not reach both cases")
	}
}

// TestCurlFormsAgainstTheRealProgram runs what the gate allows, with variables
// that hold options, on file:// addresses: none may write a file.
func TestCurlFormsAgainstTheRealProgram(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("needs curl")
	}
	secs, _ := strconv.Atoi(os.Getenv("RATCHET_OUTPUT_SECONDS"))
	if secs == 0 {
		secs = 3
	}
	help, err := testCommand(t, "curl", "--help", "all").Output()
	if err != nil {
		t.Fatal(err)
	}
	options := []string{"-s", "-S", "-L", "-f", "-I", "-i", "-v", "-X", "-H", "-d", "-sS", "-sH", "-sd", "-XGET", "-Hx", "-o", "-o-", "-O", "-so", "--", "-", "--output=/dev/null", "-w", "-sw", "--write-out", "-w%{http_code}", "-w%output{W}x", "-w@F", "-sSo", "-so/dev/null", "-LoW"}
	for _, f := range strings.Fields(string(help)) {
		if f = strings.TrimSuffix(f, ","); strings.HasPrefix(f, "-") && f != "--help" && f != "--manual" && f != "-M" && f != "-h" {
			options = append(options, f, f)
		}
	}
	options = append(options, "--silent", "--header", "--data", "--request", "--output", "--head", "--include", "--location")
	vars := []string{"-oW", "-O", "x -oW", "--output=W", "-o", "W", "-DW", "", "-cW", "file://$PWD/a", "x -o W", "--remote-name", "-KK", "%output{W}x", "@F"}
	words := []string{"'%{http_code}'", "'%{stderr}%{url}'", "'%output{W}x'", "'%{stderr}%output{>>W}x'", "'%%output{W}'", "@F", "\"%{http_code}$X\"", "-oW", "-KK", "-O", "-- \"$X\"", "-- $X $Y", "-- {$X,$Y}", "-- \"$@\"", "--next", "\"$X\"", "\"$Y\"", "$X", "$Y", "\"x$X\"", "x\"$Y\"", "x$X", "a?", "f*", "*", "?", "\"$X$Y\"", "{a,b}", "\"@$X\"", "/dev/null", "-", "W", "a", "x:y", "\"$X\"W", "\"-$X\"", "-o\"$X\"", "-H\"$X\"", "--header=\"$X\"", "\"$@\"", "\"$(echo \"$X\")\"", "\"x$(echo -oW)\"",
		"file://$PWD/a", "\"file://$PWD/a\"", "file://\"$PWD\"/a", "file://\"$PWD/a$X\"", "file://\"$PWD\"/?", "file://\"$PWD\"/a?", "\"file://$PWD/$Y\"", "\"file://$PWD/a\"", "file://\"$PWD\"/a"}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	dir := t.TempDir()
	made, ran, dynamic, control, controlWrote := 0, 0, 0, 0, 0
	// On a busy machine a few seconds may not reach a control that writes.
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end) || controlWrote == 0 && time.Now().Before(end.Add(30*time.Second)); {
		cmd := "curl"
		for n := 1 + r.Intn(6); n > 0; n-- {
			switch r.Intn(5) {
			case 0:
				cmd += " " + options[r.Intn(len(options))]
			case 1:
				cmd += " " + options[r.Intn(32)] + " " + words[r.Intn(len(words))]
			default:
				cmd += " " + words[r.Intn(len(words))]
			}
		}
		x, y := vars[r.Intn(len(vars))], vars[r.Intn(len(vars))]
		made++
		allowed := judgeIn(t, cmd, "", nil, nil).Action == ActionAllow
		if !allowed && (r.Intn(40) != 0 || strings.Contains(cmd, "-T") || strings.Contains(cmd, "--upload-file")) {
			continue
		}
		for name, text := range map[string]string{"a": "text\n", "f1": "text\n", "K": "output = W\n", "F": "%output{W}x"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c := exec.CommandContext(ctx, "bash", "-c", "set -- \"$X\" \"$Y\"; "+cmd)
		c.Dir = dir
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "X=" + strings.ReplaceAll(x, "$PWD", dir), "Y=" + strings.ReplaceAll(y, "$PWD", dir), "http_proxy=http://127.0.0.1:1", "https_proxy=http://127.0.0.1:1", "ALL_PROXY=http://127.0.0.1:1"}
		_ = c.Run()
		cancel()
		wrote := ""
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if n := e.Name(); n != "a" && n != "f1" && n != "K" && n != "F" {
				wrote += " " + n
				if err := os.RemoveAll(filepath.Join(dir, n)); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, n := range []string{"a", "f1"} {
			if got, _ := os.ReadFile(filepath.Join(dir, n)); string(got) != "text\n" {
				wrote += " " + n
			}
		}
		if !allowed {
			control++
			if wrote != "" {
				controlWrote++
			}
			continue
		}
		ran++
		if strings.Contains(cmd, "$") || strings.Contains(cmd, "?") {
			dynamic++
		}
		if wrote != "" {
			t.Errorf("X=%q Y=%q: %q wrote%s unasked", x, y, cmd, wrote)
		}
	}
	t.Logf("%d made, %d allowed and run, %d of them with a variable or wildcard; of %d that ask %d wrote", made, ran, dynamic, control, controlWrote)
	if dynamic == 0 || controlWrote == 0 {
		t.Error("the test does not reach both cases")
	}
}

// TestPartsOfGitWithoutATable: the advice must be one that helps.
func TestPartsOfGitWithoutATable(t *testing.T) {
	for cmd, want := range map[string]string{
		"git-status": "write it as `git status`", "/usr/lib/git-core/git-receive-pack x": "has no list of known options", "scalar list": "has no list of known options. ",
		"git-lfs pull": "has no list of known options. ", "git-crypt unlock": "has no list of known options. ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, want) {
			t.Errorf("%s %q: %q, want %q", d.Action, cmd, d.Reason, want)
		}
	}
}

// TestCallFolderIsTheSandboxes: the folder of the call is used as it is given.
func TestCallFolderIsTheSandboxes(t *testing.T) {
	for _, c := range []struct {
		cwd, cmd string
		want     Action
	}{
		{"/", "echo x > workspace/home/go/bin/git", ActionAsk},
		{"/", "echo x > home/go/bin/git", ActionAllow},
		{"/tmp", "echo x > ../workspace/home/go/bin/git", ActionAsk},
		{"//workspace/home/go", "echo x > bin/git", ActionAsk},
		{"/workspace/./o//../home/go/", "echo x > bin/git", ActionAsk},
		{"/etc", "echo x > gitconfig", ActionAsk},
		{"/usr/local", "echo x > bin/git", ActionAsk},
		{"", "echo x > home/go/bin/git", ActionAsk},
		{"sub", "echo x > y && git status", ActionAsk}, // not a folder the sandbox can start in
		{"sub", "echo x > y", ActionAllow},
		{"/tmp", "echo x > y && git status", ActionAllow},
	} {
		if d := judgeIn(t, c.cmd, c.cwd, nil, nil); d.Action != c.want {
			t.Errorf("cwd=%q %q: %s (%s)", c.cwd, c.cmd, d.Action, d.Reason)
		}
	}
}

// TestOwnersPathAndHomeCount: the Env of the Pod and of the bot decide what ~ is
// and where programs are looked for.
func TestOwnersPathAndHomeCount(t *testing.T) {
	for _, c := range []struct {
		pod, bot, file string
		want           Action
	}{
		{"PATH=/workspace/bin", "", "/workspace/bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "bin/git", ActionAsk},
		{"PATH=/workspace/bin", "", "~/go/bin/git", ActionAllow},
		{"", "PATH=/workspace/bin", "bin/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "a/git", ActionAsk},
		{"PATH=/workspace/a", "PATH=/workspace/b", "b/git", ActionAsk},
		{"PATH=/workspace/bin/../t/:/usr/bin", "", "t/git", ActionAsk},
		{"PATH=~/tools:/usr/bin", "", "~/tools/git", ActionAsk},
		{"PATH=$HOME/tools:/usr/bin", "", "~/tools/git", ActionAllow}, // literal, as in the container
		{"PATH=node_modules/.bin:/usr/bin", "", "node_modules/.bin/git", ActionAsk},
		{"PATH=.:/usr/bin", "", "git", ActionAsk},
		{"PATH=/usr/bin:", "", "git", ActionAsk},
		{"HOME=/workspace/me", "", "~/.bashrc", ActionAsk},
		{"HOME=/workspace/me", "", "me/.local/share/mise/x", ActionAsk},
		{"HOME=/workspace/me", "", "~/go/bin/git", ActionAllow}, // PATH still has the default folders
		{"HOME=/workspace/me", "", "/workspace/home/go/bin/git", ActionAsk},
		{"MISE_DATA_DIR=/workspace/m", "", "m/installs/node/bin/node", ActionAsk},
		{"", "", "bin/git", ActionAllow},
	} {
		env := func(s string) map[string]string {
			if k, v, ok := strings.Cut(s, "="); ok {
				return map[string]string{k: v}
			}
			return nil
		}
		if d := judgeIn(t, "echo x > "+c.file, "", env(c.pod), env(c.bot)); d.Action != c.want {
			t.Errorf("pod %q bot %q %q: %s (%s)", c.pod, c.bot, c.file, d.Action, d.Reason)
		}
	}
	for _, cmd := range []string{"cd $GOPATH/..; echo x > .git/config", "cd $GOPATH/bin; echo x > git"} {
		if d := judgeIn(t, cmd, "", map[string]string{"GOPATH": "/workspace/home/go"}, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}

// TestLoopsCarryTheFolderOver: the next pass starts where the last one ended,
// through chains of any length.
func TestLoopsCarryTheFolderOver(t *testing.T) {
	for _, c := range []struct{ cmd, cwd string }{
		{"for i in 1 2; do cd bin; echo x > git; cd ~/go; done", ""},
		{"for i in 1 2; do echo x > bin/git; cd ~/go; done", ""},
		{"for i in 1 2; do cd bin; cd go; echo x > git; cd ~; done", ""},
		{"for i in 1 2; do for j in 1 2; do cd bin; echo x > git; done; cd ~/go; done", ""},
		{"for i in 1 2 3 4 5 6 7; do echo x > git; cd shims || cd mise || cd share || cd .local || cd home || cd workspace; done", "/"},
		{"for d in a b; do cd src; echo x > b; cd ..; done", ""}, // not everyday enough for code that sees that this is harmless
		{"for i in 1 2; do echo x > config; cd ~/.s?h; done; git status", ""},
	} {
		if d := judgeIn(t, c.cmd, c.cwd, nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q in %q", c.cmd, c.cwd)
		}
	}
	for _, cmd := range []string{"for d in a b; do echo x > b; cd /workspace/$d; done", "for d in a b; do cd src; echo x > /tmp/b; cd ..; done", "for d in a b; do cd /workspace/$d; echo x > y; cd ..; done"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
}

// cpuTime is what this process has used: unlike the clock, it does not go on while other
// programs have the CPU.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// TestManyFoldersAreReadFast: folders, passes and redirections multiply.
func TestManyFoldersAreReadFast(t *testing.T) {
	limit := 2 * time.Second
	if raceDetector {
		limit *= 5 // which makes this code about that much slower
	}
	cds := ""
	for i := range 64 {
		cds += fmt.Sprintf("cd /w%d; ", i)
	}
	for _, cmd := range []string{
		cds + strings.Repeat("echo x > a/b; ", 900) + "git status",
		"for i in 1; do " + strings.Repeat("cd a; ", 300) + strings.Repeat("echo x > /a/b; ", 300) + " done; git status",
		"for i in 1; do " + cds + strings.Repeat("cd a/b/c/../..; ", 400) + "echo x > config; done; git status",
	} {
		at := cpuTime(t)
		if d, took := judgeIn(t, cmd, "", nil, nil), cpuTime(t)-at; took > limit {
			t.Errorf("%s after %s of CPU time: %.80q", d.Action, took, cmd)
		} else {
			t.Logf("%s after %s of CPU time: %s", d.Action, took, d.Reason)
		}
	}
}

// TestRound12Checkers has the commands with which the three checkers of round 12
// got a program or hook past the reading of writer arguments, which is gone.
func TestRound12Checkers(t *testing.T) {
	for _, cmd := range []string{
		"unzip a.zip -d home/go/bin git -l; git status", "unzip a.zip git -d home/go/bin -t; git status", "unzip a.zip git -d home/go/bin -v; git status", "unzip a.zip -d home/go/bin git -p; git status",
		"unzip a.zip -d home/go/bin -x -p; git status", "unzip a.zip -d home/go/bin -x '*.md' -l; git status", "unzip -o h.zip -d .git/hooks -x -p; git commit -qm x",
		`cp "$NONE"-thome/go/bin git; git status`, `cp "$NONE-thome/go/bin" git; git status`, `cp "$(true)"-thome/go/bin git; git status`, `install "$NONE"-thome/go/bin git; git status`,
		`mv "$NONE"-thome/go/bin git; git status`, `ln "$NONE"-thome/go/bin git; git status`, `cp "$NONE"-t.git/hooks pre-commit; git commit -qm x`,
		`E=$NONE-thome/go/bin; cp "$E" git; git status`, `E="$NONE"-thome/go/bin; install "$E" git; git status`, `D=$(echo -thome/go/bin); cp "$D" git; git status`,
		`cp "$NONE"--target-directory=home/go/bin git; git status`, `unzip -q "$NONE"-dhome/go/bin a.zip; git status`, `unzip -q a.zip "$NONE"-dhome/go/bin; git status`,
		`D=-thome/go/bin; cp "$D" git; git status`, `for f in "$NONE"-thome/go/bin; do cp "$f" git; done; git status`, `true -t/workspace/home/go/bin; cp "$_" evil; git status`,
		"cp git -S {x,home/go/bin/git}; git status", "cp git{,x} -t home/go/{bin,x}; git status", "tar xf a.tar -C home -C go/bin; git status", "tar xf a.tar go -C /tmp; git status",
		"patch --dry-run -d ~/go/bin -o git a p && chmod +x ~/go/bin/git && git status", "patch --dry-run -d ~/.ssh -o config a p && ssh h", "patch --dry-run -d .git/hooks -o pre-commit a p && git commit -m x",
		"patch --dry-run --output git --directory ~/go/bin a p && git status", "patch --dry-run -d ~/go -o bin/git a p && git status", `cp e/pre-com"$NONE"mit hooks; git status`, "tar cf h:f x; git status",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}

func engineAsks(t *testing.T, e *RuleEngine, cmd string, human bool, rules ...model.BashApprovalRule) Decision {
	t.Helper()
	d, err := e.Evaluate(context.Background(), EvalRequest{Command: cmd, Tool: "bash", HumanStarted: human, Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestOnlyAnExactRuleCoversAWriter: an allow rule without wildcards, for a call
// that is this one command.
func TestOnlyAnExactRuleCoversAWriter(t *testing.T) {
	allow := func(p string) model.BashApprovalRule { return model.BashApprovalRule{Action: "allow", Pattern: p} }
	ask := func(p string) model.BashApprovalRule { return model.BashApprovalRule{Action: "ask", Pattern: p} }
	type rules = []model.BashApprovalRule
	for _, c := range []struct {
		cmd      string
		rules    rules
		want     Action
		canAllow bool
	}{
		{"cp a b", nil, ActionAsk, true},
		{"cp a b", rules{allow("cp *")}, ActionAsk, true},
		{"cp a b", rules{allow("*")}, ActionAsk, true},
		{"cp a b", rules{allow("cp a ?")}, ActionAsk, true},
		{"cp a b", rules{allow("cp a [b]")}, ActionAsk, true},
		{"cp a b", rules{allow("cp a c")}, ActionAsk, true},
		{"cp a b", rules{allow("cp a b")}, ActionAllow, false},
		{"cp a b", rules{allow("cp *"), allow("cp a b")}, ActionAllow, false},
		{"cp a b", rules{ask("cp *"), allow("cp a b")}, ActionAsk, true},
		{"cp a b", rules{allow("cp a b"), ask("cp *")}, ActionAllow, false},
		{"cp 'a*' b", rules{allow("cp 'a*' b")}, ActionAllow, false},
		{"/bin/cp a b", rules{allow("cp a b")}, ActionAsk, true},
		{"cp a b 2>/dev/null", rules{allow("cp a b")}, ActionAsk, true},
		{"cp a b 2>/dev/null", rules{allow("cp a b 2>/dev/null")}, ActionAllow, false},
		{"cp \"$F\" b", rules{allow("cp *")}, ActionAsk, false},
		{"cd x; cp a b", rules{allow("cp a b"), allow("cd x")}, ActionAsk, false},
		{"cp a b; cp a b", rules{allow("cp a b")}, ActionAsk, false},
		{"make && cp a b", rules{allow("*"), allow("cp a b"), allow("make")}, ActionAsk, false},
		{"> f; cp a b", rules{allow("cp a b")}, ActionAsk, false},
		{"X=1; cp a b", rules{allow("cp a b")}, ActionAsk, false},
		{"cp a b; git status", rules{allow("cp a b"), allow("git status")}, ActionAsk, false},
		{"uv run cp a b", rules{allow("uv run cp a b")}, ActionAsk, false}, // nobody reads what is behind a starter
		{"kubectl cp p:/a b", rules{allow("kubectl cp p:/a b")}, ActionAllow, false},
		{"curl -o f https://h/x", rules{allow("curl *")}, ActionAsk, true},
		{"curl -o f https://h/x", rules{allow("curl -o f https://h/x")}, ActionAllow, false},
		{"curl -s https://h/x", rules{allow("curl *")}, ActionAllow, false},
		{"git status", rules{allow("git *")}, ActionAllow, false},
		{"make", rules{allow("*")}, ActionAllow, false},
	} {
		for _, human := range []bool{true, false} {
			d := engineAsks(t, NewRuleEngine(), c.cmd, human, c.rules...)
			if d.Action != c.want || d.CanAlwaysAllow != c.canAllow {
				t.Errorf("human=%v %q: %s, can always allow: %v (%s)", human, c.cmd, d.Action, d.CanAlwaysAllow, d.Reason)
			}
			if !d.CanAlwaysAllow {
				continue
			}
			// What the card offers has to work, and nothing broader is offered.
			pol, err := InsertAllowRule(model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: c.rules}, d.SuggestedAllowPattern, d.MatchedRuleIndex, "")
			if err != nil {
				t.Fatal(err)
			}
			if after := engineAsks(t, NewRuleEngine(), c.cmd, human, pol.Rules...); after.Action != ActionAllow || !d.AllowPatternExactOnly {
				t.Errorf("%q: the offered rule %q does not help (%s), exact only: %v", c.cmd, d.SuggestedAllowPattern, after.Reason, d.AllowPatternExactOnly)
			}
		}
	}
}

// TestAdviceToPutItBehindDashesHelps: where a reason says so, the command runs
// when it is done.
func TestAdviceToPutItBehindDashesHelps(t *testing.T) {
	const advice = "put it after --"
	said := 0
	for prog, spec := range transportOptionAllowLists {
		for _, w := range []string{`"$X"`, "$X", "*", `"$@"`} {
			d := judgeIn(t, "touch a; "+prog+" "+w, "", nil, nil)
			if !strings.Contains(d.Reason, advice) {
				continue
			}
			said++
			if d := judgeIn(t, prog+" -- "+w, "", nil, nil); d.Action != ActionAllow {
				t.Errorf("%s %s: %s (spec %v)", prog, w, d.Reason, spec.dashDashSafe)
			}
		}
	}
	for sub, spec := range gitSubcommandAllowLists {
		if spec.bare == nil {
			continue
		}
		for _, w := range []string{`"$X"`, "$X", "*", `"$@"`} {
			cmd := "git " + sub + " "
			if d := judgeIn(t, "touch a; "+cmd+w, "", nil, nil); !strings.Contains(d.Reason, advice) {
				continue
			}
			said++
			if d := judgeIn(t, cmd+"-- "+w, "", nil, nil); d.Opaque || d.Action != ActionAllow && d.MatchedRuleIndex < 0 {
				t.Errorf("%s%s: %s", cmd, w, d.Reason)
			}
		}
	}
	if said < 10 {
		t.Errorf("only %d reasons give the advice", said)
	}
}
