package auth

import (
	"sync"
	"time"

	"github.com/netheril96/tplink-rtc/internal/clock"
)

const (
	defaultMaxLoginFailures = 10
	defaultRateLimitWindow  = time.Minute
	defaultMaxRateLimitKeys = 1024
)

// loginRateLimiter tracks failed authentication attempts in a sliding time
// window with a strictly bounded number of client keys to prevent memory
// exhaustion.
type loginRateLimiter struct {
	clk         clock.Clock
	maxFailures int
	window      time.Duration
	maxKeys     int

	mu      sync.Mutex
	buckets map[string][]time.Time
}

func newLoginRateLimiter(clk clock.Clock, maxFailures int, window time.Duration, maxKeys int) *loginRateLimiter {
	if clk == nil {
		clk = clock.Real()
	}
	if maxFailures <= 0 {
		maxFailures = defaultMaxLoginFailures
	}
	if window <= 0 {
		window = defaultRateLimitWindow
	}
	if maxKeys <= 0 {
		maxKeys = defaultMaxRateLimitKeys
	}
	return &loginRateLimiter{
		clk:         clk,
		maxFailures: maxFailures,
		window:      window,
		maxKeys:     maxKeys,
		buckets:     make(map[string][]time.Time),
	}
}

// Attempt atomically checks the rate limit for key and updates its failure
// history in a single critical section. Callers must verify credentials before
// calling Attempt so hashing stays outside the lock.
//
// If key is already at or above maxFailures within the active window, Attempt
// returns false regardless of credentialsOK (preventing online probing while
// locked out). Otherwise Attempt returns true, clearing the bucket on
// credentialsOK or recording the failure on !credentialsOK.
func (l *loginRateLimiter) Attempt(key string, credentialsOK bool) (allowed bool) {
	now := l.clk.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	ts, exists := l.buckets[key]
	var pruned []time.Time
	if exists {
		pruned = pruneTimestamps(ts, now, l.window)
		if len(pruned) >= l.maxFailures {
			l.buckets[key] = pruned
			return false
		}
	}

	if credentialsOK {
		if exists {
			delete(l.buckets, key)
		}
		return true
	}

	if !exists && len(l.buckets) >= l.maxKeys {
		l.evictLocked(now)
	}
	l.buckets[key] = append(pruned, now)
	return true
}

// Len returns the current number of tracked client buckets (for tests).
func (l *loginRateLimiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *loginRateLimiter) evictLocked(now time.Time) {
	// First pass: drop all fully expired buckets.
	for k, ts := range l.buckets {
		pruned := pruneTimestamps(ts, now, l.window)
		if len(pruned) == 0 {
			delete(l.buckets, k)
		} else {
			l.buckets[k] = pruned
		}
	}
	if len(l.buckets) < l.maxKeys {
		return
	}

	// Second pass: evict the least-recently-active bucket so map size stays bounded.
	var (
		oldestKey  string
		oldestTime time.Time
		found      bool
	)
	for k, ts := range l.buckets {
		last := ts[len(ts)-1]
		if !found || last.Before(oldestTime) {
			oldestKey = k
			oldestTime = last
			found = true
		}
	}
	if found {
		delete(l.buckets, oldestKey)
	}
}

func pruneTimestamps(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	out := ts[:0]
	for _, t := range ts {
		// Drop expired entries and guard against backward wall-clock jumps
		// (entries stamped in the future relative to now).
		if t.After(cutoff) && !t.After(now) {
			out = append(out, t)
		}
	}
	return out
}
