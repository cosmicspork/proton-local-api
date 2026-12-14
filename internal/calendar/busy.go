package calendar

import (
	"errors"
	"time"

	"github.com/ProtonMail/go-proton-api"
)

// busyEvent builds what can be read of an event whose encrypted parts this
// account cannot open. Signed parts are plain iCalendar (times, recurrence,
// exceptions, status, transparency), so the event still counts as busy time.
// Encrypted fields such as the summary stay empty, and the event is marked
// Private.
func busyEvent(r proton.CalendarEvent, verifier VerifierFunc, loc *time.Location) (*Event, error) {
	var parts []decryptedPart

	for _, group := range [][]proton.CalendarEventPart{r.SharedEvents, r.CalendarEvents} {
		for _, p := range group {
			if p.Type&proton.CalendarEventTypeEncrypted != 0 {
				continue
			}

			dp, err := decryptPart(p, nil, nil, verifier)
			if err != nil {
				return nil, err
			}

			parts = append(parts, dp)
		}
	}

	if len(parts) == 0 {
		return nil, errors.New("event has no plain parts")
	}

	ev, err := buildEvent(r, parts, loc)
	if err != nil {
		return nil, err
	}

	ev.Private = true

	return ev, nil
}
