package bashgate

import (
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// StarterPresetRules returns the short, one-click example rule set offered in
// Pod Settings when switching the approval gate on. Rules mode is a guardrail
// against mistakes and known destructive/exec shapes—NOT a security boundary
// against a bot determined to evade it (mode "all" is the boundary, and
// container isolation + egress firewall remain the real sandbox).
func StarterPresetRules() []model.BashApprovalRule {
	return []model.BashApprovalRule{
		{Action: model.BashApprovalActionAsk, Pattern: "rm *../*", Comment: "Ask on path-traversal deletes"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm *..", Comment: "Ask on path-traversal deletes"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm *.. *", Comment: "Ask on path-traversal deletes"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /tmp/* *", Comment: "Ask on multi-target rm -rf outside /tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /tmp/*/*", Comment: "Ask on nested path or symlink subpath under /tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /tmp/*/", Comment: "Ask on trailing-slash symlink traversal under /tmp"},
		{Action: model.BashApprovalActionAllow, Pattern: "rm -rf /tmp/?*", Comment: "Allow single-segment cleanup directly inside /tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /var/tmp/* *", Comment: "Ask on multi-target rm -rf outside /var/tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /var/tmp/*/*", Comment: "Ask on nested path or symlink subpath under /var/tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -rf /var/tmp/*/", Comment: "Ask on trailing-slash symlink traversal under /var/tmp"},
		{Action: model.BashApprovalActionAllow, Pattern: "rm -rf /var/tmp/?*", Comment: "Allow single-segment cleanup directly inside /var/tmp"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -r *", Comment: "Ask before recursive delete (-r / -rf)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * -r *", Comment: "Ask before recursive delete (bundled/split -r)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * -r", Comment: "Ask before recursive delete (trailing -r)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm -R *", Comment: "Ask before recursive delete (-R / -Rf)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * -R *", Comment: "Ask before recursive delete (bundled/split -R)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * -R", Comment: "Ask before recursive delete (trailing -R)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm --recursive*", Comment: "Ask before recursive delete (--recursive)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * --recursive*", Comment: "Ask before recursive delete (--recursive)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm --force*", Comment: "Ask before force delete (--force)"},
		{Action: model.BashApprovalActionAsk, Pattern: "rm * --force*", Comment: "Ask before force delete (--force)"},
		{Action: model.BashApprovalActionAsk, Pattern: "find *-delete*", Comment: "Ask before find -delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push *--force*", Comment: "Ask before git force push"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push -f", Comment: "Ask before git force push (-f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push -f *", Comment: "Ask before git force push (-f / -fu)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -f", Comment: "Ask before git force push (trailing -f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -f *", Comment: "Ask before git force push (bundled/split -f)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push +*", Comment: "Ask before git force-push (+refspec)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * +*", Comment: "Ask before git force-push (+refspec)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push *--mirror*", Comment: "Ask before git push --mirror"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push *--delete*", Comment: "Ask before git push --delete"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push -d *", Comment: "Ask before git push -d"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -d *", Comment: "Ask before git push (bundled/split -d)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * -d", Comment: "Ask before git push (trailing -d)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push *--prune*", Comment: "Ask before git push --prune"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push :*", Comment: "Ask before git push ref deletion (:ref)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git push * :*", Comment: "Ask before git push ref deletion (remote :ref)"},
		{Action: model.BashApprovalActionAsk, Pattern: "git -c*", Comment: "Ask before git -c inline config override"},
		{Action: model.BashApprovalActionAsk, Pattern: "git --config-env*", Comment: "Ask before git --config-env override"},
		{Action: model.BashApprovalActionAsk, Pattern: "git --exec-path*", Comment: "Ask before git --exec-path override"},
		{Action: model.BashApprovalActionAsk, Pattern: "git checkout -- *", Comment: "Ask before discarding changes in the working tree"},
		{Action: model.BashApprovalActionAsk, Pattern: "git checkout .*", Comment: "Ask before discarding changes in the working tree"},
		{Action: model.BashApprovalActionAsk, Pattern: "git checkout :*", Comment: "Ask before discarding changes in the working tree"},
		{Action: model.BashApprovalActionAsk, Pattern: "git restore *--worktree*", Comment: "Ask before discarding changes in the working tree"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * delete*", Comment: "Ask before deleting DigitalOcean resources"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * rm", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * rm *", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * del", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * del *", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * d", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl * d *", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "doctl registry * d[tm] *", Comment: "Ask before deleting DigitalOcean resources (short name)"},
		{Action: model.BashApprovalActionAsk, Pattern: "terraform destroy*", Comment: "Ask before terraform destroy"},
		{Action: model.BashApprovalActionAsk, Pattern: "terraform apply *-destroy*", Comment: "Ask before terraform apply -destroy"},
		{Action: model.BashApprovalActionAsk, Pattern: "kubectl delete*", Comment: "Ask before deleting Kubernetes resources"},
		{Action: model.BashApprovalActionAsk, Pattern: "gh repo delete*", Comment: "Ask before deleting GitHub repositories"},
		{Action: model.BashApprovalActionAsk, Pattern: "dd *", Comment: "Ask before raw disk write (dd)"},
		{Action: model.BashApprovalActionAsk, Pattern: "mkfs*", Comment: "Ask before formatting filesystems (mkfs)"},
		{Action: model.BashApprovalActionAsk, Pattern: "mke2fs*", Comment: "Ask before formatting filesystems (mke2fs)"},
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

// IsDestructivePresetPattern reports whether pattern corresponds to one of the
// destructive ask rules in StarterPresetRules. Commands matched by a
// destructive preset rule offer exact-match-only always-allow so clicking
// "Approve & always allow" cannot accidentally neutralize a destructive rule.
func IsDestructivePresetPattern(pattern string) bool {
	pat := strings.TrimSpace(pattern)
	if pat == "" {
		return false
	}
	for _, r := range StarterPresetRules() {
		if r.Action == model.BashApprovalActionAsk && r.Pattern == pat {
			return true
		}
	}
	return false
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

	// An ignored rule of an older version with the same text is replaced: it
	// would otherwise pass for the new one.
	kept := rules[:0]
	for i, r := range rules {
		if IsLegacyAlwaysAllowRule(r) && r.Pattern == rule.Pattern {
			if i < insertAt {
				insertAt--
			}
			continue
		}
		kept = append(kept, r)
	}
	dropped := len(kept) < len(rules)
	rules = kept

	// Avoid duplicating an identical allow rule that is already reachable at or
	// above insertAt.
	for i := 0; i <= insertAt && i < len(rules); i++ {
		if rules[i].Action == model.BashApprovalActionAllow && rules[i].Pattern == rule.Pattern {
			if dropped {
				cleanPolicy.Rules = rules
			}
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
