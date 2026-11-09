// Package tlscert loads the HTTPS certificate or creates a self-signed one.
package tlscert

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Load returns the certificate at certFile and keyFile. When both are empty
// it uses dir/cert.pem and dir/key.pem, creating a self-signed pair if they
// do not exist or cannot be loaded (for example files left empty by a
// power loss). ips is called only to create a pair and may be nil.
func Load(certFile, keyFile, dir, hostname string, ips func() []string) (tls.Certificate, bool, error) {
	if certFile != "" {
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		return c, false, err
	}
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	certPEM, cerr := os.ReadFile(certFile)
	keyPEM, kerr := os.ReadFile(keyFile)
	for _, err := range []error{cerr, kerr} {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return tls.Certificate{}, false, err
		}
	}
	if cerr == nil && kerr == nil {
		if c, err := tls.X509KeyPair(certPEM, keyPEM); err == nil {
			return c, false, nil
		}
	}
	var addrs []string
	if ips != nil {
		addrs = ips()
	}
	if err := Generate(certFile, keyFile, hostname, addrs); err != nil {
		return tls.Certificate{}, false, err
	}
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	return c, true, err
}

// Generate writes a self-signed ECDSA P-256 certificate valid for ten years.
func Generate(certFile, keyFile, hostname string, ips []string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	if hostname == "" {
		hostname = "blikvm"
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: hostname, Organization: []string{"blikvmd self-signed"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{hostname, hostname + ".local", "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(certFile), 0o700); err != nil {
		return err
	}
	if err := writeFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return writeFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// Fingerprint returns the SHA-256 fingerprint of the leaf certificate.
func Fingerprint(c tls.Certificate) string {
	if len(c.Certificate) == 0 {
		return ""
	}
	s := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(s[:])
}

// Certificate sources.
const (
	SourceConfig     = "config"
	SourceCustom     = "custom"
	SourceSelfSigned = "self-signed"
)

// Info describes the certificate in use.
type Info struct {
	Source    string    `json:"source"`
	Subject   string    `json:"subject"`
	Issuer    string    `json:"issuer"`
	DNSNames  []string  `json:"dns_names,omitempty"`
	IPs       []string  `json:"ips,omitempty"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
	SHA256    string    `json:"sha256"`
	Warnings  []string  `json:"warnings,omitempty"`
}

// Store holds the certificate the HTTPS server uses and swaps it when the
// owner uploads a new one.
type Store struct {
	mu       sync.Mutex
	cur      atomic.Pointer[tls.Certificate]
	source   string
	dir      string
	hostname string
	ips      func() []string
	// CustomError is set when an uploaded certificate exists but cannot be
	// loaded, for example after a power loss between writing the key and
	// the certificate. The self-signed certificate is used instead.
	CustomError error
}

// MaxPEM is the largest certificate or key file accepted.
const MaxPEM = 64 << 10

// Open loads the certificate. certFile and keyFile from the configuration
// win; otherwise an uploaded certificate in dir/custom; otherwise the
// self-signed one in dir, created when missing.
func Open(certFile, keyFile, dir, hostname string, ips func() []string) (*Store, bool, error) {
	s := &Store{dir: dir, hostname: hostname, ips: ips}
	if certFile != "" {
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, false, err
		}
		s.set(c, SourceConfig)
		return s, false, nil
	}
	if c, err := tls.LoadX509KeyPair(s.customCert(), s.customKey()); err == nil {
		s.set(c, SourceCustom)
		return s, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		s.CustomError = fmt.Errorf("the uploaded certificate in %s is unusable, using the self-signed one: %w", filepath.Join(dir, "custom"), err)
	}
	c, created, err := Load("", "", dir, hostname, ips)
	if err != nil {
		return nil, false, err
	}
	s.set(c, SourceSelfSigned)
	return s, created, nil
}

func (s *Store) customCert() string { return filepath.Join(s.dir, "custom", "cert.pem") }
func (s *Store) customKey() string  { return filepath.Join(s.dir, "custom", "key.pem") }

func (s *Store) set(c tls.Certificate, source string) {
	if c.Leaf == nil && len(c.Certificate) > 0 {
		c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	}
	s.cur.Store(&c)
	s.source = source
}

// GetCertificate is for tls.Config.GetCertificate.
func (s *Store) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cur.Load(), nil
}

// Current returns the certificate in use.
func (s *Store) Current() tls.Certificate { return *s.cur.Load() }

// Info describes the certificate in use.
func (s *Store) Info() Info {
	s.mu.Lock()
	src := s.source
	s.mu.Unlock()
	c := s.cur.Load()
	inf := describe(c.Leaf, time.Now())
	inf.Source = src
	inf.SHA256 = Fingerprint(*c)
	return inf
}

func describe(l *x509.Certificate, now time.Time) Info {
	var inf Info
	if l == nil {
		return inf
	}
	inf.Subject, inf.Issuer = l.Subject.String(), l.Issuer.String()
	inf.DNSNames = l.DNSNames
	for _, ip := range l.IPAddresses {
		inf.IPs = append(inf.IPs, ip.String())
	}
	inf.NotBefore, inf.NotAfter = l.NotBefore, l.NotAfter
	if l.NotAfter.Sub(now) < 30*24*time.Hour {
		inf.Warnings = append(inf.Warnings, "the certificate expires in less than 30 days")
	}
	if l.Subject.String() == l.Issuer.String() {
		inf.Warnings = append(inf.Warnings, "the certificate is self-signed; browsers will warn unless you trust it")
	}
	return inf
}

// Validate checks a PEM certificate chain and private key for use as the
// HTTPS certificate and returns the pair.
func Validate(certPEM, keyPEM []byte, now time.Time) (tls.Certificate, Info, error) {
	if len(certPEM) == 0 || len(keyPEM) == 0 || len(certPEM) > MaxPEM || len(keyPEM) > MaxPEM {
		return tls.Certificate{}, Info{}, errors.New("the certificate and key must be PEM files of at most 64 KiB")
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, Info{}, fmt.Errorf("the certificate and key do not form a valid pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return tls.Certificate{}, Info{}, fmt.Errorf("the certificate cannot be parsed: %w", err)
	}
	c.Leaf = leaf
	for i, der := range c.Certificate[1:] {
		if _, err := x509.ParseCertificate(der); err != nil {
			return tls.Certificate{}, Info{}, fmt.Errorf("chain certificate %d cannot be parsed: %w", i+2, err)
		}
	}
	if now.After(leaf.NotAfter) {
		return tls.Certificate{}, Info{}, fmt.Errorf("the certificate expired on %s", leaf.NotAfter.Format(time.DateOnly))
	}
	if now.Add(24 * time.Hour).Before(leaf.NotBefore) {
		return tls.Certificate{}, Info{}, fmt.Errorf("the certificate is not valid before %s", leaf.NotBefore.Format(time.DateOnly))
	}
	if leaf.IsCA && len(leaf.DNSNames) == 0 && len(leaf.IPAddresses) == 0 {
		return tls.Certificate{}, Info{}, errors.New("this is a CA certificate, not a server certificate")
	}
	if len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return tls.Certificate{}, Info{}, errors.New("the certificate is not for TLS servers (no serverAuth extended key usage)")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&(x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment) == 0 {
		return tls.Certificate{}, Info{}, errors.New("the certificate key usage allows neither digital signatures nor key encipherment")
	}
	switch k := leaf.PublicKey.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return tls.Certificate{}, Info{}, errors.New("RSA keys need at least 2048 bits")
		}
	case *ecdsa.PublicKey, ed25519.PublicKey:
	default:
		return tls.Certificate{}, Info{}, errors.New("unsupported key type")
	}
	inf := describe(leaf, now)
	inf.SHA256 = Fingerprint(c)
	return c, inf, nil
}

// ErrFromConfig is returned when the configuration file names the certificate.
var ErrFromConfig = errors.New("the certificate is set in the configuration (tls.cert and tls.key); change it there")

// SetCustom validates and installs an uploaded certificate and key. The
// files are written before the certificate is used, so a restart keeps it.
func (s *Store) SetCustom(certPEM, keyPEM []byte) (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.source == SourceConfig {
		return Info{}, ErrFromConfig
	}
	c, inf, err := Validate(certPEM, keyPEM, time.Now())
	if err != nil {
		return Info{}, err
	}
	dir := filepath.Join(s.dir, "custom")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Info{}, err
	}
	if err := writeFile(s.customKey(), keyPEM, 0o600); err != nil {
		return Info{}, err
	}
	if err := writeFile(s.customCert(), certPEM, 0o644); err != nil {
		return Info{}, err
	}
	c.Leaf = nil
	s.set(c, SourceCustom)
	inf.Source = SourceCustom
	return inf, nil
}

// ResetCustom removes an uploaded certificate and goes back to the
// self-signed one.
func (s *Store) ResetCustom() (Info, error) {
	s.mu.Lock()
	if s.source == SourceConfig {
		s.mu.Unlock()
		return Info{}, ErrFromConfig
	}
	for _, p := range []string{s.customCert(), s.customKey()} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.mu.Unlock()
			return Info{}, err
		}
	}
	c, _, err := Load("", "", s.dir, s.hostname, s.ips)
	if err != nil {
		s.mu.Unlock()
		return Info{}, err
	}
	s.set(c, SourceSelfSigned)
	s.mu.Unlock()
	return s.Info(), nil
}

// writeFile replaces path with data through a synced temporary file, so a
// power loss leaves the old file or the new one, never a partial one.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
		if err == nil {
			err = tmp.Sync()
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), path)
		}
		if err == nil {
			err = syncDir(filepath.Dir(path))
		}
		return err
	}
	tmp.Close()
	return err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
