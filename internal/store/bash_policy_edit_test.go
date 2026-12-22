package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func addRule(pattern string) func(*model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error) {
	return func(cur *model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error) {
		next := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
		if cur != nil {
			next = *cur
		}
		next.Rules = append(append([]model.BashApprovalRule(nil), next.Rules...), model.BashApprovalRule{Action: model.BashApprovalActionAllow, Pattern: pattern})
		return next, nil
	}
}

// Two edits at the same time both end up in the policy.
func TestEditPodBashApprovalPolicyLosesNoEdit(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		st := newTestStore(t)
		ctx := context.Background()
		kr := &staticKeyring{keys: map[string][]byte{}}
		st.SetKeyring(kr)
		pod, err := st.CreatePod(ctx, model.Pod{ID: "p", OwnerUserID: "u", Slug: "p", Encrypted: encrypted})
		if err != nil {
			t.Fatal(err)
		}
		kr.unlock(pod.ID, make([]byte, 32))

		// An edit that arrives while another one is being worked out.
		first := true
		_, err = st.EditPodBashApprovalPolicy(ctx, pod.ID, func(cur *model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error) {
			if first {
				first = false
				if _, err := st.EditPodBashApprovalPolicy(ctx, pod.ID, addRule("between")); err != nil {
					t.Fatal(err)
				}
			}
			return addRule("outer")(cur)
		})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := st.EditPodBashApprovalPolicy(ctx, pod.ID, addRule(fmt.Sprint("r", i))); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		got, _ := st.GetPod(ctx, pod.ID)
		seen := map[string]int{}
		for _, r := range got.BashApprovalPolicy.Rules {
			seen[r.Pattern]++
		}
		for _, want := range []string{"between", "outer", "r0", "r1", "r2", "r3"} {
			if seen[want] != 1 {
				t.Errorf("encrypted=%v: rule %q stored %d times", encrypted, want, seen[want])
			}
		}
		if _, err := st.EditPodBashApprovalPolicy(ctx, pod.ID, func(*model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error) {
			return model.PodBashApprovalPolicy{}, errors.New("no")
		}); err == nil || err.Error() != "no" {
			t.Errorf("refused edit: %v", err)
		}
		if _, err := st.EditPodBashApprovalPolicy(ctx, "none", addRule("x")); !errors.Is(err, ErrNotFound) {
			t.Errorf("missing Pod: %v", err)
		}
	}
}

// A Pod read while locked hides its policy, and saving that Pod after it is
// unlocked must not erase the policy.
func TestHiddenBashApprovalPolicySurvivesUpdatePod(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	kr := &staticKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)
	pod, err := st.CreatePod(ctx, model.Pod{ID: "p", OwnerUserID: "u", Slug: "p", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetPod(ctx, pod.ID); got.BashApprovalPolicyUnread {
		t.Error("a locked Pod without a policy claims to hide one")
	}
	key := make([]byte, 32)
	kr.unlock(pod.ID, key)
	if _, err := st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}); err != nil {
		t.Fatal(err)
	}
	kr.lock(pod.ID)
	locked, err := st.GetPod(ctx, pod.ID)
	if err != nil || locked.BashApprovalPolicy != nil || !locked.BashApprovalPolicyUnread {
		t.Fatalf("locked Pod: policy %+v, unread %v, %v", locked.BashApprovalPolicy, locked.BashApprovalPolicyUnread, err)
	}
	if _, err := st.EditPodBashApprovalPolicy(ctx, pod.ID, addRule("x")); !errors.Is(err, model.ErrPodLocked) {
		t.Errorf("edit while locked: %v", err)
	}
	kr.unlock(pod.ID, make([]byte, 32))
	saved, err := st.UpdatePod(ctx, locked)
	if err != nil {
		t.Fatal(err)
	}
	if saved.BashApprovalPolicy == nil || saved.BashApprovalPolicy.Mode != model.BashApprovalModeAll {
		t.Errorf("policy after the update: %+v", saved.BashApprovalPolicy)
	}
}
