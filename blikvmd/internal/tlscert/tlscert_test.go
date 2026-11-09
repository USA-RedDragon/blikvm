package tlscert

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
)

func TestSelfSigned(t *testing.T) {
	dir := t.TempDir()
	c, created, err := Load("", "", dir, "kvm", func() []string { return []string{"192.0.2.5"} })
	if err != nil || !created {
		t.Fatal(err, created)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := leaf.VerifyHostname("192.0.2.5"); err != nil {
		t.Fatal(err)
	}
	if err := leaf.VerifyHostname("kvm"); err != nil {
		t.Fatal(err)
	}
	c2, created, err := Load("", "", dir, "kvm", func() []string { t.Fatal("addresses asked for an existing pair"); return nil })
	if err != nil || created || Fingerprint(c2) != Fingerprint(c) {
		t.Fatal("certificate not reused")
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
	if _, created, err := Load("", "", dir, "kvm", nil); err != nil || created {
		t.Fatalf("the new pair was not kept: created %v, %v", created, err)
	}
}

func TestUnreadableSelfSignedIsKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	dir := t.TempDir()
	if _, _, err := Load("", "", dir, "kvm", nil); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "key.pem")
	if err := os.Chmod(key, 0); err != nil {
		t.Fatal(err)
	}
	if _, created, err := Load("", "", dir, "kvm", nil); err == nil || created {
		t.Fatalf("an unreadable key was replaced: created %v, %v", created, err)
	}
}
