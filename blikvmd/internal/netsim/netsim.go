// Package netsim runs a test inside a new user and network namespace whose
// loopback interface is shaped with netem, so real TCP and UDP traffic
// sees a link with a given rate, delay and queue. It needs unshare(1),
// ip(8) and tc(8) and unprivileged user namespaces; tests skip without
// them.
package netsim

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

const envInside = "BLIKVMD_NETSIM_INSIDE"

// Enter reports whether the test runs inside the namespace. Outside, it
// runs the test again inside one, logs its output, fails if it failed,
// and returns false; the caller then returns.
func Enter(t *testing.T) bool {
	t.Helper()
	if os.Getenv(envInside) == "1" {
		if out, err := exec.CommandContext(t.Context(), "ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
			t.Fatalf("ip link: %v %s", err, out)
		}
		return true
	}
	for _, tool := range []string{"unshare", "ip", "tc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	if err := exec.CommandContext(t.Context(), "unshare", "-rn", "true").Run(); err != nil {
		t.Skipf("no unprivileged network namespace: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "unshare", "-rn", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1") //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(), envInside+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	t.Log("\n" + out.String())
	if err != nil {
		t.Fatalf("test in network namespace: %v", err)
	}
	return false
}

// Link is the shape of the loopback interface. Every packet passes the
// netem queue once, so the one-way delay is Delay and the rate is shared
// by both directions.
type Link struct {
	RateBps int
	DelayMs int
	// LimitPackets is the netem queue length.
	LimitPackets int
}

// Shape applies l to the loopback interface (add the first time, then
// change).
func Shape(t testing.TB, l Link, first bool) {
	t.Helper()
	op := "change"
	if first {
		op = "add"
	}
	args := []string{"qdisc", op, "dev", "lo", "root", "netem", "delay", fmt.Sprintf("%dms", l.DelayMs),
		"rate", fmt.Sprintf("%dbit", l.RateBps), "limit", fmt.Sprint(l.LimitPackets)}
	if out, err := exec.CommandContext(t.Context(), "tc", args...).CombinedOutput(); err != nil {
		t.Fatalf("tc %v: %v %s", args, err, out)
	}
}
