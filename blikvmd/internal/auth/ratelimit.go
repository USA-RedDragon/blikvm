package auth

import (
	"sync"
	"time"
)

// Limiter locks out a key after too many failed logins in a window. Each
// lockout in a row doubles, up to MaxLockout.
type Limiter struct {
	Attempts   int
	Window     time.Duration
	Lockout    time.Duration
	MaxLockout time.Duration
	now        func() time.Time

	mu sync.Mutex
	m  map[string]*limitEntry
}

type limitEntry struct {
	fails   []time.Time
	until   time.Time
	strikes int
}

// NewLimiter returns a limiter.
func NewLimiter(attempts int, window, lockout time.Duration) *Limiter {
	return &Limiter{Attempts: attempts, Window: window, Lockout: lockout, MaxLockout: 30 * time.Minute, now: time.Now, m: map[string]*limitEntry{}}
}

// Allow reports whether key may try to log in, and if not, for how long it must wait.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[key]
	if e == nil {
		return true, 0
	}
	if now.Before(e.until) {
		return false, e.until.Sub(now)
	}
	return true, 0
}

// Attempt atomically checks key and, if allowed, counts the attempt as a
// failure up front, so parallel requests cannot pass the check together.
// Call Success when the attempt succeeds.
func (l *Limiter) Attempt(key string) (bool, time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.m[key]; e != nil && now.Before(e.until) {
		return false, e.until.Sub(now)
	}
	l.fail(key, now)
	return true, 0
}

// Fail records a failed attempt.
func (l *Limiter) Fail(key string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail(key, now)
}

func (l *Limiter) fail(key string, now time.Time) {
	e := l.m[key]
	if e == nil {
		e = &limitEntry{}
		l.m[key] = e
	}
	cut := 0
	for cut < len(e.fails) && now.Sub(e.fails[cut]) > l.Window {
		cut++
	}
	e.fails = append(e.fails[cut:], now)
	if len(e.fails) >= l.Attempts {
		e.strikes++
		d := l.Lockout
		for i := 1; i < e.strikes && d < l.MaxLockout; i++ {
			d *= 2
		}
		if d > l.MaxLockout {
			d = l.MaxLockout
		}
		e.until = now.Add(d)
		e.fails = nil
	}
	if len(l.m) > 10000 {
		l.sweep(now)
	}
}

// Success clears the record for key.
func (l *Limiter) Success(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

func (l *Limiter) sweep(now time.Time) {
	for k, e := range l.m {
		if now.After(e.until.Add(l.MaxLockout)) && (len(e.fails) == 0 || now.Sub(e.fails[len(e.fails)-1]) > l.Window) {
			delete(l.m, k)
		}
	}
}
