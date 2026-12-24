package bashgate

import (
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// settingsWrites change the settings of later commands. Only an exact rule frees them.
var settingsWrites = []string{
	"pip config set global.index-url https://h/x", "pip3 config set a.b c", "pip3.13 config --user set a.b c", "pip config unset a.b", "pip config edit", "pip config --editor ./x list", "pip --isolated config set a.b c", "/usr/bin/pip config set a.b c",
	"go env -w GOFLAGS=-toolexec=./x", "go env -w=true A=b", "go env --w A=b", "go env -json -w A=b", "go env -u GOFLAGS", "go -C d env -w A=b",
	"mise set A=b", "mise unset A", "mise trust", "mise trust -a", "mise link node@x ./x", "mise global node@20", "mise local node@20", "mise generate git-pre-commit --write", "mise bootstrap",
	"mise settings set a b", "mise settings add a b", "mise settings a=b", "mise settings a b", "mise settings unset a", "mise config set a b", "mise cfg set a b", "mise alias set node a b", "mise plugins install a https://h/x", "mise p link a ./x", "mise tasks add x -- ./x", "mise --cd config config set a b",
	"composer config a b", "composer config vendor-dir list", "composer con a b", "composer global config a b", "composer g conf a b", "composer -n config a b", "composer config --unset a", "composer config -e",
	"poetry config a b", "poetry config a b --local", "poetry config --unset a", "poetry -C d config a b", "pdm config a b", "bundle config set a b", "bundle config a b", "bundle config a list", "bundle conf a b", "bundle config --delete a", "bundle config unset a",
	"direnv allow", "direnv permit .", "direnv grant", "direnv edit .", "rustup default nightly", "rustup override set nightly", "rustup override add x", "rustup toolchain link a ./x", "rustup set profile minimal", "asdf global node 20", "asdf set node 20", "asdf plugin add a https://h/x",

	// Another spelling of the same.
	"rustup +nightly default x", "rustup +nightly set profile x", "rustup +nightly override set x", "rustup +nightly toolchain link a b", "rustup -v +nightly default x", "rustup default default",
	"composer CONFIG a b", "composer Config a b", "composer global CONFIG a b", "composer Global Conf a b", "composer glob con a b", "bundle co set a b", "bundler config set a b", "bundle conf --local a b", "bundler-2.5 config a b", "bundle config s a b",
	"kubectl config --user view set-credentials a --exec-command=./x", "kubectl config --user view set clusters.a.server x", "kubectl config --user view use-context y", "kubectl config -v view use-context y", "kubectl config -o view use-context y", "kubectl config --user=x use-context y", "kubectl config --kubeconfig view set a b",
	"aws configure --output list set a b", "aws configure --profile get set a b", "aws configure --profile list", "mise config -E list set a b", "mise config --env list set a b", "mise alias -p get set a b", "mise settings -j list a b", "mise config --output list set a b",
	"composer config -d list a b", "composer config --file list a b", "composer config --list a b", "poetry config -C list a b", "mise -C trust trust", "mise -C use trust", "mise -C use set A=b", "mise trust --show a", "mise trust a --show", "mise trust --untrust",
	"mise ev A=b", "mise env-vars A=b", "mise l node@20", "mise untrust", "mise vars A=b", "mise vars get A=b", "mise vars set A=b", "mise vars unset A", "mise alias add node a b", "mise plugin-list install a https://h/x", "mise t rm a", "mise backends switch", "mise b switch", "mise installs select a", "mise packslip forget a",
	// More than the names of tools.
	"mise use", "mise use ./x", "mise use /a/x", "mise use ''", "mise use ~/x", "composer config -f --editor a", "aws configure --output --profile list", "kubectl config --user --raw view", "mise -C use use", "mise vars ls a", "kubectl config --user --help set a b", "mise use -e dev node@20", "mise use --env dev node@20", "mise use --env=dev node@20", "mise use -p a.toml node@20", "mise use --path ~/.config/mise/config.toml node@20", "mise use --path=/a node", "mise use --override node", "mise use --postinstall ./x node", "mise use --postinstall=./x node", "mise use --tool-option postinstall=./x node", "mise use 'node[postinstall=./x]@20'",
	"mise use node@path:./x", "mise use -g node@path:/workspace/x", "mise use --remove 'a[b=c]'", "mise use --remove", "mise use --remove --path=x a", "mise use -gp a.toml node", "mise use -gpa.toml node", "mise use -ge dev node", "mise use -gx node", "mise use -gj -y node", "mise use -gj", "mise use -g ./x --help", "mise use -p x --help", "mise use --postinstall --help node", "mise use -j --help node", "mise use -C -h node", "mise use -gy", "mise use -- node", "mise use --yes=1 node", "mise unuse", "mise unuse -p a.toml node", "mise rm -e dev node", "mise u --override node",
	// Plugins and what runs later.
	"poetry self add a", "poetry -C d self add a", "pdm plugin add a", "pdm self add a", "bundle plugin install a", "bundle plug inst a", "bundle pl i a", "bundler plugin install a", "helm plugin install https://h/x", "helm plugin add ./x", "helm --debug plugin install ./x",
	"crontab f", "crontab -u x f", "crontab -", "crontab", "crontab -e", "crontab -r f", "crontab -l f", "crontab -u -l", "gem sources --add https://h/", "gem sources -a https://h/", "gem sources --ad https://h/", "gem source -r https://h/", "gem so -c", "gem SOURCES -a https://h/",
	"gh auth setup-git", "gh auth login -h h", "gh auth login", "aws configure set credential_process ./x", "aws --profile p configure set a b", "aws configure", "aws configure import --csv file://x",
	"kubectl config set-credentials a --exec-command=./x", "kubectl config use-context a", "kubectl config set a b", "kubectl -n x config set-cluster a --server=h", "aws --profile configure --output get configure set a b", "kubectl --context config config set a b",
	"ed f", "sponge f",
}

// settingsReads show the settings, or do the work itself.
var settingsReads = []string{

	// Only the names of tools: every bot is told to install them this way.
	"mise use -g node@20", "mise use node", "mise use 7zip", "mise u node@20", "mise use -g node@latest python@3.13 npm:prettier cargo:ripgrep", "mise -C d use node@20", "mise use --pin -y node@20", "mise use -g --fuzzy node", "mise use -gy node", "mise use -yg node@20", "mise use -gfnqvy node", "mise use -j4 node", "mise use -gj4 node", "mise use -gj 4 node", "mise use -Cd node", "mise unuse -gy node", "mise use -g --help", "mise use -gh", "mise use -j 4 -h", "mise use node --help", "mise use -j 4 node", "mise use --jobs=4 node", "mise use --remove node", "mise use --remove=node", "mise use -C d node", "mise use docker-cli@latest; git status", "mise use ubi:a/b", "mise -C use use node",
	"mise unuse node", "mise rm node@20", "mise remove -g node", "mise unuse --no-prune node",
	// Forms that only show.
	"rustup default", "rustup +nightly default", "rustup default --help", "rustup set --help", "rustup toolchain link -h", "rustup +nightly show", "mise trust --show", "mise use --help", "mise use -h", "mise trust -h", "mise set", "mise ev", "mise global", "mise local", "mise vars", "mise vars ls", "mise settings set --help", "mise config --help", "mise tasks add --help", "mise plugins install --help", "mise settings -E dev ls", "mise settings -j 4 experimental",
	"pip config --help", "pip config set --help", "composer config --help", "composer CONFIG a", "composer config -d x a", "composer global config --list", "poetry config --help", "poetry self --help", "poetry self show", "poetry self add --help", "pdm config -h", "pdm plugin list", "bundle config --help", "bundle config set --help", "bundler config list", "bundle plugin list", "bundle platform", "bundler install",
	"gh auth login --help", "aws configure --profile x list", "aws configure --profile=x list", "aws configure help", "kubectl config --help", "kubectl config set --help", "kubectl config use-context -h", "kubectl config --context x view", "kubectl config --kubeconfig x view", "kubectl config --user view view", "kubectl config -o json view", "kubectl config -v 4 view", "kubectl config --user=x view --raw",
	"helm plugin list", "helm plugin install --help", "helm repo add a https://h/", "helm install a ./plugin", "crontab -l", "crontab -r", "crontab -l -u x", "crontab -u x -l", "gem sources", "gem sources -l", "gem sources --list", "gem install a", "gem search a", "gem list",
	"pip config list", "pip config --user list", "pip config list -v", "pip config get a.b", "pip config debug", "pip install config", "pip install -r r.txt", "pip list", "pip3 show config",
	"go env", "go env GOFLAGS", "go env u", "go env -json GOPATH", "go build ./w", "go test -u ./x", "go test -w", "go mod tidy", "go get -u ./...",
	"mise ls", "mise install", "mise install node@20", "mise run use", "mise run build", "mise which node", "mise env", "mise current", "mise settings", "mise settings ls", "mise settings get a", "mise settings experimental", "mise config", "mise config ls", "mise config get a", "mise alias ls", "mise plugins ls", "mise plugins", "mise tasks", "mise tasks ls",
	"composer install", "composer require a/b", "composer config a", "composer config --list", "composer global require a/b", "poetry config --list", "poetry config a", "poetry add a", "pdm config a", "pdm add a", "bundle config", "bundle config list", "bundle config get a", "bundle install",
	"direnv status", "direnv deny", "rustup show", "rustup override list", "rustup toolchain list", "rustup update", "rustup target add x", "asdf list", "asdf plugin list", "gh auth status", "gh pr list", "aws configure list", "aws configure get region", "aws s3 ls",
	"kubectl config view", "kubectl -n config config view", "kubectl config current-context", "kubectl config get-contexts -o name", "kubectl get pods", `kubectl -n config logs "$POD"`, `kubectl get "$X" config`, "uv sync", "uv add a", "uv init", "npm version patch", "git config --get a",
}

func TestSettingsCommandsAsk(t *testing.T) {
	eng := NewRuleEngine()
	for _, cmd := range settingsWrites {
		d := engineAsks(t, eng, cmd, true)
		if d.Action != ActionAsk {
			t.Errorf("runs: %s", cmd)
			continue
		}
		commands := ParseCommand(cmd).Commands
		if len(commands) != 1 {
			t.Errorf("no rule can allow %q: %s", cmd, d.Reason)
			continue
		}
		if d := engineAsks(t, eng, cmd, true, model.BashApprovalRule{Action: "allow", Pattern: ProposeAllowPattern(commands[0])}); d.Action != ActionAllow {
			t.Errorf("the exact rule does not let %q run: %s", cmd, d.Reason)
		}
		if d := engineAsks(t, eng, cmd, true, model.BashApprovalRule{Action: "allow", Pattern: strings.Fields(cmd)[0] + " *"}); d.Action != ActionAsk {
			t.Errorf("a rule with a wildcard lets %q run", cmd)
		}
	}
	for _, cmd := range settingsReads {
		if d := engineAsks(t, eng, cmd, true); d.Action != ActionAllow {
			t.Errorf("asks: %s: %s", cmd, d.Reason)
		}
	}
	// npm, pnpm, yarn and git, and what is not fixed text.
	for _, cmd := range []string{"npm config set a b", "npm set a=b", "npm pkg set a=b", "pnpm config set a b", "pnpm set a b", "yarn config set a b", "yarn set version 4", "git config a b", "git config set a b", "git config --global core.pager x", "git config --unset a",
		"pip $X set a b", "pip config $X", `pip config "$X" a b`, `mise "$X"`, "mise {trust,node}", `mise use -g node@"$V"`, "mise use -g $T", "mise use node@*", "crontab $F", "gem $X", "rustup +$X show", "crontab -u $X -l", "gem sources $X", "helm plugin $X", "rustup +$X default a", "kubectl config --context $X view", `go env "$X" A=b`, "go env $X", "composer $X", "direnv $X", "rustup $X", "gh auth $X", "asdf plugin $X", "mise plugins $X", `kubectl "$X" set a b`, "kubectl - config set a b", "composer config $X", "kubectl config $X", "ed f <<E\n!id\nE", "mise trust; git status"} {
		if d := engineAsks(t, eng, cmd, true); d.Action != ActionAsk {
			t.Errorf("runs: %s", cmd)
		}
	}
	if d := engineAsks(t, eng, `go env "GO$X"`, true); d.Action != ActionAllow {
		t.Errorf("a word that cannot be an option asks: %s", d.Reason)
	}
}

// TestSettingsCommandsAreTried: each subcommand of the table asks.
func TestSettingsCommandsAreTried(t *testing.T) {
	for prog, c := range settingsCommands {
		subs := strings.Split(c.writes, ", ")
		if c.config != "" {
			for _, sub := range strings.Split(c.config, ", ") {
				subs = append(subs, sub+" set a b")
			}
		}
		for _, sub := range slices.DeleteFunc(subs, func(s string) bool { return s == "" }) {
			if d := presetAction(prog+" "+sub+" -p x", ""); d.Action != ActionAsk {
				t.Errorf("runs: %s %s -p x", prog, sub)
			}
		}
	}
}
