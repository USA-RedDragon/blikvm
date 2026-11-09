package auth

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(3, 30*time.Second)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if ok, _ := l.Attempt("ip"); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if ok, wait := l.Attempt("ip"); ok || wait != 10*time.Second {
		t.Fatalf("fourth attempt: %v %v", ok, wait)
	}
	if ok, _ := l.Attempt("other"); !ok {
		t.Fatal("other key refused")
	}
	now = now.Add(10 * time.Second)
	if ok, _ := l.Attempt("ip"); !ok {
		t.Fatal("no try after the refill")
	}
	if ok, _ := l.Attempt("ip"); ok {
		t.Fatal("more than one try after one refill")
	}
	l.Success("ip")
	for i := 0; i < 3; i++ {
		if ok, _ := l.Attempt("ip"); !ok {
			t.Fatal("success did not clear the key")
		}
	}
}

func TestLimiterAttemptAtomic(t *testing.T) {
	l := NewLimiter(3, time.Minute)
	ok := 0
	for i := 0; i < 10; i++ {
		if a, _ := l.Attempt("ip"); a {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("%d attempts allowed, want 3", ok)
	}
	l2 := NewLimiter(3, time.Minute)
	for i := 0; i < 10; i++ {
		if a, _ := l2.Attempt("ip"); !a {
			t.Fatal("successful logins locked out")
		}
		l2.Success("ip")
	}
}

func TestLimiterFloodOfIPs(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(5, 5*time.Minute)
	l.now = func() time.Time { return now }
	for n := 0; n < 60000; n++ {
		now = now.Add(time.Millisecond)
		l.Attempt(fmt.Sprintf("10.%d.%d.%d", n>>16, n>>8&255, n&255))
	}
	if len(l.m) > maxKeys {
		t.Fatalf("%d keys, cap is %d", len(l.m), maxKeys)
	}
	if ok, _ := l.Attempt("192.0.2.1"); ok {
		t.Fatal("new key allowed while the map is full")
	}
	now = now.Add(5 * time.Minute)
	if ok, _ := l.Attempt("192.0.2.1"); !ok {
		t.Fatal("idle keys did not expire")
	}
	if len(l.m) != 1 {
		t.Fatalf("%d keys after expiry", len(l.m))
	}
}
