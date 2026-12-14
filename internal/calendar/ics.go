package calendar

import (
	"bytes"
	"fmt"

	"github.com/emersion/go-ical"
)

// ProductID is the PRODID of iCalendar output.
const ProductID = "-//proton-local-api//EN"

// ICS encodes events as one VCALENDAR. Recurring masters keep their RRULE, so
// the reader expands them; edited occurrences follow as their own VEVENTs.
//
// TZIDs are Proton's IANA names. VTIMEZONE components are not included yet.
func ICS(events []*Event) ([]byte, error) {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, ProductID)
	cal.Props.SetText(ical.PropCalendarScale, "GREGORIAN")

	for _, ev := range events {
		cal.Children = append(cal.Children, ev.vevent)
	}

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, fmt.Errorf("encode iCalendar: %w", err)
	}

	return buf.Bytes(), nil
}
