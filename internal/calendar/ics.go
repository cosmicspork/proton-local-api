package calendar

import (
	"bytes"
	"fmt"

	"github.com/emersion/go-ical"
)

// ProductID is the PRODID of iCalendar output.
const ProductID = "-//proton-local-api//EN"

// calendarProps are the VCALENDAR properties of every ICS answer, with or
// without events.
func calendarProps() []*ical.Prop {
	props := make([]*ical.Prop, 0, 3)

	for _, p := range []struct{ name, value string }{
		{ical.PropVersion, "2.0"},
		{ical.PropProductID, ProductID},
		{ical.PropCalendarScale, "GREGORIAN"},
	} {
		prop := ical.NewProp(p.name)
		prop.SetText(p.value)
		props = append(props, prop)
	}

	return props
}

// ICS encodes events as one VCALENDAR. Recurring masters keep their RRULE, so
// the reader expands them; edited occurrences follow as their own VEVENTs.
//
// TZIDs are Proton's IANA names. VTIMEZONE components are not included yet.
func ICS(events []*Event) ([]byte, error) {
	if len(events) == 0 {
		return emptyICS(), nil
	}

	cal := ical.NewCalendar()
	for _, prop := range calendarProps() {
		cal.Props.Set(prop)
	}

	for _, ev := range events {
		cal.Children = append(cal.Children, ev.vevent)
	}

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, fmt.Errorf("encode iCalendar: %w", err)
	}

	return buf.Bytes(), nil
}

// emptyICS writes a VCALENDAR with no components by hand: go-ical refuses to
// encode one, but RFC 5545 readers polling a quiet window expect it. The
// properties carry no parameters and nothing to fold.
func emptyICS() []byte {
	var buf bytes.Buffer

	buf.WriteString("BEGIN:" + ical.CompCalendar + "\r\n")

	for _, prop := range calendarProps() {
		buf.WriteString(prop.Name + ":" + prop.Value + "\r\n")
	}

	buf.WriteString("END:" + ical.CompCalendar + "\r\n")

	return buf.Bytes()
}
