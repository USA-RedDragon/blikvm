package web

import (
	"os/exec"
	"testing"
)

// TestUIJS runs the page state tests in testdata/ui_test.js and
// testdata/mobile_test.js with node, when node is installed.
func TestUIJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	out, err := exec.CommandContext(t.Context(), node, "--test", "testdata/ui_test.js", "testdata/mobile_test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
