package auth

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// The session file holds the SHA-256 of each token, never the token.
type storedSession struct {
	User    string    `json:"user"`
	CSRF    string    `json:"csrf"`
	Created time.Time `json:"created"`
	Seen    time.Time `json:"seen"`
	Cred    string    `json:"cred"`
}

// Persist loads sessions from path, dropping expired ones, and from then
// on saves the store there after every change. Call Flush to save idle
// timers that changed since the last save.
func (s *Sessions) Persist(path string) error {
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
	if err := json.Unmarshal(b, &stored); err != nil {
		return err
	}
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
		sess := &Session{User: v.User, CSRF: v.CSRF, Created: v.Created, seen: v.Seen, cred: cb}
		sess.onClock(now)
		if !ValidUser(sess.User) || sess.CSRF == "" || s.expired(sess, now) {
			continue
		}
		s.m[kb] = sess
	}
	return nil
}

// Flush saves the store if anything changed since the last save.
func (s *Sessions) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	return s.saveLocked()
}

func (s *Sessions) saveLocked() error {
	if s.path == "" {
		return nil
	}
	out := make(map[string]storedSession, len(s.m))
	for k, v := range s.m {
		out[hex.EncodeToString(k[:])] = storedSession{User: v.User, CSRF: v.CSRF, Created: v.Created, Seen: v.seen, Cred: hex.EncodeToString(v.cred[:])}
	}
	b, err := json.Marshal(out)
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
