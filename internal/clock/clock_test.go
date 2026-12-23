package clock

import (
	"testing"
	"time"
)

func TestRealClockNow(t *testing.T) {
	t.Parallel()

	c := Real()
	before := time.Now()
	now := c.Now()
	after := time.Now()

	if now.Before(before) || now.After(after) {
		t.Fatalf("Real().Now() = %v, expected within [%v, %v]", now, before, after)
	}
}

func TestRealClockTimer(t *testing.T) {
	t.Parallel()

	tm := Real().NewTimer(time.Hour)
	if !tm.Stop() {
		t.Fatal("expected active timer Stop() to return true")
	}

	tm.Reset(5 * time.Millisecond)
	select {
	case fired := <-tm.C():
		if fired.IsZero() {
			t.Fatal("timer fired with zero time")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for timer after Reset")
	}
}

func TestRealClockTicker(t *testing.T) {
	t.Parallel()

	tk := Real().NewTicker(5 * time.Millisecond)
	defer tk.Stop()

	select {
	case tick := <-tk.C():
		if tick.IsZero() {
			t.Fatal("ticker emitted zero time")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first tick")
	}

	tk.Reset(5 * time.Millisecond)
	select {
	case tick := <-tk.C():
		if tick.IsZero() {
			t.Fatal("ticker emitted zero time after Reset")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for tick after Reset")
	}
}
