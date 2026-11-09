package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"sync"
	"time"
)

// Session is a logged in browser.
type Session struct {
	User    string
	CSRF    string
	Created time.Time
	seen    time.Time
	cred    [32]byte
}

// CredMatches reports whether cred is the credential the session was
// created with. The credential changes when the password changes.
func (sess *Session) CredMatches(cred string) bool {
	h := sha256.Sum256([]byte(cred))
	return cred != "" && subtle.ConstantTimeCompare(h[:], sess.cred[:]) == 1
}

// Sessions keeps sessions in memory, and in a file after Persist.
type Sessions struct {
	idle, max time.Duration
	now       func() time.Time

	mu    sync.Mutex
	m     map[[32]byte]*Session
	path  string
	dirty bool
}

// changedLocked marks the store changed and saves it. Save errors leave
// it dirty for the next Flush.
func (s *Sessions) changedLocked() {
	s.dirty = true
	_ = s.saveLocked()
}

// NewSessions returns a store with the given idle and absolute lifetimes.
func NewSessions(idle, maxAge time.Duration) *Sessions {
	return &Sessions{idle: idle, max: maxAge, now: time.Now, m: map[[32]byte]*Session{}}
}

func randToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func key(token string) [32]byte { return sha256.Sum256([]byte(token)) }

// Create starts a session bound to the user's current credential and
// returns its secret token.
func (s *Sessions) Create(user, cred string) (string, *Session) {
	tok := randToken()
	now := s.now()
	sess := &Session{User: user, CSRF: randToken(), Created: now, seen: now, cred: sha256.Sum256([]byte(cred))}
	s.mu.Lock()
	s.m[key(tok)] = sess
	s.changedLocked()
	s.mu.Unlock()
	return tok, sess
}

// onClock gives the wall clock times of a session loaded from the file a
// monotonic reading taken at now, so a later step of the wall clock does
// not change how old the session looks.
func (sess *Session) onClock(now time.Time) {
	if now.Round(0) == now { //nolint:staticcheck // == also compares the monotonic reading, which Round(0) strips; Equal does not
		return
	}
	sess.Created = now.Add(sess.Created.Sub(now))
	sess.seen = now.Add(sess.seen.Sub(now))
}

func (s *Sessions) expired(sess *Session, now time.Time) bool {
	return now.Sub(sess.seen) > s.idle || now.Sub(sess.Created) > s.max
}

// Get returns the live session for token and refreshes its idle timer.
func (s *Sessions) Get(token string) (*Session, bool) {
	if token == "" {
		return nil, false
	}
	k := key(token)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[k]
	if !ok {
		return nil, false
	}
	if s.expired(sess, now) {
		delete(s.m, k)
		s.changedLocked()
		return nil, false
	}
	sess.seen = now
	s.dirty = true
	return sess, true
}

// Delete ends the session for token.
func (s *Sessions) Delete(token string) {
	s.mu.Lock()
	if _, ok := s.m[key(token)]; ok {
		delete(s.m, key(token))
		s.changedLocked()
	}
	s.mu.Unlock()
}

// DeleteUser ends every session of user.
func (s *Sessions) DeleteUser(user string) {
	s.mu.Lock()
	for k, v := range s.m {
		if v.User == user {
			delete(s.m, k)
			s.dirty = true
		}
	}
	if s.dirty {
		s.changedLocked()
	}
	s.mu.Unlock()
}

// Sweep removes expired sessions.
func (s *Sessions) Sweep() {
	now := s.now()
	s.mu.Lock()
	for k, v := range s.m {
		if s.expired(v, now) {
			delete(s.m, k)
			s.dirty = true
		}
	}
	if s.dirty {
		s.changedLocked()
	}
	s.mu.Unlock()
}

// Len returns the number of stored sessions.
func (s *Sessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// CheckCSRF reports whether token matches the session's CSRF token.
func (sess *Session) CheckCSRF(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRF)) == 1
}
