package auth

import (
	"sync"
	"time"
)

// Limits on failed sign-in attempts.
const (
	freeFailures   = 5                // failures in a row before the first pause
	firstPause     = time.Second      // doubles with each further failure
	maxPause       = time.Minute      //
	globalWindow   = time.Minute      // the ceiling across all clients
	globalFailures = 30               // failures per window before everyone waits
	forgetAfter    = 15 * time.Minute // idle clients are dropped
)

// Limiter slows down guessing of the setup code and passwords. Failures are
// counted per client address, plus a ceiling for the whole core. State lives
// in memory and resets with the process.
type Limiter struct {
	now func() time.Time

	mu          sync.Mutex
	clients     map[string]*client
	windowStart time.Time
	windowFails int
	lastPrune   time.Time
}

type client struct {
	failures int
	until    time.Time
	last     time.Time
}

// NewLimiter returns a limiter that reads the clock from now.
func NewLimiter(now func() time.Time) *Limiter {
	return &Limiter{now: now, clients: map[string]*client{}}
}

// Wait returns how long addr must wait before trying again; zero means the
// attempt may proceed.
func (l *Limiter) Wait(addr string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)

	if l.windowFails >= globalFailures && now.Sub(l.windowStart) < globalWindow {
		return l.windowStart.Add(globalWindow).Sub(now)
	}
	if c := l.clients[addr]; c != nil && now.Before(c.until) {
		return c.until.Sub(now)
	}
	return 0
}

// Fail records a failed attempt from addr.
func (l *Limiter) Fail(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	if now.Sub(l.windowStart) >= globalWindow {
		l.windowStart, l.windowFails = now, 0
	}
	l.windowFails++

	c := l.clients[addr]
	if c == nil {
		c = &client{}
		l.clients[addr] = c
	}
	c.failures++
	c.last = now
	if c.failures >= freeFailures {
		pause := maxPause
		if shift := c.failures - freeFailures; shift < 6 {
			pause = min(firstPause<<shift, maxPause)
		}
		c.until = now.Add(pause)
	}
}

// Succeed clears the failures of addr.
func (l *Limiter) Succeed(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clients, addr)
}

func (l *Limiter) prune(now time.Time) {
	if now.Sub(l.lastPrune) < time.Minute {
		return
	}
	l.lastPrune = now
	for addr, c := range l.clients {
		if now.Sub(c.last) > forgetAfter && !now.Before(c.until) {
			delete(l.clients, addr)
		}
	}
}
