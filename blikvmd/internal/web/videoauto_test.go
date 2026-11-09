package web

import (
	"os/exec"
	"testing"
)

// TestVideoAutoJS runs the simulation of the automatic video choice in
// testdata/videoauto_test.js with node, when node is installed.
func TestVideoAutoJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	out, err := exec.CommandContext(t.Context(), node, "--test", "testdata/videoauto_test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("\n%s", out)
}
