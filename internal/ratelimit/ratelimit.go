// Package ratelimit is a small in-memory fixed-window limiter for public
// endpoints. It is per-process and best-effort; the authoritative per-account
// cooldowns live in PostgreSQL. Phase 4 can move the counters to Redis.
package ratelimit

import (
	"sync"
	"time"
)

// Limiter allows at most limit requests per key in one window.
type Limiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	now     func() time.Time
	clients map[string]*state
	sweeps  int
}

type state struct {
	start time.Time
	count int
}

// New builds a limiter with a fixed window. A non-positive limit disables
// limiting (Allow always returns true).
func New(limit int, window time.Duration) *Limiter {
	return &Limiter{
		limit:   limit,
		window:  window,
		now:     time.Now,
		clients: make(map[string]*state),
	}
}

// Allow reports whether a request for key may proceed, and if not, how long
// until the current window resets.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	if l == nil || l.limit <= 0 || l.window <= 0 {
		return true, 0
	}
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	l.sweeps++
	if l.sweeps >= 1024 {
		l.sweeps = 0
		for k, st := range l.clients {
			if now.Sub(st.start) >= l.window {
				delete(l.clients, k)
			}
		}
	}

	st, ok := l.clients[key]
	if !ok || now.Sub(st.start) >= l.window {
		l.clients[key] = &state{start: now, count: 1}
		return true, 0
	}
	if st.count >= l.limit {
		return false, st.start.Add(l.window).Sub(now)
	}
	st.count++
	return true, 0
}
