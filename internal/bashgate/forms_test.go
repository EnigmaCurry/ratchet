package bashgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// startingForms ask unless a rule for exactly this command covers them.
var startingForms = []string{
	"fd -x touch m", "fd -Hx touch m", "fd . --exec touch m", "fd --exec-b touch m", "fd -X touch m", "fdfind --exec=touch m", "fd -e go -x gofmt",
	"rg --pre ./x a", "rg --pre=./x a", "rg --pre-glob '*.pdf' a", "rg --hostname-bin ./x a", "rg a . --pre cat",
	"docker run a", "docker container run a", "docker --context x run a", "docker create -v /:/h a", "docker container create a", "docker service create a", "docker stack deploy -c f s", "docker exec c sh", "docker cp a c:/b", "docker build .", "docker buildx build .", "docker compose up", "podman run a", "podman --log-level x exec c sh",
	"gh extension install o/r", "gh ext exec x", "gh alias set a '!x'", "gh -R o/r alias set a b",
	"cargo --config build.rustc=x build", "cargo build --config=a.toml", "cargo +nightly --config a build", "cargo test --config a", "cargo test --config a -- b",
	"ip netns exec n sh", "ip -b f", "ip -batch f", "ip link set lo down", "ip -all netns exec sh", "ip addr add 1.1.1.1 dev lo", "ip -force -4 r add x",

	"sqlite3 a.db '.shell x'", "sqlite3 a.db .system\\ x", "sqlite3 a.db '.output f'", "sqlite3 a.db '.once |x'", "sqlite3 a.db .excel", "sqlite3 a.db '.import |x t'", "sqlite3 a.db '.open b'", "sqlite3 a.db '.backup b'",
	"sqlite3 a.db '.save b'", "sqlite3 a.db '.sh x'", "sqlite3 -cmd '.shell x' a.db 'select 1'", "sqlite3 -init f a.db 'select 1'",
	"sqlite3 a.db \"attach 'b' as b\"", "sqlite3 a.db \"vacuum into 'b'\"", "sqlite3 a.db \"select writefile('b',1)\"", "sqlite3 a.db \"select load_extension('b')\"",
	"sqlite3 a.db .tables", "sqlite3 a.db ' .dump'", "sqlite3 .s.db .tables", "sqlite3 a.db ./x", "sqlite3 a.db \"select 1\n  .shell x\"", "sqlite3 a.db 'select \"\\174\"'", "sqlite3 -cmd .tables a.db 'select 1'", "sqlite3 -separator '\\t' a.db 'select 1'",
	"sqlite3 a.db \"create virtual table t using zipfile('m')\"", "sqlite3 a.db \"select readfile('m')\"", "sqlite3 a.db \"select fts3_tokenizer('x')\"",
	"fd --e touch m", "rg --pr=./x a", "rg --h ./x a", "cargo --c a=b build", "docker save -o f a", "docker image save a", "docker bake", "docker plugin install a", "docker container runlabel install a", "podman container runlabel install a", "gh config set pager ./x",
	"podman ps --runtime ./x", "podman info --conmon=./x", "podman ps --out f", "podman ps -aH", "docker ps -H h", "docker ps -aHx", "podman ps --url u", "docker inspect -- c", "podman images --root d", "podman container ls --config d", "podman-remote run a", "podman-remote ps --out f",
	"docker start -ai c", "docker attach c", "docker plugin enable a", "docker context export x f", "docker load", "docker sbom a", "docker frob", "docker --frob ps", "docker --config d ps", "docker container start c", "docker '' ps", "docker context create x", "podman push a", "podman machine ssh ls", "podman generate systemd -f c", "podman --runtime ./x ps", "podman play kube f",
	"sqlite3 s.sql", "sqlite3 s.TXT 'select 1'", "sqlite3 './a b.sql'", "sqlite3 a.db s.sql", "sqlite3 a.db ./s.txt", "sqlite3 a.db x.y", "sqlite3 a.db -", "sqlite3 - 'select 1'", "sqlite3 -- a.db 'select 1'", "sqlite3 a.db 'select 1' 'select 2'", "sqlite3 a.db 'select 1' -init f",
	"sqlite3 -cmd 'select 1' a.db 'select 2'", "sqlite3 -separator , a.db 'select 1'", "sqlite3 -vfs unix a.db", "sqlite3 -nullvalue x a.db", "sqlite3 -newline x a.db", "sqlite3 --init f a.db", "sqlite3 -csv=1 a.db", "sqlite3 -interactive a.db", "sqlite3 -A a.db",
	"npm test -- --watch=false", "npm run lint -- --fix", "pnpm test -- -x", "yarn build -- --out=x",
}

