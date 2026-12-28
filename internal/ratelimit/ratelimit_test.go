package ratelimit

import (
	"testing"
	"time"
)

func TestNilAndDisabledLimiterAllowEverything(t *testing.T) {
	var nilLimiter *Limiter
	if ok, _ := nilLimiter.Allow("1.2.3.4"); !ok {
		t.Error("nil limiter should allow")
	}
	for _, l := range []*Limiter{New(0, time.Minute), New(5, 0), New(-3, time.Minute)} {
		for i := 0; i < 20; i++ {
			if ok, _ := l.Allow("1.2.3.4"); !ok {
				t.Fatalf("disabled limiter denied request %d", i)
			}
		}
	}
}

func TestLimiterFixedWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := New(2, time.Minute)
	l.now = func() time.Time { return now }

	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("first request denied")
	}
	now = now.Add(10 * time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("second request denied")
	}
	ok, retry := l.Allow("a")
	if ok {
		t.Fatal("third request in the same window allowed")
	}
	if retry != 50*time.Second {
		t.Errorf("retry-after = %v, want 50s", retry)
	}

	// A different key has its own counter.
	if ok, _ := l.Allow("b"); !ok {
		t.Error("different key was denied")
	}

	// A new window resets the counter.
	now = now.Add(50 * time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Error("first request in the next window was denied")
	}
}

func TestLimiterSweepsStaleKeys(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := New(1, time.Minute)
	l.now = func() time.Time { return now }

	l.Allow("old")
	now = now.Add(2 * time.Minute)
	for i := 0; i < 1100; i++ {
		l.Allow("fresh-" + time.Duration(i).String())
	}
	if _, ok := l.clients["old"]; ok {
		t.Error("stale key was not swept")
	}
}
