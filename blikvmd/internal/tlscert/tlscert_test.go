package tlscert

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSelfSigned(t *testing.T) {
	dir := t.TempDir()
	s, created, err := Open("", "", dir, "kvm", func() []string { return []string{"192.0.2.5"} })
	if err != nil || !created {
		t.Fatal(err, created)
	}
	c, _ := s.GetCertificate(nil)
	for _, h := range []string{"192.0.2.5", "127.0.0.1", "kvm", "kvm.local", "localhost"} {
		if err := c.Leaf.VerifyHostname(h); err != nil {
			t.Fatal(err)
		}
	}
	s2, created, err := Open("", "", dir, "kvm", func() []string { t.Fatal("addresses asked for an existing pair"); return nil })
	if err != nil || created || s2.Info().SHA256 != s.Info().SHA256 {
		t.Fatal("certificate not reused")
	}
	if fi, err := os.Stat(filepath.Join(dir, "key.pem")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("key mode", err)
	}
}

func TestTornSelfSignedIsReplaced(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"key.pem", "cert.pem"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, created, err := Open("", "", dir, "kvm", nil)
	if err != nil || !created {
		t.Fatalf("Open with empty self-signed files: created %v, %v", created, err)
	}
	if s.Info().Source != SourceSelfSigned {
		t.Fatal(s.Info().Source)
	}
	if _, created, err := Open("", "", dir, "kvm", nil); err != nil || created {
		t.Fatalf("the new pair was not kept: created %v, %v", created, err)
	}
}

func TestUnreadableSelfSignedIsKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	dir := t.TempDir()
	if _, _, err := Open("", "", dir, "kvm", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "key.pem"), 0); err != nil {
		t.Fatal(err)
	}
	if _, created, err := Open("", "", dir, "kvm", nil); err == nil || created {
		t.Fatalf("an unreadable key was replaced: created %v, %v", created, err)
	}
}
