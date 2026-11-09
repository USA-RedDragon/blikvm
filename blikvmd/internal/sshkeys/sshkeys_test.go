package sshkeys

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func edLine(t *testing.T, comment string) string {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " " + comment
}

func rsaLine(t *testing.T, bits int) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(&k.PublicKey)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func TestParse(t *testing.T) {
	l := edLine(t, "me@laptop")
	k, err := Parse("  " + l + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if k.Type != "ssh-ed25519" || k.Comment != "me@laptop" || !strings.HasPrefix(k.Fingerprint, "SHA256:") || k.line != l {
		t.Fatalf("%+v", k)
	}
	if k, err := Parse(rsaLine(t, 2048)); err != nil || k.Bits != 2048 {
		t.Fatal(k, err)
	}
	if _, err := Parse(rsaLine(t, 1024)); err == nil {
		t.Error("1024-bit RSA accepted")
	}
	for _, bad := range []string{"", "hello", "ssh-ed25519 AAAA", `command="/bin/sh" ` + l, `from="*" ` + l, l + "\n" + l} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	k, err = Parse(edLine(t, "evil\x1b[31m\x07 comment"))
	if err != nil || k.Comment != "evil[31m comment" {
		t.Fatalf("%q %v", k.Comment, err)
	}
	if k, _ := Parse(edLine(t, strings.Repeat("é", 80))); len(k.Comment) > 100 {
		t.Errorf("comment %d bytes", len(k.Comment))
	}
}

func TestAddRemoveFormat(t *testing.T) {
	a, _ := Parse(edLine(t, "a"))
	b, _ := Parse(edLine(t, "b"))
	keys, err := Add(nil, a)
	if err != nil {
		t.Fatal(err)
	}
	if keys, err = Add(keys, b); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(keys, a); err == nil {
		t.Error("duplicate accepted")
	}
	text := Format(keys, nil)
	text = append(text, []byte("garbage line\n"+`command="x" `+a.line+"\n"+a.line+"\n")...)
	got, bad := ParseAll(text)
	if len(got) != 2 || bad != 2 {
		t.Fatalf("got %d keys, %d bad", len(got), bad)
	}
	if keys, err = Remove(got, a.Fingerprint); err != nil || len(keys) != 1 || keys[0].Fingerprint != b.Fingerprint {
		t.Fatal(keys, err)
	}
	if _, err := Remove(keys, "SHA256:nope"); err == nil {
		t.Error("removing an unknown key succeeded")
	}
	var many []Key
	for i := 0; i < MaxKeys; i++ {
		k, _ := Parse(edLine(t, ""))
		many, _ = Add(many, k)
	}
	if _, err := Add(many, a); err == nil {
		t.Error("more than MaxKeys accepted")
	}
}

func TestRewriteKeepsUnreadableLines(t *testing.T) {
	a, b, c := edLine(t, "a"), edLine(t, "b"), edLine(t, "c")
	restricted := `from="192.0.2.1" ` + a
	long := "ssh-ed25519 " + strings.Repeat("A", 70<<10)
	in := strings.Join([]string{b, restricted, long, c}, "\n") + "\n"
	keys, bad := ParseAll([]byte(in))
	if len(keys) != 2 || bad != 2 {
		t.Fatalf("%d keys, %d bad lines; want 2 and 2 (a line over 64 KiB must not hide the keys after it)", len(keys), bad)
	}
	p := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(p, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		keys, kept, err := ReadKept(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, Format(keys, kept), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := os.ReadFile(p)
	for _, l := range []string{restricted, long} {
		if !strings.Contains(string(out), keptPrefix+l+"\n") {
			t.Fatalf("rewrite lost or kept active the line %.40q...", l)
		}
	}
	if keys, bad := ParseAll(out); len(keys) != 2 || bad != 0 {
		t.Fatalf("after rewrite: %d keys, %d bad lines", len(keys), bad)
	}
}
