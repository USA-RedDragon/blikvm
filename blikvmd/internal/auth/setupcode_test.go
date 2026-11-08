package auth

import (
	"strings"
	"testing"
)

func TestSetupCode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		c := NewSetupCode()
		if len(c) != SetupCodeLen {
			t.Fatalf("format %q", c)
		}
		for _, r := range strings.ReplaceAll(c, "-", "") {
			if !strings.ContainsRune(SetupAlphabet, r) {
				t.Fatalf("%q has %q outside the alphabet", c, r)
			}
		}
		seen[c] = true
	}
	if len(seen) < 1900 {
		t.Fatalf("only %d distinct codes", len(seen))
	}
	for _, bad := range "0O1IL2Z5S8BUV" {
		if strings.ContainsRune(SetupAlphabet, bad) {
			t.Fatalf("alphabet has look-alike %q", bad)
		}
	}
}

func TestSetupCodeMatches(t *testing.T) {
	code := "K7RWD"
	for _, ok := range []string{"K7RWD", "k7rwd", "K7R-WD", " k7 rw d "} {
		if !SetupCodeMatches(ok, code) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "K7RW", "K7RWDD", "K7RWE"} {
		if SetupCodeMatches(bad, code) {
			t.Errorf("%q accepted", bad)
		}
	}
	if SetupCodeMatches("", "") {
		t.Error("empty code matched")
	}
}
