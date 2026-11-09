package auth

import (
	"testing"
	"time"
)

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