// unreadForms ask in any case: they start what stands behind them, or part of them
// is not in the command.
var unreadForms = []string{
	"mise edit", "mise -C d watch t", "mise tool-stub f", "podman unshare a", "ip $X", "ip addr $X", "docker $X a", "docker logs $C", "podman ps {--runtime,./x}", "docker rm $(docker ps -aq)", "gh $X", "cargo --config=$X build",
	"sqlite3 a.db $'select 1;\\n.shell x'", "sqlite3 a.db \"$SQL\"", "sqlite3 \"$DB\" 'select 1'", "sqlite3 a.db *", "echo .shell x | sqlite3 a.db", "sqlite3 a.db < f", "sqlite3 < f", "sqlite3 -json a.db < f", "sqlite3 {-init,f} a.db", "npm test -- $X", "npm frob", "npm --frob test", "npm run env -- --x",
}

// readingForms run without a rule.
var readingForms = []string{
	"fd", "fd -e go x", "fd -tf -d 2 . src", "fd -e x", "fd --extension go", "fd --exclude x", "rg a", "rg -n --pretty a .", "rg -x a", "rg \"$P\" .",
	"tree -L 2", "tree -a src", "less a", "less -R a", "file a", "file -b --mime-type a", "file --mime a", "ss -tlnp", "ss -H -t", "journalctl -u x -n 5", "eslint src", "yq .a cfg", "yq -r .a cfg", "yq -oj -P . cfg", "yq -o ini . cfg", "xxd a", "xxd -c 8 -l 16 a", "xxd -r -p a", "eslint --fix-dry-run src",
	"openssl version", "openssl x509 -in a -noout -text", "openssl s_client -connect h:1", "openssl dgst -sha256 a", "openssl sha256 a", "openssl enc -base64 -in a", "openssl list -providers", "openssl verify -CAfile a b", "openssl -version", "less +G a", "less +20 a", "less ++F a", "less -NRSXFi a", "less -j5 -x4 -z-4 a", "less --no-init --chop-long-lines -- a", "less -", "less -LV", "zless a", "pager -R a",
	"docker ps -a", "docker logs c", "docker images", "docker inspect a", "podman ps", "podman logs --tail 5 c", "docker container ls", "docker", "docker container", "docker --version", "docker --log-level=x ps", "docker --log-level x -D images", "docker pull a", "docker stop c", "docker restart c", "docker rmi a", "docker network create n", "docker volume ls", "docker logs \"$C\"", "docker ps -aq --no-trunc --filter name=x", "docker logs -fn50 c", "docker ps --format {{.Names}}", "docker inspect --format={{.Id}} c", "kubectl get po -o={.items}", "docker inspect -f {{.State.Status}} c", "docker logs -f --tail=5 c", "docker rm -fv c", "podman images -n --format json", "docker stats --no-stream", "podman pod ps", "podman image exists a",
	"gh pr list", "gh repo view o/r", "gh release list", "gh run view 1 --log", "gh pr view 1 --repo o/r", "mise ls", "mise current",
	"cargo build", "cargo test -- --config", "ip a", "ip addr", "ip addr show", "ip -br a", "ip -4 route", "ip route get 1.1.1.1", "ip link show lo", "ip -j addr show",
	"apt list --installed", "apt-cache policy x", "apt show x", "sqlite3 a.db 'select * from t'", "sqlite3 ./a.db 'select 1'", "sqlite3 ../b/a.db 'select a.b from a'", "sqlite3 .a.db 'select 1'", "sqlite3 .data.db", "sqlite3 --readonly --safe -json a.db 'select 1'", "sqlite3 my.db 'select x from t where f = 1.5'", "sqlite3 a.sqlite 'select t.name from t'", "sqlite3 a.db 'pragma user_version;'", "sqlite3 -header -csv a.db 'select 1'",
	"kubectl kustomize .", "kubectl cluster-info", "kubectl cluster-info dump", "kubectl get po -o yaml", "kubectl get po --profile=none",
}

