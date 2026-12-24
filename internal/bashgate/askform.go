package bashgate

import (
	"path"
	"slices"
	"strings"
)

// ---------------------------------------------------------------------------
// Other spellings of a command, for ask rules only
//
// An ask rule is one line of text, but the same action can be written in many
// ways. For every command the gate builds templates that accept the usual other
// spellings, and one match is enough to ask. Allow rules never see them.
// ---------------------------------------------------------------------------

// multiLevelCLIs take nested subcommands and accept options between them
// (`gh repo --yes delete x`). Whether an option uses the next word is not known
// here, so both readings are tried.
var multiLevelCLIs = map[string]bool{
	"gh": true, "glab": true, "doctl": true, "kubectl": true, "oc": true, "terraform": true, "tofu": true, "terragrunt": true, "helm": true,
	"aws": true, "gcloud": true, "gsutil": true, "az": true, "hcloud": true, "flyctl": true, "fly": true, "heroku": true, "vercel": true,
	"netlify": true, "wrangler": true, "supabase": true, "firebase": true, "vault": true, "pulumi": true, "stripe": true, "op": true,
	"docker": true, "podman": true, "docker-compose": true, "podman-compose": true, "nerdctl": true, "systemctl": true,
	"npm": true, "pnpm": true, "yarn": true, "bun": true, "cargo": true, "rustup": true, "pip": true, "pip3": true, "uv": true, "conda": true, "brew": true,
	"apt": true, "apt-get": true, "dnf": true, "yum": true, "pacman": true, "snap": true, "flatpak": true, "zfs": true, "zpool": true, "btrfs": true, "rclone": true, "restic": true,
}

func buildAskTemplates(prog string, words []parsedWord, extra [][]parsedWord, redirs []parsedWord, home string) [][]TmplAtom {
	var out [][]TmplAtom
	add := func(ws []parsedWord) { out = append(out, buildWordTemplate(ws)) }
	base := append([]parsedWord{staticWord(prog)}, words[1:]...)
	sets := append([][]parsedWord{base}, extra...)
	if prog == "git" {
		for _, ws := range sets {
			sets = append(sets, gitDiscardForms(ws)...)
		}
		for _, ws := range sets {
			add(ws)
		}
	}
	if multiLevelCLIs[prog] {
		out = append(out, subcommandTemplate(base))
		if short := dockerShortForm(base); short != nil {
			out = append(out, subcommandTemplate(short))
		}
		for _, ws := range dockerAliasForms(base) {
			out = append(out, subcommandTemplate(ws))
		}
	}
	if len(redirs) > 0 { // `dd > /dev/sda` has no words after the name
		add(append(append([]parsedWord(nil), base...), redirs...))
	}
	for _, ws := range sets {
		clean, homes := pathForms(ws, home)
		if clean != nil {
			add(clean)
		}
		if homes != nil {
			add(homes)
		}
	}
	return out
}

// subcommandTemplate accepts words with any of its options left out, each with
// and without the word that follows it, and with all options at the end.
func subcommandTemplate(words []parsedWord) []TmplAtom {
	out := append([]TmplAtom(nil), words[0].parts...)
	var options []parsedWord
	word := func(w parsedWord, optional bool) {
		if optional {
			out = append(out, TmplAtom{Kind: TmplSkipStart})
		}
		if canBeNoWord(w) {
			out = append(out, TmplAtom{Kind: TmplOptSpace})
		} else {
			out = append(out, TmplAtom{Kind: TmplLit, Ch: ' '})
		}
		out = append(out, wordTemplate(w)...)
		if optional {
			out = append(out, TmplAtom{Kind: TmplSkipEnd})
		}
	}
	valueNext, plain := false, false
	for _, w := range words[1:] {
		option := !plain && len(w.parts) > 0 && (w.parts[0].Kind == TmplStar || w.parts[0].Ch == '-')
		word(w, option || valueNext)
		valueNext = option && !strings.Contains(w.text, "=")
		if option {
			options = append(options, w)
		}
		if !w.dynamic && w.text == "--" {
			plain, valueNext = true, false
		}
	}
	for _, w := range options {
		word(w, true)
	}
	return out
}

// dockerShortForm writes docker volume remove as docker volume rm, and list as ls, or
// returns nil. A container of that name is changed too, which only asks more.
func dockerShortForm(words []parsedWord) []parsedWord {
	if words[0].text != "docker" {
		return nil
	}
	var short []parsedWord
	for i, w := range words {
		to := map[string]string{"remove": "rm", "list": "ls"}[w.text]
		if i == 0 || w.dynamic || to == "" {
			continue
		}
		if short == nil {
			short = append(short, words...)
		}
		short[i] = staticWord(to)
	}
	return short
}

