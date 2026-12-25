package bashgate

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// CheckFilePath refuses a path that the file tools cannot write to anyway: the sandbox takes
// only whole paths in /workspace, and that itself is a folder. So nobody is asked about a write that cannot happen, and
// the "Test a Command" box says the same as the tool.
func CheckFilePath(tool, file string) error {
	if strings.TrimSpace(file) == "" {
		return errors.New("path is required")
	}
	clean := path.Clean(file)
	if clean == "/workspace" {
		return fmt.Errorf("%s writes files, and /workspace is a folder", tool)
	}
	if !strings.HasPrefix(clean, "/workspace/") {
		return fmt.Errorf("%s writes only files in /workspace, given by their whole path from / on, so it refuses %s without asking anybody", tool, cardtext.Long(file))
	}
	return nil
}

// evaluateFileWrite judges a write of write_file or edit_file. In the modes rules and all
// it asks for the files for which `echo x > PATH` asks in rules mode, by the same code
// (checkWritten), and for no other, whoever started the turn. Only in rules mode do allow
// rules count, as for commands.
func evaluateFileWrite(req EvalRequest) Decision {
	mode := req.Policy.EffectiveMode()
	d := Decision{Action: ActionAllow, Mode: mode, MatchedRuleIndex: -1}
	switch mode {
	case model.BashApprovalModeOff:
		d.why = say("Approval gate is off.")
		return d
	case model.BashApprovalModeRules, model.BashApprovalModeAll:
	default:
		d.Action, d.Opaque = ActionAsk, true
		d.OpaqueReason = say("unknown approval gate mode %s", word(mode)).String()
		d.why = say("Unknown approval gate mode %s.", word(mode))
		return d
	}

	p := judgeWrittenFile(req.Path, req.Cwd, podEnvs{req.PodEnv, req.BotEnv})
	if !p.opaque {
		d.why = say("Allowed (not a file that the gate protects).")
		return d
	}
	d.Action = ActionAsk
	d.TriggerCommands = []string{FileWriteCommand(req.Tool, req.Path)}
	if mode == model.BashApprovalModeAll {
		d.Opaque, d.why = !p.controlFile || p.paths().anyFile, p.opaqueReason.Sentence()
		if d.Opaque {
			d.OpaqueReason = p.opaqueReason.String()
		}
		return d
	}
	d.AllowPatternExactOnly = true
	if p.controlFile && !p.paths().anyFile {
		d.SuggestedAllowPattern = proposeFileRule(req.Tool, req.Path)
	}
	if d.SuggestedAllowPattern == "" {
		d.Opaque, d.OpaqueReason = true, p.opaqueReason.String()
		d.why = say("%s "+OpaqueAdvice, p.opaqueReason.Sentence())
		return d
	}
	for i, rule := range req.Policy.Rules {
		if rule.Action != model.BashApprovalActionAllow || IsLegacyAlwaysAllowRule(rule) {
			continue
		}
		if tool, file, ok := parseFileRule(rule.Pattern); ok && tool == req.Tool && file == path.Clean(req.Path) {
			return Decision{Action: ActionAllow, Mode: mode, MatchedRuleIndex: i, MatchedRulePattern: rule.Pattern,
				why: say("Matched rule #%s (allow %s).", number(i+1), cardtext.Long(rule.Pattern))}
		}
	}
	d.CanAlwaysAllow = true
	d.why = p.opaqueReason.Sentence()
	return d
}

// judgeWrittenFile is opaque, with the reason, when a redirection to the file asks.
func judgeWrittenFile(file, cwd string, env podEnvs) *astExtractor {
	paths := gatePathsFor(env)
	p := &astExtractor{raw: file, dirs: paths.startDir(cwd), podPaths: paths}
	if reason := checkSourceBytes("'" + file + "'"); reason != none { // as it would stand in a command
		p.failOpaque(reason)
		return p
	}
	w := staticWord(file)
	w.tilde = file == "~" || strings.HasPrefix(file, "~/")
	p.checkWritten(w, cardtext.New("writes to sensitive control file %s"))
	return p
}

// FileWriteCommand is what stands for a write in the place of a command, on the card and
// in the timeline. For a file in /workspace it is also the rule that allows it.
func FileWriteCommand(tool, file string) string {
	if strings.HasPrefix(file, "/") {
		file = path.Clean(file)
	}
	return tool + " " + quoteRuleWord(file, false)
}

// A file rule allows write_file or edit_file to write one control file, with any content.
// It names the tool and the whole path in /workspace, without wildcards. It never counts
// for a command, and no other rule counts for these tools.
func parseFileRule(pattern string) (tool, file string, ok bool) {
	rule, ok := parseAllowRule(pattern)
	if !ok || len(rule.assigns) > 0 || len(rule.redirs) > 0 {
		return "", "", false
	}
	words := []string{""}
	for _, a := range rule.atoms {
		switch {
		case a.kind != atomLiteral || a.ch == tildeRune:
			return "", "", false
		case a.ch == sepRune:
			words = append(words, "")
		default:
			words[len(words)-1] += string(a.ch)
		}
	}
	if len(words) != 2 || !model.IsFileWriteTool(words[0]) || !strings.HasPrefix(words[1], "/workspace/") || path.Clean(words[1]) != words[1] {
		return "", "", false
	}
	return words[0], words[1], true
}

func isFileRule(pattern string) bool {
	_, _, ok := parseFileRule(pattern)
	return ok
}

// proposeFileRule is "" when no rule can name the file, as outside of /workspace, where
// the tools cannot write either.
func proposeFileRule(tool, file string) string {
	pattern := FileWriteCommand(tool, file)
	if utf8.RuneCountInString(pattern) > model.MaxBashApprovalPatternRunes {
		return ""
	}
	if t, f, ok := parseFileRule(pattern); !ok || t != tool || f != path.Clean(file) {
		return ""
	}
	return pattern
}