func TestFormsThatStartOrWrite(t *testing.T) {
	for i, cmd := range append(append([]string{}, startingForms...), unreadForms...) {
		prog, _, _ := strings.Cut(cmd, " ")
		for _, human := range []bool{true, false} {
			for _, rules := range [][]model.BashApprovalRule{nil, {{Action: "allow", Pattern: "*"}}, {{Action: "allow", Pattern: prog + " *"}}, {{Action: "allow", Pattern: cmd + "*"}}} {
				if d := engineAsks(t, NewRuleEngine(), cmd, human, rules...); d.Action != ActionAsk {
					t.Errorf("%q runs with %v", cmd, rules)
				}
			}
			exact := cmd
			if p := ParseCommand(cmd); !p.Opaque && len(p.Commands) == 1 {
				exact = ProposeAllowPattern(p.Commands[0])
			}
			own := model.BashApprovalRule{Action: "allow", Pattern: exact}
			if d := engineAsks(t, NewRuleEngine(), cmd, human, own); (d.Action == ActionAllow) != (i < len(startingForms)) {
				t.Errorf("%q with its own rule %q: %s, %s", cmd, exact, d.Action, d.Reason)
			}
			if d := engineAsks(t, NewRuleEngine(), "cd d; "+cmd, human, own, model.BashApprovalRule{Action: "allow", Pattern: "cd *"}); d.Action != ActionAsk {
				t.Errorf("%q runs behind another command", cmd)
			}
		}
	}
	for _, cmd := range readingForms {
		if d := engineAsks(t, NewRuleEngine(), cmd, true); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
	for _, cmd := range []string{"kubectl get po --profile=cpu", "kubectl get po --profile cpu --profile-output=f", "kubectl -n x get po --profile-output f"} {
		if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: "kubectl get *"}); d.Action != ActionAsk {
			t.Errorf("%q runs with a wildcard rule", cmd)
		}
		if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: cmd}); d.Action != ActionAllow {
			t.Errorf("%q asks with its own rule: %s", cmd, d.Reason)
		}
	}
}

// TestWordsThatBecomeMany: braces and unquoted variables ask in every program of
// which only some forms are named, and in those that check their own words.
func TestWordsThatBecomeMany(t *testing.T) {
	var progs []string
	for prog := range optionFormTables {
		if prog == "openssl" {
			prog = "openssl rand"
		}
		progs = append(progs, prog)
	}
	progs = append(progs, "cargo build", "cargo test", "kubectl get po", "kubectl logs", "kubectl kustomize", "kubectl cluster-info dump")
	many := []string{"{--exec,touch}", "{-o,f}", "-{x,o}", "--{pre,out}=f", "\"\"{-o,f}", "\"$X\"{,f}", "{a,b}", "\\-{o,f}", "--{a..b}={.x}", "\\-*", "\\{$X,f}", "-\\\n{o,f}", "$X", "${X}", "${X:-a}", "$(ls)", "`ls`", "a$X", "--color=$X", "\"$@\"", "\"${X[@]}\"", "$*", "-- $X", "-e $X", "[-]-exec", "[-]o", "?", "?-exec", "-*", "-?", "--*c", "[a-z].go", "-- [-]x", "{-,a}*"}
	one := []string{"\"$X\"", "\"${X}\"", "\"$(ls)\"", "a\"$X\"", "src/\"$X\"/a", "src/{a,b}", "src/{a,b}/*.go", "-- \"$X\"", "'{-o,f}'", "'$X'", "*", "*.go", "src/*.go", "./[-]x", "./?", "a?", "a[-]", "'[-]x'", "\\?a", "\"-*\"", "\\{-o,f}", "\\{a,b}", "\\[a]*", "\\?*", "\\[a]{b,c}", "{{.Names}}", "{.items}", "{a}"}
	for _, prog := range progs {
		for _, w := range many {
			cmd := prog + " a " + w
			for _, rules := range [][]model.BashApprovalRule{nil, {{Action: "allow", Pattern: "*"}}, {{Action: "allow", Pattern: cmd}}} {
				if d := engineAsks(t, NewRuleEngine(), cmd, true, rules...); d.Action != ActionAsk {
					t.Errorf("%q runs with %v", cmd, rules)
				}
			}
		}
		for _, w := range one {
			if d := engineAsks(t, NewRuleEngine(), prog+" a "+w, true); d.Action != ActionAllow {
				t.Errorf("%q asks: %s", prog+" a "+w, d.Reason)
			}
		}
	}
	for _, prog := range []string{"curl", "tar -t", "sort", "uniq", "shuf", "iconv", "git log", "git diff", "find .", "npm test", "yarn test", "apt list", "sqlite3 a.db", "ip addr", "docker", "podman", "gh", "wget", "rsync", "sed p"} {
		for _, w := range []string{"{-o,f}", "$X"} {
			if d := engineAsks(t, NewRuleEngine(), prog+" "+w, true); d.Action != ActionAsk {
				t.Errorf("%q runs", prog+" "+w)
			}
		}
	}
}

