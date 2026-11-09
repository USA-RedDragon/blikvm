package auth

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// maxKeys caps the number of keys a Limiter tracks. While it is full, new
// keys are refused until idle keys expire.
const maxKeys = 10000

// Limiter gives each key, a client IP, a token bucket: a burst of attempts
// that refills at attempts per window. A key whose bucket is full again is
// forgotten.
type Limiter struct {
	every rate.Limit
	burst int
	idle  time.Duration
	now   func() time.Time

	mu    sync.Mutex
	m     map[string]*limitEntry
	swept time.Time
}

type limitEntry struct {
	lim  *rate.Limiter
	seen time.Time
}

// NewLimiter returns a limiter that allows attempts tries per window for
// each key.
func NewLimiter(attempts int, window time.Duration) *Limiter {
	return &Limiter{
		every: rate.Every(window / time.Duration(attempts)),
		burst: attempts,
		idle:  window,
		now:   time.Now,
		m:     map[string]*limitEntry{},
	}
}

// Attempt reports whether key may try now, and if not, how long it must
// wait. An allowed attempt uses up a try; call Success when it succeeds.
func (l *Limiter) Attempt(key string) (bool, time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[key]
	if e == nil {
		if since := now.Sub(l.swept); since >= time.Minute || (len(l.m) >= maxKeys && since >= time.Second) {
			l.sweep(now)
		}
		if len(l.m) >= maxKeys {
			return false, time.Second
		}
		e = &limitEntry{lim: rate.NewLimiter(l.every, l.burst)}
		l.m[key] = e
	}
	e.seen = now
	r := e.lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return false, d
	}
	return true, 0
}

// Success forgets key, so its earlier failures no longer count.
func (l *Limiter) Success(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

func (l *Limiter) sweep(now time.Time) {
	l.swept = now
	for k, e := range l.m {
		if now.Sub(e.seen) >= l.idle {
			delete(l.m, k)
		}
	}
}
