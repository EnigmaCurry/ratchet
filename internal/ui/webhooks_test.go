package ui

import (
	"os/exec"
	"testing"
)

// TestWebhooksNodeTests runs web/webhooks.test.mjs: what the page does with a new webhook.
func TestWebhooksNodeTests(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/webhooks.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/webhooks.test.mjs failed: %v\n%s", err, out)
	}
}

// TestPodStatusNodeTests runs web/pod-status.test.mjs: a Pod whose sandbox does not answer.
func TestPodStatusNodeTests(t *testing.T) {
	runWebNodeTest(t, "pod-status.test.mjs")
}

// TestStepsNodeTests runs web/steps.test.mjs: how the steps of a turn ended.
func TestStepsNodeTests(t *testing.T) {
	runWebNodeTest(t, "steps.test.mjs")
}
