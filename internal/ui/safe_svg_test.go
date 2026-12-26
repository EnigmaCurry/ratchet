package ui

import "testing"

// A bot's drawings and diagrams cannot run script in the page.
func TestSafeSVGUnitTests(t *testing.T) {
	runWebNodeTest(t, "safe-svg.test.mjs")
}

func TestMermaidFrameUnitTests(t *testing.T) {
	runWebNodeTest(t, "mermaid-frame.test.mjs")
}
