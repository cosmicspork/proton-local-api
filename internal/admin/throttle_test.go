package admin

import (
	"testing"
	"time"
)

func TestThrottle(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	th := &throttle{now: func() time.Time { return now }}

	fail := func(n int) {
		for range n {
			th.failed()
		}
	}

	// Failures spread wider than the window never use up the budget.
	for range 20 {
		fail(1)
		now = now.Add(15 * time.Second)
	}

	if w := th.wait(); w != 0 {
		t.Fatalf("spread failures throttled: %v", w)
	}

	th.succeeded()

	fail(4)
	if w := th.wait(); w != 0 {
		t.Fatalf("four failures throttled: %v", w)
	}

	fail(1)
	if w := th.wait(); w != time.Minute {
		t.Fatalf("fifth failure: wait %v", w)
	}

	// Doubling up to the cap.
	for _, want := range []time.Duration{2, 4, 8, 15, 15} {
		now = now.Add(th.wait())
		fail(1)

		if w := th.wait(); w != want*time.Minute {
			t.Fatalf("want %v, got %v", want*time.Minute, w)
		}
	}

	// A quiet hour forgets the run.
	now = now.Add(th.wait() + forgetAfter)
	fail(1)

	if w := th.wait(); w != 0 {
		t.Fatalf("after a quiet hour: wait %v", w)
	}

	if text, secs := waitText(90*time.Second + time.Millisecond); text != "1m31s" || secs != "91" {
		t.Errorf("waitText rounds up: %q %q", text, secs)
	}
}
