package tlscert

import (
	"crypto/x509"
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