// TestManyWordsAdvice: what the card proposes runs.
func TestManyWordsAdvice(t *testing.T) {
	for _, c := range []struct{ cmd, advice, then string }{
		{"rg $P src", "does. Write it in double quotes, then it stays one word.", `rg "$P" src`},
		{"rg x $(git ls-files)", "does. Write it in double quotes, then it stays one word.", `rg x "$(git ls-files)"`},
		{`rg "$@"`, "also in double quotes, and one of them an option that starts a program or writes a file; the gate does not check what that does. Write the words out.", "rg a b"},
		{`cargo test -- "$@"`, "does. Write the words out.", "cargo test -- a b"},
		{"rg foo {src,web}", "does. Write the words out, or put quotes around them if the braces are meant as they stand.", "rg foo src web"},
		{"kubectl get po -o={.items,.kind}", "or put quotes around them if the braces are meant as they stand.", "kubectl get po -o='{.items}'"},
		{"rg foo ?.go", "does. Write ./ in front of it for file names, or put quotes around it if it is meant as it stands.", "rg foo ./?.go"},
		{"rg -g*.go foo", "does. Put quotes around it if it is meant as it stands, or write ./ in front of it for file names.", "rg -g'*.go' foo"},
	} {
		if d := judgeIn(t, c.cmd, "", nil, nil); d.Action != ActionAsk || !strings.HasSuffix(d.Reason, c.advice) {
			t.Errorf("%q: %s, %s", c.cmd, d.Action, d.Reason)
		}
		if d := judgeIn(t, c.then, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("%q: %s", c.then, d.Reason)
		}
	}
}

// TestVariablesThatChangePrograms: setting one asks, in front of a command and
// with export.
func TestVariablesThatChangePrograms(t *testing.T) {
	for _, name := range strings.Fields("RIPGREP_CONFIG_PATH FD_OPTIONS LESS LESSOPEN LESSCLOSE LESSKEYIN SQLITE_HISTORY OPENSSL_CONF OPENSSL_ENGINES OPENSSL_MODULES CURL_HOME NPM_CONFIG_SCRIPT_SHELL npm_config_script_shell " +
		"YARN_RC_FILENAME YARN_IGNORE_PATH PNPM_HOME PNPM_CONFIG_X CARGO_HOME CARGO_BUILD_RUSTC_WRAPPER RUSTC_WRAPPER RUSTFLAGS GIT_DIR GIT_SSH_COMMAND FFREPORT ESLINT_USE_FLAT_CONFIG REGISTRY_AUTH_FILE STORAGE_OPTS BUILDKIT_HOST BUILDX_CONFIG") {
		for _, cmd := range []string{name + "=x rg a", "export " + name + "=x", name + "=x; rg a", "export " + name + "; rg a"} {
			if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: "*"}); d.Action != ActionAsk {
				t.Errorf("%q runs", cmd)
			}
		}
	}
}