// dockerAliases has the names of one command in each part, from the lines "Aliases:" of
// docker's help texts. In the table X in {X} stands for each of the words in front.
var dockerAliases = parseDockerAliases(`
	attach commit cp create diff exec export kill logs pause port rename restart run start stats stop top unpause update wait: {X}, container {X}
	history import load pull push save tag: {X}, image {X}
	checkpoint config context network node plugin secret service stack volume: {X} ls, {X} list
	checkpoint config context network node plugin secret service volume: {X} rm, {X} remove
	-: ps, container ls, container list, container ps
	-: rm, container rm, container remove
	-: images, image ls, image list
	-: rmi, image rm, image remove
	-: build, builder build, image build, buildx build, buildx b
	-: buildx bake, buildx f
	-: compose bridge transformations ls, compose bridge transformations list
	-: stack rm, stack remove, stack down
	-: stack deploy, stack up
	-: events, system events
	-: info, system info
`)

func parseDockerAliases(table string) [][][]string {
	var groups [][][]string
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		names, forms, _ := strings.Cut(line, ":")
		for _, name := range strings.Fields(names) {
			var group [][]string
			for _, form := range strings.Split(forms, ",") {
				group = append(group, strings.Fields(strings.ReplaceAll(form, "{X}", name)))
			}
			groups = append(groups, group)
		}
	}
	return groups
}

// dockerAliasForms writes docker container remove x as docker rm x and as docker container
// rm x, and so on. Options in front, and a word behind one, which could be its value, are
// passed over. In docker container $X y the variable stands for the whole rest of a name,
// so without the word container that can be every other name; docker $X y can be already.
func dockerAliasForms(words []parsedWord) [][]parsedWord {
	if !hasField("docker podman nerdctl", words[0].text) {
		return nil
	}
	var out [][]parsedWord
	for at := 1; at < len(words); at++ {
		rest := words[at:]
		if len(rest) > 1 && !rest[0].dynamic && rest[1].dynamic && slices.ContainsFunc(dockerAliases, func(group [][]string) bool {
			return slices.ContainsFunc(group, func(name []string) bool { return len(name) > 1 && name[0] == rest[0].text })
		}) {
			out = append(out, slices.Concat(words[:at], rest[1:]))
		}
		for _, group := range dockerAliases {
			for i, name := range group {
				if !startsWithName(rest, name) {
					continue
				}
				for j, other := range group {
					if i == j {
						continue
					}
					form := slices.Clone(words[:at])
					for _, w := range other {
						form = append(form, staticWord(w))
					}
					out = append(out, append(form, rest[len(name):]...))
				}
			}
		}
		option := func(w parsedWord) bool { return w.dynamic || strings.HasPrefix(w.text, "-") }
		if !option(words[at]) && (at == 1 || !option(words[at-1])) {
			break
		}
	}
	return out
}

func startsWithName(words []parsedWord, name []string) bool {
	if len(words) < len(name) {
		return false
	}
	for i, w := range name {
		if words[i].dynamic || words[i].text != w {
			return false
		}
	}
	return true
}

// pathForms returns the words with paths cleaned up (`//`, `/./`, `x/../`) and ~
// written out, and the same with the home folder written as ~. nil means that
// nothing changes.
func pathForms(words []parsedWord, home string) (clean, homes []parsedWord) {
	for i, w := range words {
		if i == 0 {
			continue
		}
		c := w
		switch text := w.text; {
		case w.tilde:
			c = replaceWordStart(w, "~", home)
		case strings.HasPrefix(text, "$HOME/") && len(w.parts) > 1 && w.parts[0].Kind == TmplStar && w.parts[1].Kind == TmplLit && w.parts[1].Ch == '/':
			c.parts = append(append([]TmplAtom(nil), staticWord(home).parts...), w.parts[1:]...)
			c.text = home + text[len("$HOME"):]
		}
		if !c.dynamic && strings.Contains(c.text, "/") && !strings.Contains(c.text, "://") && !strings.HasPrefix(c.text, "-") {
			if p := path.Clean(c.text); p != c.text {
				c = staticWord(p)
			}
		}
		if c.text != w.text {
			if clean == nil {
				clean = append([]parsedWord(nil), words...)
			}
			clean[i] = c
		}
		if c.text == home || strings.HasPrefix(c.text, home+"/") {
			if homes == nil {
				homes = append([]parsedWord(nil), words...)
			}
			homes[i] = replaceWordStart(c, home, "~")
		}
	}
	return clean, homes
}

// replaceWordStart changes a fixed ASCII start of w.
func replaceWordStart(w parsedWord, from, to string) parsedWord {
	if !strings.HasPrefix(w.text, from) || len(w.parts) < len(from) {
		return w
	}
	w.text = to + w.text[len(from):]
	w.parts = append(append([]TmplAtom(nil), staticWord(to).parts...), w.parts[len(from):]...)
	return w
}

