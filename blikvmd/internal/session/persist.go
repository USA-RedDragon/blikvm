package session

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
	"github.com/goccy/go-yaml"
)

// The session file holds the SHA-256 of each token, never the token.
type storedSession struct {
	User    string    `yaml:"user"`
	Created time.Time `yaml:"created"`
	Seen    time.Time `yaml:"seen"`
	Cred    string    `yaml:"cred"`
}

// Persist loads sessions from the YAML file path, dropping expired ones,
// and from then on saves the store there after every change. Call Flush
// to save idle timers that changed since the last save. On an error the
// store starts empty and still saves to path.
func (s *Store) Persist(path string) error {
	s.mu.Lock()
	s.path = path
	s.mu.Unlock()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored map[string]storedSession
	if err := sysconf.DecodeYAML(b, &stored); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	s.load(stored)
	return nil
}

func (s *Store) load(stored map[string]storedSession) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range stored {
		var kb, cb [32]byte
		if n, err := hex.Decode(kb[:], []byte(k)); err != nil || n != 32 {
			continue
		}
		if n, err := hex.Decode(cb[:], []byte(v.Cred)); err != nil || n != 32 {
			continue
		}
		sess := &Session{User: v.User, Created: v.Created, seen: v.Seen, cred: cb}
		sess.onClock(now)
		if !auth.ValidUser(sess.User) || s.expired(sess, now) {
			continue
		}
		s.m[kb] = sess
	}
}

// Flush saves the store if anything changed since the last save.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	out := make(map[string]storedSession, len(s.m))
	for k, v := range s.m {
		out[hex.EncodeToString(k[:])] = storedSession{User: v.User, Created: v.Created, Seen: v.seen, Cred: hex.EncodeToString(v.cred[:])}
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, b); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
