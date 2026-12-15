package admin

import (
	"slices"
	"strconv"
	"sync"
	"time"
)

// The throttle on attempts that test a secret (login, 2FA code, unseal): a
// few failures a minute are free, for typing mistakes; after that each
// failure makes the next attempt wait, twice as long as the one before.
const (
	freeFailures  = 5
	failureWindow = time.Minute
	firstWait     = time.Minute
	maxWait       = 15 * time.Minute
	// forgetAfter is how long without a failure clears the throttle, so an
	// old run of mistakes does not cost a wait days later.
	forgetAfter = time.Hour
)

// throttle counts failed attempts for the whole process: there is one
// operator, so there is nothing finer to key on. It lives in memory only; a
// restart clears it, which needs the operator's own access to the machine.
type throttle struct {
	now func() time.Time

	mu sync.Mutex
	// recent are the failures inside failureWindow while the free budget
	// lasts.
	recent []time.Time
	// strikes are the failures since the free budget ran out; each one
	// doubles the wait.
	strikes int
	last    time.Time
	until   time.Time
}

func newThrottle() *throttle { return &throttle{now: time.Now} }

// wait is how long until the next attempt is allowed, or zero.
func (t *throttle) wait() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()

	return max(t.until.Sub(t.now()), 0)
}

func (t *throttle) failed() {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	if !t.last.IsZero() && now.Sub(t.last) >= forgetAfter {
		t.resetLocked()
	}

	t.last = now

	if t.strikes == 0 {
		cutoff := now.Add(-failureWindow)
		t.recent = slices.DeleteFunc(t.recent, func(f time.Time) bool { return !f.After(cutoff) })
		t.recent = append(t.recent, now)

		if len(t.recent) < freeFailures {
			return
		}

		t.recent = nil
	}

	t.strikes++

	wait := firstWait
	for i := 1; i < t.strikes && wait < maxWait; i++ {
		wait *= 2
	}

	t.until = now.Add(min(wait, maxWait))
}

func (t *throttle) succeeded() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.resetLocked()
}

func (t *throttle) resetLocked() {
	t.recent, t.strikes, t.last, t.until = nil, 0, time.Time{}, time.Time{}
}

// waitText rounds a wait up to whole seconds, for the page and the
// Retry-After header.
func waitText(d time.Duration) (text, seconds string) {
	d = (d + time.Second - 1).Truncate(time.Second)
	return d.String(), strconv.Itoa(int(d / time.Second))
}