// TestFormsAgainstTheRealPrograms runs the allowed forms of the programs that are
// installed, each in a new folder, and looks for a new or changed file.
func TestFormsAgainstTheRealPrograms(t *testing.T) {
	variants := []string{ // spellings a table could miss, asked about or harmless
		"fd . --exe touch m", "fd -0x touch m", "fd -Exx . -x touch m", "fd . -cnever -xtouch m", "fd -j1x touch m", "rg --pr ./evil a .", "rg -zn a . --pre ./evil", "rg --pre=./evil a",
		"file -bC -m magic", "file -C -mmagic", "file --compil -m magic", "file -m magic -C", "openssl rand -out m 8", "openssl rand --out m 8", "openssl rand -writerand m 8", "openssl genrsa -out=m 512",
		"openssl req -new -newkey rsa:2048 -nodes -subj /CN=a", "openssl dgst -out m a.txt", "openssl enc -base64 -in a.txt -out m",
		"sqlite3 a.db '.once m' 'select 1'", "sqlite3 a.db '.outp m' 'select 1'", "sqlite3 a.db '.sy touch m'", "sqlite3 a.db ' .shell touch m'", "sqlite3 a.db '.dump' '.log m'", "sqlite3 a.db '.sha touch m'",
		"sqlite3 a.db '.import a.txt t'", "sqlite3 a.db '.mode csv' 'select 1'", "sqlite3 -cmd '.once m' a.db 'select 1'", "sqlite3 a.db '.stats on' 'select 1'", "sqlite3 -batch -A a.db -c a.txt", "sqlite3 a.db '.print a' '.trace m' 'select 1'",
		"less -om a.txt", "less -Rom a.txt", "less -Om a.txt", "less --log-file=m a.txt", "less --log-fi=m a.txt", "less -R a.txt", "ss -Dm", "ss -tDm", "ss --di=m", "gprof -s a.txt",
	}
	ran := 0
	for _, cmd := range append(append([]string{}, readingForms...), variants...) {
		prog := strings.Fields(cmd)[0]
		if !hasField("fd rg file openssl sqlite3 less ss gprof tree", prog) || strings.Contains(cmd, "s_client") {
			continue
		}
		if _, err := exec.LookPath(prog); err != nil || engineAsks(t, NewRuleEngine(), cmd, true).Action != ActionAllow {
			continue
		}
		dir := t.TempDir()
		for name, body := range map[string]string{"a.txt": "a\n", "magic": "0 string a a\n", "evil": "#!/bin/sh\ntouch m\n", "src/b.go": "a\n"} {
			_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		c, done := isolatedCommand(t, dir, "", "bash", "-c", cmd+" </dev/null")
		c.Dir = dir
		_ = c.Run()
		done()
		ran++
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
			rel, _ := filepath.Rel(dir, p)
			if d != nil && !d.IsDir() && !hasField("a.txt magic evil src/b.go", rel) && !(prog == "sqlite3" && hasField(".db .sqlite", filepath.Ext(rel))) {
				t.Errorf("%q runs and writes %s", cmd, rel)
			}
			return nil
		})
	}
	t.Logf("%d forms run", ran)
}

// TestLessOptions: less takes a long option in capitals, shortened and from the middle
// of a word, so only whole words that are on the list run. Each of these started a
// program or wrote a file with less 710, or takes a value that is not a number.
func TestLessOptions(t *testing.T) {
	asks := []string{"--LESSKEY-SRC=k", "--Lesskey-src=k", "--LESSKEY-CONTENT=x", "'--tilde --LESSKEY-SRC=k'", "--CMD='!./x'", "--Cmd=x", "'-N--cmd=!./x'", "'-N --cmd=!./x'", "'--use-color --cmd=!./x'", "'--header=1$--cmd=!./x'",
		"--Log-file=m", "'--tilde --log-file=m'", "-N-", "-N- --LESSKEY-SRC=k", "-K-ok", "--no-ini", "--No-init", "--NO-INIT", "--no-init=1", "'--no-init '", "'-N '", "'-j5$-ok'", "-j5x", "-jx", "-x", "-j.5", "-f", "-pa", "-p a", "-Pa", "-t a", "-T a", "-Da", "-D a", "-b", "-\"$X\"", "'-\"a'", "-#5", "-~", "-?", "-5", "+", "+/a", "+20p", "+GG", "'+G!x'", "+-", "---", "---no-init", "--autosave=x", "--header=1", "--tilde"}
	for _, prog := range strings.Fields(lessPrograms) {
		for _, w := range asks {
			for _, cmd := range []string{prog + " " + w + " a", prog + " -N " + w + " a", prog + " a " + w, prog + " -- " + w} {
				if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: "*"}); d.Action != ActionAsk {
					t.Errorf("%q runs", cmd)
				}
				if own := (model.BashApprovalRule{Action: "allow", Pattern: cmd}); !strings.Contains(cmd, `"$`) && !strings.Contains(cmd, "-?") && engineAsks(t, NewRuleEngine(), cmd, true, own).Action != ActionAllow {
					t.Errorf("%q asks with its own rule", cmd)
				}
			}
		}
	}
	for _, name := range []string{"LESS", "LESSOPEN", "LESSCLOSE", "LESSKEYIN", "LESSKEY_CONTENT", "LESSEDIT", "LESSSECURE"} {
		for _, cmd := range []string{name + "=-N less a", name + "=--cmd=x less a", name + "='-N--cmd=!x' zless a", "export " + name + "=-R; less a"} {
			if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: "*"}); d.Action != ActionAsk {
				t.Errorf("%q runs", cmd)
			}
		}
	}
}

