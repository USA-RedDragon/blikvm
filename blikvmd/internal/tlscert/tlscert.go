// Package tlscert loads the HTTPS certificate, creates a self-signed one,
// and swaps in a certificate the owner uploads.
package tlscert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// Certificate sources.
const (
	SourceConfig     = "config"
	SourceCustom     = "custom"
	SourceSelfSigned = "self-signed"
)

// MaxPEM is the largest certificate or key file accepted.
const MaxPEM = 64 << 10

// ErrFromConfig is returned when the configuration file names the certificate.
var ErrFromConfig = errors.New("the certificate is set in the configuration (tls.cert and tls.key); change it there")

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

// Store holds the certificate the HTTPS server uses.
type Store struct {
	mu            sync.Mutex
	cur           atomic.Pointer[active]
	dir, hostname string
	ips           func() []string
	// CustomError is set when an uploaded certificate exists but cannot be
	// loaded, for example after a power loss between writing the key and
	// the certificate. The self-signed certificate is used instead.
	CustomError error
}

type active struct {
	cert   tls.Certificate
	source string
}

// Open loads the certificate. certFile and keyFile from the configuration
// win; otherwise an uploaded certificate in dir/custom; otherwise the
// self-signed one in dir. It reports whether it created the self-signed
// one; ips gives the addresses for a new one.
func Open(certFile, keyFile, dir, hostname string, ips func() []string) (*Store, bool, error) {
	s := &Store{dir: dir, hostname: hostname, ips: ips}
	if certFile != "" {
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		s.cur.Store(&active{c, SourceConfig})
		return s, false, err
	}
	if c, err := tls.LoadX509KeyPair(s.path("custom/cert.pem"), s.path("custom/key.pem")); err == nil {
		s.cur.Store(&active{c, SourceCustom})
		return s, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		s.CustomError = fmt.Errorf("the uploaded certificate in %s is unusable, using the self-signed one: %w", s.path("custom"), err)
	}
	created, err := s.useSelfSigned()
	return s, created, err
}

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// useSelfSigned loads dir/cert.pem and dir/key.pem. If a file is missing
// or the pair does not load, for example files left empty by a power
// loss, it creates a new ECDSA P-256 pair valid for ten years. A file it
// cannot read is an error.
func (s *Store) useSelfSigned() (bool, error) {
	c, err := tls.LoadX509KeyPair(s.path("cert.pem"), s.path("key.pem"))
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	created := err != nil
	if created {
		if c, err = s.generate(); err != nil {
			return false, err
		}
	}
	s.cur.Store(&active{c, SourceSelfSigned})
	return created, nil
}

func (s *Store) generate() (tls.Certificate, error) {
	host := s.hostname
	if host == "" {
		host = "blikvm"
	}
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: host, Organization: []string{"blikvmd self-signed"}},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().AddDate(10, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{host, host + ".local", "localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	if s.ips != nil {
		for _, a := range s.ips() {
			if ip := net.ParseIP(a); ip != nil {
				tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
	if err := s.write("", certPEM, keyPEM); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

// write saves a pair in dir/sub, key first, each file atomically.
func (s *Store) write(sub string, certPEM, keyPEM []byte) error {
	if err := os.MkdirAll(s.path(sub), 0o700); err != nil {
		return err
	}
	if err := sysconf.WriteFile(s.path(sub+"key.pem"), keyPEM, 0o600, -1, -1); err != nil {
		return err
	}
	return sysconf.WriteFile(s.path(sub+"cert.pem"), certPEM, 0o644, -1, -1)
}

// GetCertificate is for tls.Config.GetCertificate.
func (s *Store) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return &s.cur.Load().cert, nil
}

// Info describes the certificate in use.
func (s *Store) Info() Info {
	a := s.cur.Load()
	inf := describe(a.cert, time.Now())
	inf.Source = a.source
	return inf
}

func describe(c tls.Certificate, now time.Time) Info {
	var inf Info
	if len(c.Certificate) > 0 {
		sum := sha256.Sum256(c.Certificate[0])
		inf.SHA256 = hex.EncodeToString(sum[:])
	}
	l := c.Leaf
	if l == nil {
		return inf
	}
	inf.Subject, inf.Issuer, inf.DNSNames = l.Subject.String(), l.Issuer.String(), l.DNSNames
	for _, ip := range l.IPAddresses {
		inf.IPs = append(inf.IPs, ip.String())
	}
	inf.NotBefore, inf.NotAfter = l.NotBefore, l.NotAfter
	if l.NotAfter.Sub(now) < 30*24*time.Hour {
		inf.Warnings = append(inf.Warnings, "the certificate expires in less than 30 days")
	}
	if inf.Subject == inf.Issuer {
		inf.Warnings = append(inf.Warnings, "the certificate is self-signed; browsers will warn unless you trust it")
	}
	return inf
}

// Validate checks a PEM certificate chain and private key for use as the
// HTTPS certificate: the key must match, the certificate must not have
// expired, and its extended key usage, if any, must allow TLS servers.
func Validate(certPEM, keyPEM []byte, now time.Time) (tls.Certificate, error) {
	if len(certPEM) == 0 || len(keyPEM) == 0 || len(certPEM) > MaxPEM || len(keyPEM) > MaxPEM {
		return tls.Certificate{}, errors.New("the certificate and key must be PEM files of at most 64 KiB")
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return c, fmt.Errorf("the certificate and key do not form a valid pair: %w", err)
	}
	if now.After(c.Leaf.NotAfter) {
		return c, fmt.Errorf("the certificate expired on %s", c.Leaf.NotAfter.Format(time.DateOnly))
	}
	if eku := c.Leaf.ExtKeyUsage; len(eku) > 0 && !slices.Contains(eku, x509.ExtKeyUsageServerAuth) && !slices.Contains(eku, x509.ExtKeyUsageAny) {
		return c, errors.New("the certificate is not for TLS servers (no serverAuth extended key usage)")
	}
	return c, nil
}

// SetCustom validates and installs an uploaded certificate and key. The
// files are written before the certificate is used, so a restart keeps it.
func (s *Store) SetCustom(certPEM, keyPEM []byte) (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Load().source == SourceConfig {
		return Info{}, ErrFromConfig
	}
	c, err := Validate(certPEM, keyPEM, time.Now())
	if err == nil {
		err = s.write("custom/", certPEM, keyPEM)
	}
	if err != nil {
		return Info{}, err
	}
	s.cur.Store(&active{c, SourceCustom})
	return s.Info(), nil
}

// ResetCustom removes an uploaded certificate and goes back to the
// self-signed one.
func (s *Store) ResetCustom() (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Load().source == SourceConfig {
		return Info{}, ErrFromConfig
	}
	if err := os.RemoveAll(s.path("custom")); err != nil {
		return Info{}, err
	}
	_, err := s.useSelfSigned()
	return s.Info(), err
}
