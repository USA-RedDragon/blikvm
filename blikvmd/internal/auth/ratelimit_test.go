package auth

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiterRotatingIPs(t *testing.T) {
	l := NewLimiter(5, 5*time.Minute, time.Minute)
	base := time.Unix(0, 0)
	n := 0
	l.now = func() time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	start := time.Now()
	for n = 0; n < 60000; n++ {
		l.Attempt(fmt.Sprintf("192.0.%d.%d", n/256, n%256))
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("60000 attempts took %v", took)
	}
	if len(l.m) > maxLimitEntries+1 {
		t.Fatalf("%d entries, cap is %d", len(l.m), maxLimitEntries)
	}
	for i := 0; i < 10; i++ {
		l.Attempt(fmt.Sprintf("198.51.100.%d", i))
	}
	if ok, _ := l.Allow("198.51.100.200"); ok {
		t.Fatal("new keys are not limited while the map is full")
	}
}

func TestLimiterIPv6Prefix(t *testing.T) {
	l := NewLimiter(3, time.Minute, time.Minute)
	for i := 0; i < 3; i++ {
		l.Attempt(fmt.Sprintf("2001:db8:0:1::%x", i+1))
	}
	if ok, _ := l.Allow("2001:db8:0:1:ffff::1"); ok {
		t.Fatal("addresses in one /64 are limited separately")
	}
	if ok, _ := l.Allow("2001:db8:0:2::1"); !ok {
		t.Fatal("another /64 is locked out")
	}
	if ok, _ := l.Allow("192.0.2.1"); !ok {
		t.Fatal("IPv4 key locked out")
	}
}

func TestOverflowSuccessesDoNotLockOut(t *testing.T) {
	l := NewLimiter(5, 5*time.Minute, time.Minute)
	for i := 0; i < maxLimitEntries; i++ {
		l.Attempt(fmt.Sprintf("192.0.%d.%d", i/256, i%256))
	}
	for i := 0; i < 20; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i)
		if ok, _ := l.Attempt(ip); !ok {
			t.Fatalf("login %d from a new address refused while the map is full", i)
		}
		l.Success(ip)
	}
}