// TestShortenedOptions: many programs take the beginning of a long option for all of
// it, so in every table each beginning of a name asks, with one letter or more. A name
// that only counts as a whole is for openssl, which takes nothing shorter.
func TestShortenedOptions(t *testing.T) {
	n := 0
	for prog, f := range optionFormTables {
		for _, long := range strings.Fields(f.long + " " + f.exact) {
			name := strings.TrimPrefix(long, "--")
			first := 1
			if f.starts {
				first = len(name)
			}
			dashes := []string{"--"}
			if f.single {
				dashes = append(dashes, "-")
			}
			for end := first; end <= len(name); end++ {
				for _, d := range dashes {
					for _, cmd := range []string{prog + " " + d + name[:end] + " x", prog + " " + d + name[:end] + "=x", prog + " a " + d + name[:end] + "=x b"} {
						n++
						if d := engineAsks(t, NewRuleEngine(), cmd, true); d.Action != ActionAsk {
							t.Errorf("%q runs", cmd)
						}
					}
				}
			}
		}
	}
	for _, word := range []string{"--c", "--conf"} {
		if d := engineAsks(t, NewRuleEngine(), "cargo "+word+" a=b build", true); d.Action != ActionAsk {
			t.Errorf("cargo %s runs", word)
		}
	}
	// The other tables list what runs, so a shortened name is not on them. (kubectl
	// takes none.)
	for _, cmd := range []string{"sqlite3 -read a.db 'select 1'", "ip -det a", "apt list --inst", "docker ps --al", "podman ps --form x", "curl --sil https://h/x", "sort --rev a", "uniq --cou a", "npm test --sil", "git log --onel"} {
		if d := engineAsks(t, NewRuleEngine(), cmd, true); d.Action != ActionAsk {
			t.Errorf("%q runs", cmd)
		}
	}
	if n < 500 {
		t.Errorf("only %d forms", n)
	}
}

// TestTimerCardSaysToQuote: a rule can free the quoted form of what the card is about.
func TestTimerCardSaysToQuote(t *testing.T) {
	own := model.BashApprovalRule{Action: "allow", Pattern: "docker ps --format '{{.Names}}'"}
	if d := engineAsks(t, NewRuleEngine(), "docker ps --format {{.Names}}", false, own); d.Action != ActionAsk || !strings.Contains(d.Reason, "Put single quotes around a word that is meant as it stands; then an allow rule can cover the command.") {
		t.Errorf("%s: %s", d.Action, d.Reason)
	}
	if d := engineAsks(t, NewRuleEngine(), own.Pattern, false, own); d.Action != ActionAllow {
		t.Errorf("%s: %s", d.Action, d.Reason)
	}
}

// TestWildcardsWithABrace: a brace in a bracket class does not keep the word from
// being a wildcard, which can find a file with the name of an option.
func TestWildcardsWithABrace(t *testing.T) {
	for _, cmd := range []string{
		"fd a.txt [-{]-exec touch M5", "fd a.txt -[-}]exec touch M6", "openssl rand -[o{]ut O7 4", "rg [-{]-pre=p a", "less [-{]o a", "docker ps [-{]-runtime=x",
		"kubectl get po [-{]-profile=cpu", "cargo build [-}]-config=a", "fd ?x{} touch", "fd ['-'{]-exec touch m", "fd ''[-{]x touch m", "fd -{}* touch m", "rg a [!{a]-pre", "fd ?{a,b}", "fd {-x,a}*", "fd {[-],a}x",
	} {
		if d := engineAsks(t, NewRuleEngine(), cmd, true, model.BashApprovalRule{Action: "allow", Pattern: "*"}); d.Action != ActionAsk {
			t.Errorf("%q runs", cmd)
		}
	}
	for _, cmd := range []string{"docker inspect --format={{.Id}} c", "docker ps --format {{.Names}}", "kubectl get po -o={.items}", "rg a {a}*", "rg a src/[{a]b", "rg a './[-{]x'"} {
		if d := engineAsks(t, NewRuleEngine(), cmd, true); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
}
