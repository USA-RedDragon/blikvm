package sshkeys

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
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
	text := Format(keys)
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
