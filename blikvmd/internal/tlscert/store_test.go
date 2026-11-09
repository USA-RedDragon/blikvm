package tlscert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type certOpt func(*x509.Certificate)

func mkCert(t *testing.T, opts ...certOpt) ([]byte, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "kvm.example.org"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"kvm.example.org"},
	}
	for _, o := range opts {
		o(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
}

func TestValidate(t *testing.T) {
	c, k := mkCert(t)
	if _, inf, err := Validate(c, k, time.Now()); err != nil || inf.Subject != "CN=kvm.example.org" || inf.SHA256 == "" {
		t.Fatal(inf, err)
	}
	_, k2 := mkCert(t)
	if _, _, err := Validate(c, k2, time.Now()); err == nil {
		t.Error("mismatched key accepted")
	}
	cases := map[string]certOpt{
		"expired": func(x *x509.Certificate) {
			x.NotBefore = time.Now().Add(-48 * time.Hour)
			x.NotAfter = time.Now().Add(-time.Hour)
		},
		"future": func(x *x509.Certificate) {
			x.NotBefore = time.Now().Add(72 * time.Hour)
			x.NotAfter = time.Now().Add(96 * time.Hour)
		},
		"client only": func(x *x509.Certificate) { x.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"ca": func(x *x509.Certificate) {
			x.IsCA, x.BasicConstraintsValid, x.DNSNames, x.KeyUsage = true, true, nil, x509.KeyUsageCertSign
		},
	}
	for name, o := range cases {
		c, k := mkCert(t, o)
		if _, _, err := Validate(c, k, time.Now()); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, _, err := Validate([]byte("junk"), k, time.Now()); err == nil {
		t.Error("junk accepted")
	}
	rk, _ := rsa.GenerateKey(rand.Reader, 1024)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"x"}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rk.PublicKey, rk)
	if _, _, err := Validate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rk)}), time.Now()); err == nil {
		t.Error("1024-bit RSA accepted")
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s, created, err := Open("", "", dir, "kvm", nil)
	if err != nil || !created || s.Info().Source != SourceSelfSigned {
		t.Fatal(err, created)
	}
	self := Fingerprint(s.Current())
	c, k := mkCert(t)
	inf, err := s.SetCustom(c, k)
	if err != nil || inf.Source != SourceCustom {
		t.Fatal(inf, err)
	}
	got, _ := s.GetCertificate(nil)
	if Fingerprint(*got) == self {
		t.Fatal("certificate not swapped")
	}
	if st, _ := os.Stat(filepath.Join(dir, "custom", "key.pem")); st.Mode().Perm() != 0o600 {
		t.Error("key mode")
	}
	s2, _, err := Open("", "", dir, "kvm", nil)
	if err != nil || s2.Info().Source != SourceCustom {
		t.Fatal("custom certificate not loaded after a restart", err)
	}
	_, k2 := mkCert(t)
	mustWrite(t, filepath.Join(dir, "custom", "key.pem"), k2, 0o600)
	if s4, _, err := Open("", "", dir, "kvm", nil); err != nil || s4.Info().Source != SourceSelfSigned || s4.CustomError == nil {
		t.Fatalf("a torn custom pair must fall back to self-signed: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "custom", "key.pem"), k, 0o600)
	if _, err := s.SetCustom([]byte("x"), k); err == nil {
		t.Error("bad upload accepted")
	}
	if inf, err := s.ResetCustom(); err != nil || inf.Source != SourceSelfSigned || inf.SHA256 != self {
		t.Fatal(inf, err)
	}
	cf, kf := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	mustWrite(t, cf, c, 0o644)
	mustWrite(t, kf, k, 0o600)
	s3, _, err := Open(cf, kf, dir, "kvm", nil)
	if err != nil || s3.Info().Source != SourceConfig {
		t.Fatal(err)
	}
	if _, err := s3.SetCustom(c, k); !errors.Is(err, ErrFromConfig) {
		t.Error("config certificate replaced")
	}
}

func mustWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}
