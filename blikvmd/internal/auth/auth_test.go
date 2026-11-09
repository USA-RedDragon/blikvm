package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fast = Params{Memory: 1024, Time: 1, Threads: 1, KeyLen: 32, SaltLen: 16}

func TestHashVerify(t *testing.T) {
	h, err := Hash("correct horse", fast)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Fatalf("hash format %q", h)
	}
	if ok, err := Verify(h, "correct horse"); !ok || err != nil {
		t.Fatalf("verify good: %v %v", ok, err)
	}
	if ok, _ := Verify(h, "correct horsE"); ok {
		t.Fatal("verify bad password succeeded")
	}
	h2, _ := Hash("correct horse", fast)
	if h == h2 {
		t.Fatal("salt not random")
	}
	for _, bad := range []string{"", "$argon2i$v=19$m=1,t=1,p=1$AAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA", "$argon2id$v=19$m=x$a$b", h[:len(h)-30]} {
		if ok, err := Verify(bad, "x"); ok || err == nil {
			t.Errorf("Verify(%q) = %v, %v", bad, ok, err)
		}
	}
}

func TestDummy(t *testing.T) {
	d, err := Dummy(DefaultParams)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := Hash("x", DefaultParams)
	if d[:strings.LastIndex(d, "$")-22] != h[:strings.LastIndex(h, "$")-22] || len(d) != len(h) {
		t.Fatalf("dummy %q does not have the parameters and lengths of %q", d, h)
	}
	if ok, err := Verify(d, ""); ok || err != nil {
		t.Fatalf("Verify(dummy) = %v, %v", ok, err)
	}
	d2, _ := Dummy(DefaultParams)
	if d == d2 {
		t.Fatal("dummy not random")
	}
}

func TestDefaultParamsVerify(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	h, err := Hash("pw", DefaultParams)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := Verify(h, "pw"); !ok {
		t.Fatal("default params round trip failed")
	}
}

func TestPasswdFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "passwd")
	h, _ := Hash("a", fast)
	if err := SetPassword(p, "admin", h); err != nil {
		t.Fatal(err)
	}
	h2, _ := Hash("b", fast)
	if err := SetPassword(p, "ops", h2); err != nil {
		t.Fatal(err)
	}
	h3, _ := Hash("c", fast)
	if err := SetPassword(p, "admin", h3); err != nil {
		t.Fatal(err)
	}
	u, err := ReadUsers(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(u) != 2 || u["admin"] != h3 || u["ops"] != h2 {
		t.Fatalf("users %v", u)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if err := SetPassword(p, "bad:name", h); err == nil {
		t.Fatal("accepted bad user name")
	}
	os.WriteFile(p, []byte("admin:plaintext\n"), 0o600)
	if _, err := ReadUsers(p); err == nil {
		t.Fatal("accepted non-argon2id entry")
	}
}

func TestSessions(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(time.Hour, 3*time.Hour)
	s.now = func() time.Time { return now }
	tok, sess := s.Create("admin", "h")
	if len(tok) < 40 || sess.CSRF == "" || sess.CSRF == tok {
		t.Fatal("weak tokens")
	}
	if got, ok := s.Get(tok); !ok || got != sess {
		t.Fatal("get failed")
	}
	if _, ok := s.Get(tok + "x"); ok {
		t.Fatal("wrong token accepted")
	}
	if _, ok := s.Get(""); ok {
		t.Fatal("empty token accepted")
	}
	now = now.Add(50 * time.Minute)
	if _, ok := s.Get(tok); !ok {
		t.Fatal("expired too early")
	}
	now = now.Add(50 * time.Minute)
	if _, ok := s.Get(tok); !ok {
		t.Fatal("idle timer not refreshed")
	}
	now = now.Add(61 * time.Minute)
	if _, ok := s.Get(tok); ok {
		t.Fatal("idle session not expired")
	}
	tok, _ = s.Create("admin", "h")
	for i := 0; i < 4; i++ {
		now = now.Add(50 * time.Minute)
		s.Get(tok)
	}
	if _, ok := s.Get(tok); ok {
		t.Fatal("absolute lifetime not enforced")
	}
	tok, _ = s.Create("admin", "h")
	s.Delete(tok)
	if _, ok := s.Get(tok); ok {
		t.Fatal("deleted session alive")
	}
	tok, _ = s.Create("ops", "h")
	s.DeleteUser("ops")
	if _, ok := s.Get(tok); ok {
		t.Fatal("DeleteUser left session")
	}
	s.Create("a", "h")
	now = now.Add(2 * time.Hour)
	s.Sweep()
	if s.Len() != 0 {
		t.Fatalf("sweep left %d", s.Len())
	}
}

func TestCSRF(t *testing.T) {
	s := NewSessions(time.Hour, time.Hour)
	_, a := s.Create("x", "h")
	_, b := s.Create("x", "h")
	if !a.CredMatches("h") || a.CredMatches("other") || a.CredMatches("") {
		t.Fatal("cred binding")
	}
	if !a.CheckCSRF(a.CSRF) {
		t.Fatal("own token rejected")
	}
	if a.CheckCSRF(b.CSRF) || a.CheckCSRF("") || a.CheckCSRF(a.CSRF[:10]) {
		t.Fatal("foreign token accepted")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(3, time.Minute, 10*time.Second)
	l.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if ok, _ := l.Allow("ip"); !ok {
			t.Fatal("blocked early")
		}
		l.Fail("ip")
	}
	l.Fail("ip")
	if ok, wait := l.Allow("ip"); ok || wait != 10*time.Second {
		t.Fatalf("not locked: %v %v", ok, wait)
	}
	if ok, _ := l.Allow("other"); !ok {
		t.Fatal("other key blocked")
	}
	now = now.Add(11 * time.Second)
	if ok, _ := l.Allow("ip"); !ok {
		t.Fatal("lockout did not end")
	}
	l.Fail("ip")
	l.Fail("ip")
	l.Fail("ip")
	if _, wait := l.Allow("ip"); wait != 20*time.Second {
		t.Fatalf("second lockout %v, want doubled", wait)
	}
	l.Success("ip")
	if ok, _ := l.Allow("ip"); !ok {
		t.Fatal("success did not clear")
	}
	l.Fail("slow")
	now = now.Add(2 * time.Minute)
	l.Fail("slow")
	now = now.Add(2 * time.Minute)
	l.Fail("slow")
	if ok, _ := l.Allow("slow"); !ok {
		t.Fatal("failures outside the window counted")
	}
}

func TestLimiterCap(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(1, time.Minute, time.Minute)
	l.now = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		l.Fail("k")
		_, wait := l.Allow("k")
		if wait > l.MaxLockout {
			t.Fatalf("lockout %v above cap", wait)
		}
		now = now.Add(wait)
	}
}

