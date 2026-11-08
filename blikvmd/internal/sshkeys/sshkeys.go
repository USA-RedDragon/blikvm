// Package sshkeys parses, lists and edits an OpenSSH authorized_keys file.
package sshkeys

import (
	"bufio"
	"bytes"
	"crypto/rsa"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// MaxKeys is the most keys one file may hold.
const MaxKeys = 32

// Key is one authorized key.
type Key struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
	Comment     string `json:"comment"`
	Bits        int    `json:"bits,omitempty"`
	line        string
}

var allowed = map[string]bool{
	ssh.KeyAlgoED25519:    true,
	ssh.KeyAlgoECDSA256:   true,
	ssh.KeyAlgoECDSA384:   true,
	ssh.KeyAlgoECDSA521:   true,
	ssh.KeyAlgoSKED25519:  true,
	ssh.KeyAlgoSKECDSA256: true,
	ssh.KeyAlgoRSA:        true,
}

// ErrOptions is returned for a key line with options such as command="...".
var ErrOptions = errors.New("key options (such as command= or from=) are not supported; paste the key alone")

func cleanComment(c string) string {
	c = strings.TrimSpace(c)
	var b strings.Builder
	for _, r := range c {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	c = b.String()
	if len(c) > 100 {
		c = c[:100]
		for len(c) > 0 && !utf8.ValidString(c) {
			c = c[:len(c)-1]
		}
	}
	return c
}

// Parse parses one public key line in authorized_keys or .pub format.
func Parse(line string) (Key, error) {
	line = strings.TrimSpace(line)
	if line == "" || len(line) > 16<<10 {
		return Key{}, errors.New("empty or too long key")
	}
	pub, comment, opts, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return Key{}, errors.New("not an SSH public key")
	}
	if len(opts) > 0 {
		return Key{}, ErrOptions
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return Key{}, errors.New("only one key at a time")
	}
	t := pub.Type()
	if !allowed[t] {
		return Key{}, fmt.Errorf("key type %s is not accepted", t)
	}
	k := Key{Type: t, Fingerprint: ssh.FingerprintSHA256(pub), Comment: cleanComment(comment)}
	if t == ssh.KeyAlgoRSA {
		cpk, ok := pub.(ssh.CryptoPublicKey)
		if !ok {
			return Key{}, errors.New("unreadable RSA key")
		}
		rk, ok := cpk.CryptoPublicKey().(*rsa.PublicKey)
		if !ok {
			return Key{}, errors.New("unreadable RSA key")
		}
		k.Bits = rk.N.BitLen()
		if k.Bits < 2048 {
			return Key{}, fmt.Errorf("RSA keys need at least 2048 bits, this one has %d", k.Bits)
		}
	}
	k.line = strings.TrimSpace(string(bytes.TrimSpace(ssh.MarshalAuthorizedKey(pub))))
	if k.Comment != "" {
		k.line += " " + k.Comment
	}
	return k, nil
}

// Read reads a file. Lines that do not parse are dropped and reported in bad.
func Read(path string) (keys []Key, bad int, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	keys, bad = ParseAll(b)
	return keys, bad, nil
}

// ParseAll parses every line of an authorized_keys file, skipping blank
// lines and comments. Duplicates are dropped.
func ParseAll(b []byte) (keys []Key, bad int) {
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		k, err := Parse(l)
		if err != nil {
			bad++
			continue
		}
		if !seen[k.Fingerprint] {
			seen[k.Fingerprint] = true
			keys = append(keys, k)
		}
	}
	return keys, bad
}

// Format returns the file content for keys.
func Format(keys []Key) []byte {
	var b bytes.Buffer
	b.WriteString("# Managed by blikvmd (Settings > SSH keys). Edits here are kept but reformatted.\n")
	for _, k := range keys {
		b.WriteString(k.line)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// Add returns keys with k added. Adding a key that is already there is an error.
func Add(keys []Key, k Key) ([]Key, error) {
	for _, o := range keys {
		if o.Fingerprint == k.Fingerprint {
			return keys, errors.New("this key is already authorized")
		}
	}
	if len(keys) >= MaxKeys {
		return keys, fmt.Errorf("at most %d keys", MaxKeys)
	}
	return append(append([]Key(nil), keys...), k), nil
}

// Remove returns keys without the key with fingerprint fp.
func Remove(keys []Key, fp string) ([]Key, error) {
	out := make([]Key, 0, len(keys))
	for _, k := range keys {
		if k.Fingerprint != fp {
			out = append(out, k)
		}
	}
	if len(out) == len(keys) {
		return keys, errors.New("no key with that fingerprint")
	}
	return out, nil
}
