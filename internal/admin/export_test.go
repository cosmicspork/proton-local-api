package admin

import "time"

// SetClock replaces the clock the attempt throttle reads.
func SetClock(s *Server, now func() time.Time) { s.attempts.now = now }