// gitDiscardForms spells out what throws away changes in the working tree:
// `git checkout TREE PATH` as `git checkout -- PATH`, and `git restore PATH`
// as `git restore --worktree PATH`.
func gitDiscardForms(words []parsedWord) [][]parsedWord {
	if len(words) < 3 || words[1].dynamic {
		return nil
	}
	insert := func(at int, s string) [][]parsedWord {
		ws := append([]parsedWord(nil), words[:at]...)
		return [][]parsedWord{append(append(ws, staticWord(s)), words[at:]...)}
	}
	switch words[1].text {
	case "checkout":
		var operands []parsedWord
		dashes, options := false, false
		for _, w := range words[2:] {
			switch {
			case dashes || !startsWithDash(w):
				operands = append(operands, w)
			case !w.dynamic && w.text == "--":
				dashes = true
				operands = nil // the tree, not a path
			case strings.HasPrefix(w.text, "-b"):
				return nil
			default:
				options = true
			}
		}
		start := []parsedWord{words[0], words[1]}
		switch {
		case dashes:
			return [][]parsedWord{append(append(start, staticWord("--")), operands...)}
		case len(operands) > 1:
			return [][]parsedWord{append(append(start, staticWord("--")), operands[1:]...)}
		case len(operands) == 1 && neverABranch(operands[0]):
			return [][]parsedWord{append(append(start, staticWord("--")), operands...)}
		case options:
			return [][]parsedWord{append(start, operands...)}
		}
	case "restore":
		staged := false
		for _, w := range words[2:] {
			if !w.dynamic && w.text == "--" {
				break
			}
			if !startsWithDash(w) {
				continue
			}
			short := !strings.HasPrefix(w.text, "--")
			if w.text == "--worktree" || short && strings.Contains(w.text, "W") {
				return insert(2, "--worktree")
			}
			staged = staged || w.text == "--staged" || short && strings.Contains(w.text, "S")
		}
		if !staged {
			return insert(2, "--worktree")
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Templates of single words
// ---------------------------------------------------------------------------

// isAnchoredGlob is true for a word like `./*.log`: it becomes one or more file
// names that all start the same way, so none of them can be an option.
func isAnchoredGlob(w parsedWord) bool {
	return isPureGlob(w) && len(w.parts) > 0 && w.parts[0].Kind == TmplLit && w.parts[0].Ch != '-'
}

// canBeNoWord is true for a word that can disappear or run into its neighbours.
func canBeNoWord(w parsedWord) bool {
	return w.dynamic && (w.unquoted || w.hasMultiWordParam) && !isAnchoredGlob(w)
}

func wordTemplate(w parsedWord) []TmplAtom {
	if isAnchoredGlob(w) {
		out := append([]TmplAtom{{Kind: TmplLoopStart}}, w.parts...)
		return append(out, TmplAtom{Kind: TmplLoopEnd})
	}
	out := append([]TmplAtom(nil), w.parts...)
	for i := range out {
		out[i].InName = false
	}
	return out
}

func buildWordTemplate(words []parsedWord) []TmplAtom {
	var out []TmplAtom
	for i, w := range words {
		if i > 0 {
			if canBeNoWord(w) || canBeNoWord(words[i-1]) {
				out = append(out, TmplAtom{Kind: TmplOptSpace})
			} else {
				out = append(out, TmplAtom{Kind: TmplLit, Ch: ' '})
			}
		}
		out = append(out, wordTemplate(w)...)
	}
	return coalesceTmplAtoms(out)
}

// withDotSlash returns words with ./ before every leading wildcard, or nil when
// there is none or something else in the words is not fixed either.
func withDotSlash(words []parsedWord) (fixed []parsedWord, glob string) {
	for i, w := range words {
		if i == 0 || !w.dynamic || isAnchoredGlob(w) {
			continue
		}
		if !isPureGlob(w) || !w.parts[0].InName {
			return nil, ""
		}
		if fixed == nil {
			fixed, glob = append([]parsedWord(nil), words...), w.text
		}
		fixed[i].text = "./" + w.text
		fixed[i].parts = append(append([]TmplAtom(nil), staticWord("./").parts...), w.parts...)
	}
	return fixed, glob
}

// neverABranch is for `git checkout WORD`: names that git allows for no branch,
// tag or commit, so that WORD can only be a path whose changes are thrown away.
func neverABranch(w parsedWord) bool {
	t := w.text
	return w.tilde || w.hasUnquotedGlob || strings.HasPrefix(t, "/") || strings.HasPrefix(t, ".") || strings.HasPrefix(t, ":(") || strings.HasPrefix(t, ":!") || strings.HasPrefix(t, ":/") ||
		strings.HasSuffix(t, "/") || strings.HasSuffix(t, ".") || strings.HasSuffix(t, ".lock") || strings.Contains(t, "/.") || strings.Contains(t, "//") || !w.dynamic && strings.ContainsAny(t, "*?[\\ ")
}