func TestLimiterAttemptAtomic(t *testing.T) {
	l := NewLimiter(3, time.Minute, time.Minute)
	ok := 0
	for i := 0; i < 10; i++ {
		if a, _ := l.Attempt("ip"); a {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("%d attempts allowed, want 3", ok)
	}
	l2 := NewLimiter(3, time.Minute, time.Minute)
	for i := 0; i < 10; i++ {
		if a, _ := l2.Attempt("ip"); !a {
			t.Fatal("successful logins locked out")
		}
		l2.Success("ip")
	}
}

func TestSessionsPersist(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sessions.json")
	now := time.Unix(1000, 0)
	a := NewSessions(time.Hour, 3*time.Hour)
	a.now = func() time.Time { return now }
	if err := a.Persist(p); err != nil {
		t.Fatal(err)
	}
	tok, sess := a.Create("admin", "hash1")
	old, _ := a.Create("admin", "hash1")
	gone, _ := a.Create("ops", "hash2")
	a.Delete(gone)
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), "hash1") {
		t.Fatal("token or password hash stored in the clear")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	now = now.Add(50 * time.Minute)
	a.Get(tok)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}

	now = now.Add(20 * time.Minute)
	b := NewSessions(time.Hour, 3*time.Hour)
	b.now = func() time.Time { return now }
	if err := b.Persist(p); err != nil {
		t.Fatal(err)
	}
	got, ok := b.Get(tok)
	if !ok || got.User != "admin" || got.CSRF != sess.CSRF || !got.CredMatches("hash1") || got.CredMatches("hash2") {
		t.Fatalf("restored session %+v %v", got, ok)
	}
	if _, ok := b.Get(old); ok {
		t.Fatal("idle-expired session restored")
	}
	if _, ok := b.Get(gone); ok {
		t.Fatal("deleted session restored")
	}
	now = now.Add(3 * time.Hour)
	c := NewSessions(time.Hour, 3*time.Hour)
	c.now = func() time.Time { return now }
	c.Persist(p)
	if c.Len() != 0 {
		t.Fatal("expired sessions loaded")
	}
	os.WriteFile(p, []byte("not json"), 0o600)
	if err := NewSessions(time.Hour, time.Hour).Persist(p); err == nil {
		t.Fatal("corrupt file accepted")
	}
}
