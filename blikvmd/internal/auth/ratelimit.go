package auth

import (
	"net"
	"sync"
	"time"
)

// maxLimitEntries caps the number of keys a Limiter tracks. Once it is
// full, new keys share one overflow entry until a sweep frees room.
const maxLimitEntries = 10000

// overflowKey names the entry that new keys share while the map is full.
const overflowKey = "\x00overflow"

// Sweeps run at most this often, and at most once per sweepFullEvery while
// the map is full.
const (
	sweepEvery     = time.Minute
	sweepFullEvery = time.Second
)

// Limiter locks out a key after too many failed logins in a window. Each
// lockout in a row doubles, up to MaxLockout.
type Limiter struct {
	Attempts   int
	Window     time.Duration
	Lockout    time.Duration
	MaxLockout time.Duration
	now        func() time.Time

	mu    sync.Mutex
	m     map[string]*limitEntry
	swept time.Time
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

// limitKey groups IPv6 addresses by /64, the smallest block a site
// usually gets, so one client cannot rotate through its own addresses.
func limitKey(key string) string {
	ip := net.ParseIP(key)
	if ip == nil || ip.To4() != nil {
		return key
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// entry returns the entry that holds key, which is the overflow entry for
// a new key while the map is full.
func (l *Limiter) entry(key string) *limitEntry {
	if e := l.m[key]; e != nil {
		return e
	}
	if len(l.m) >= maxLimitEntries {
		return l.m[overflowKey]
	}
	return nil
}

// Allow reports whether key may try to log in, and if not, for how long it must wait.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	key = limitKey(key)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entry(key)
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
	key = limitKey(key)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybeSweep(now)
	if e := l.entry(key); e != nil && now.Before(e.until) {
		return false, e.until.Sub(now)
	}
	l.fail(key, now)
	return true, 0
}

// Fail records a failed attempt.
func (l *Limiter) Fail(key string) {
	key = limitKey(key)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybeSweep(now)
	l.fail(key, now)
}

func (l *Limiter) fail(key string, now time.Time) {
	e := l.m[key]
	if e == nil && len(l.m) >= maxLimitEntries {
		key = overflowKey
		e = l.m[key]
	}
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
}

// Success clears the record for key. A key that shares the overflow entry
// takes back the failure that Attempt counted for it, so successful logins
// do not lock out the other new keys.
func (l *Limiter) Success(key string) {
	key = limitKey(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.m[key]; ok {
		delete(l.m, key)
		return
	}
	if e := l.m[overflowKey]; e != nil && len(e.fails) > 0 {
		e.fails = e.fails[:len(e.fails)-1]
	}
}

// maybeSweep removes stale entries, at most once per sweepEvery, or once
// per sweepFullEvery while the map is full, so the cost stays linear in
// the number of attempts.
func (l *Limiter) maybeSweep(now time.Time) {
	since := now.Sub(l.swept)
	if since < sweepEvery && (len(l.m) < maxLimitEntries || since < sweepFullEvery) {
		return
	}
	l.swept = now
	l.sweep(now)
}

func (l *Limiter) sweep(now time.Time) {
	for k, e := range l.m {
		if now.After(e.until.Add(l.MaxLockout)) && (len(e.fails) == 0 || now.Sub(e.fails[len(e.fails)-1]) > l.Window) {
			delete(l.m, k)
		}
	}
}
