package bashgate

import (
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// StarterPresetRules returns the short, one-click example rule set offered in
// Pod Settings when switching the approval gate on. These rules are examples to
// catch common destructive commands—NOT a security sandbox or protection boundary
// (a bot can still evade them via write_file + script execution; egress policy
// and container isolation are the real boundary).
func StarterPresetRules() []model.BashApprovalRule {
	return []model.BashApprovalRule{
		{Action: model.BashApprovalActionAsk, Pattern: "rm *..*", Comment: "Ask on recursive/path-traversal deletes"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /tmp/* *", Comment: "Ask on multi-target rm -rf outside /tmp"},
		{Action: model.BashApprovalActionAllow, Pattern: "rm -rf /tmp/?*", Comment: "Allow single-target cleanup inside /tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /var/tmp/* *", Comment: "Ask on multi-target rm -rf outside /var/tmp"},
		{Action: model.BashApprovalActionAllow, Pattern: "rm -rf /var/tmp/?*", Comment: "Allow single-target cleanup inside /var/tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *", Comment: "Ask before recursive force delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -fr *", Comment: "Ask before recursive force delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -r *", Comment: "Ask before recursive delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm --recursive *", Comment: "Ask before recursive delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push *--force*", Comment: "Ask before git force push"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push -f*", Comment: "Ask before git force push (-f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -f", Comment: "Ask before git force push (-f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -f *", Comment: "Ask before git force push (-f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * delete*", Comment: "Ask before deleting DigitalOcean resources"},
		{Action: model.BashApprovalActionAsk, Pattern: "terraform destroy*", Comment: "Ask before terraform destroy"},
		{Action: model.BashApprovalActionAsk, Pattern: "kubectl delete*", Comment: "Ask before deleting Kubernetes resources"},
		{Action: model.BashApprovalActionAsk, Pattern: "gh repo delete*", Comment: "Ask before deleting GitHub repositories"},
		{Action: model.BashApprovalActionAsk, Pattern: "dd *", Comment: "Ask before raw disk write (dd)"},
		{Action: model.BashApprovalActionAsk, Pattern: "mkfs*", Comment: "Ask before formatting filesystems (mkfs)"},
	}
}

// StarterPresetPolicy returns a ready-to-save rules-mode policy populated with
// StarterPresetRules and the default 24-hour expiry.
func StarterPresetPolicy() model.PodBashApprovalPolicy {
	h := model.DefaultBashApprovalTimeoutHours
	return model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeRules,
		TimeoutHours: &h,
		Rules:        StarterPresetRules(),
	}
}

// InsertAllowRule returns a validated copy of policy with a new allow rule for
// pattern inserted directly ABOVE insertBeforeIdx (the ask rule that matched),
// or appended to the end when insertBeforeIdx < 0 (no rule matched, e.g.,
// unmatched command on a non-human wake). If an identical allow rule already
// sits at or above the insertion index, the policy is returned unchanged.
func InsertAllowRule(policy model.PodBashApprovalPolicy, pattern string, insertBeforeIdx int, comment string) (model.PodBashApprovalPolicy, error) {
	cleanPolicy, err := model.NormalizeAndValidateBashApprovalPolicy(&policy)
	if err != nil {
		return model.PodBashApprovalPolicy{}, err
	}
	if cleanPolicy.EffectiveMode() != model.BashApprovalModeRules {
		return model.PodBashApprovalPolicy{}, fmt.Errorf("always-allow rules can only be added in %q mode (current mode: %q)",
			model.BashApprovalModeRules, cleanPolicy.EffectiveMode())
	}
	rule, err := model.NormalizeAndValidateBashApprovalRule(model.BashApprovalRule{
		Action:  model.BashApprovalActionAllow,
		Pattern: pattern,
		Comment: comment,
	})
	if err != nil {
		return model.PodBashApprovalPolicy{}, err
	}

	rules := append([]model.BashApprovalRule(nil), cleanPolicy.Rules...)
	insertAt := len(rules)
	if insertBeforeIdx >= 0 && insertBeforeIdx < len(rules) {
		insertAt = insertBeforeIdx
	}

	// Avoid duplicating an identical allow rule that is already reachable at or
	// above insertAt.
	for i := 0; i <= insertAt && i < len(rules); i++ {
		if rules[i].Action == model.BashApprovalActionAllow && rules[i].Pattern == rule.Pattern {
			return cleanPolicy, nil
		}
	}

	updated := make([]model.BashApprovalRule, 0, len(rules)+1)
	updated = append(updated, rules[:insertAt]...)
	updated = append(updated, rule)
	updated = append(updated, rules[insertAt:]...)
	cleanPolicy.Rules = updated

	return model.NormalizeAndValidateBashApprovalPolicy(&cleanPolicy)
}

// ProposeAllowPattern suggests a conservative glob pattern for a single parsed
// simple command: program plus subcommand words (and leading flag when no
// subcommand follows), with '*' for trailing arguments.
func ProposeAllowPattern(cmd SimpleCommand) string {
	if len(cmd.Argv) == 0 {
		return ""
	}
	prog := strings.TrimSpace(cmd.Program)
	if prog == "" {
		prog = strings.TrimSpace(cmd.Argv[0])
	}
	if prog == "" {
		return ""
	}

	prefix := []string{EscapeGlobLiteral(prog)}
	maxSub := 1
	if isMultiSubcommandCLI(prog) {
		maxSub = 2
	}

	idx := 1
	subCount := 0
	for idx < len(cmd.Argv) && subCount < maxSub {
		tok := cmd.Argv[idx]
		if !isSubcommandWord(tok) {
			break
		}
		prefix = append(prefix, EscapeGlobLiteral(tok))
		subCount++
		idx++
	}

	// If no subcommand word was consumed and the first argument is a flag (e.g.
	// "rm -rf /workspace/build" or "ls -la /workspace"), include that single
	// flag in the prefix when more arguments follow so we propose "rm -rf *"
	// rather than the overly broad "rm *".
	if subCount == 0 && idx < len(cmd.Argv) && isSimpleFlag(cmd.Argv[idx]) {
		prefix = append(prefix, EscapeGlobLiteral(cmd.Argv[idx]))
		idx++
	}

	if idx < len(cmd.Argv) {
		return strings.Join(prefix, " ") + " *"
	}
	return strings.Join(prefix, " ")
}

func isMultiSubcommandCLI(prog string) bool {
	switch prog {
	case "doctl", "gh", "docker", "podman", "kubectl", "gcloud", "aws", "az", "fly", "flyctl", "helm", "systemctl", "journalctl":
		return true
	default:
		return false
	}
}

func isSubcommandWord(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") {
		return false
	}
	if len(tok) > 32 {
		return false
	}
	hasLetter := false
	for _, r := range tok {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLetter = true
		case (r >= '0' && r <= '9') || r == '-' || r == '_':
		default:
			return false
		}
	}
	return hasLetter
}

func isSimpleFlag(tok string) bool {
	if len(tok) < 2 || !strings.HasPrefix(tok, "-") || tok == "--" {
		return false
	}
	if len(tok) > 32 {
		return false
	}
	for _, r := range tok[1:] {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return true
}
