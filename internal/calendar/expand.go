package calendar

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// maxOccurrencesPerEvent bounds expansion of one series inside one range.
const maxOccurrencesPerEvent = 5000

// Occurrence is one instance of an event inside the requested range.
type Occurrence struct {
	EventID     string    `json:"event_id"`
	CalendarID  string    `json:"calendar_id"`
	UID         string    `json:"uid"`
	Summary     string    `json:"summary"`
	Location    string    `json:"location,omitempty"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	AllDay      bool      `json:"all_day"`
	Status      string    `json:"status,omitempty"`
	Transparent bool      `json:"transparent"`
	Recurring   bool      `json:"recurring"`
	// SelfStatus is the account's own answer when it is an attendee.
	SelfStatus string `json:"self_status,omitempty"`
	// Private is set for busy time whose details cannot be decrypted.
	Private bool `json:"private,omitempty"`
}

// expand returns the occurrences of events that overlap [start, end), sorted
// by start, and the IDs of the events that produced at least one. self
// reports whether an attendee email belongs to the account.
func expand(events []*Event, start, end time.Time, loc *time.Location, self func(string) bool) ([]Occurrence, map[string]bool, error) {
	overridden := map[string]map[int64]bool{}

	for _, ev := range events {
		if ev.RecurrenceID == "" {
			continue
		}

		rid, err := ev.vevent.Props.DateTime(ical.PropRecurrenceID, loc)
		if err != nil {
			continue
		}

		if overridden[ev.UID] == nil {
			overridden[ev.UID] = map[int64]bool{}
		}

		overridden[ev.UID][rid.Unix()] = true
	}

	var occs []Occurrence

	used := map[string]bool{}

	for _, ev := range events {
		base := Occurrence{
			EventID:     ev.ID,
			CalendarID:  ev.CalendarID,
			UID:         ev.UID,
			Summary:     ev.Summary,
			Location:    ev.Location,
			AllDay:      ev.AllDay,
			Status:      ev.Status,
			Transparent: ev.Transparent,
			Recurring:   ev.RRule != "" || ev.RecurrenceID != "",
			SelfStatus:  selfStatus(ev, self),
			Private:     ev.Private,
		}

		if ev.RRule == "" || ev.RecurrenceID != "" {
			if ev.Start.Before(end) && ev.End.After(start) || ev.Start.Equal(ev.End) && !ev.Start.Before(start) && ev.Start.Before(end) {
				o := base
				o.Start, o.End = ev.Start, ev.End
				occs = append(occs, o)
				used[ev.ID] = true
			}

			continue
		}

		set, err := recurrenceSet(ev.vevent, loc)
		if err != nil {
			return nil, nil, fmt.Errorf("event %s: %w", ev.ID, err)
		}

		dur := ev.End.Sub(ev.Start)
		days := 0

		if ev.AllDay {
			days = int((dur + 12*time.Hour) / (24 * time.Hour))
		}

		n := 0

		for _, t := range set.Between(start.Add(-dur), end, true) {
			if overridden[ev.UID][t.Unix()] {
				continue
			}

			occEnd := t.Add(dur)
			if ev.AllDay {
				occEnd = t.AddDate(0, 0, days)
			}

			if !t.Before(end) || !occEnd.After(start) {
				continue
			}

			o := base
			o.Start, o.End = t, occEnd
			occs = append(occs, o)
			used[ev.ID] = true

			if n++; n >= maxOccurrencesPerEvent {
				break
			}
		}
	}

	sort.SliceStable(occs, func(i, j int) bool { return occs[i].Start.Before(occs[j].Start) })

	return occs, used, nil
}

// recurrenceSet builds the series from RRULE, RDATE and EXDATE. It splits
// comma-separated date lists, which go-ical's helper does not.
func recurrenceSet(vevent *ical.Component, loc *time.Location) (*rrule.Set, error) {
	dtstart, err := vevent.Props.DateTime(ical.PropDateTimeStart, loc)
	if err != nil {
		return nil, fmt.Errorf("DTSTART: %w", err)
	}

	set := &rrule.Set{}

	for _, rr := range vevent.Props[ical.PropRecurrenceRule] {
		opt, err := rrule.StrToROptionInLocation(rr.Value, dtstart.Location())
		if err != nil {
			return nil, fmt.Errorf("RRULE %q: %w", rr.Value, err)
		}

		opt.Dtstart = dtstart

		rule, err := rrule.NewRRule(*opt)
		if err != nil {
			return nil, fmt.Errorf("RRULE %q: %w", rr.Value, err)
		}

		set.RRule(rule)
	}

	set.DTStart(dtstart)

	add := func(name string, fn func(time.Time)) error {
		for _, p := range vevent.Props[name] {
			for _, v := range strings.Split(p.Value, ",") {
				single := p
				single.Value = strings.TrimSpace(v)

				t, err := single.DateTime(loc)
				if err != nil {
					return fmt.Errorf("%s %q: %w", name, v, err)
				}

				fn(t)
			}
		}

		return nil
	}

	if err := add(ical.PropExceptionDates, set.ExDate); err != nil {
		return nil, err
	}

	if err := add(ical.PropRecurrenceDates, set.RDate); err != nil {
		return nil, err
	}

	return set, nil
}

func selfStatus(ev *Event, self func(string) bool) string {
	if self == nil {
		return ""
	}

	for _, a := range ev.Attendees {
		if self(a.Email) {
			return a.Status
		}
	}

	return ""
}

// Interval is a busy period.
type Interval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// freeBusy merges the occurrences that make the account busy, clipped to
// [start, end). Cancelled, transparent and declined occurrences are free.
func freeBusy(occs []Occurrence, start, end time.Time) []Interval {
	var busy []Interval

	for _, o := range occs {
		if o.Status == "CANCELLED" || o.Transparent || o.SelfStatus == "DECLINED" {
			continue
		}

		s, e := o.Start, o.End
		if s.Before(start) {
			s = start
		}

		if e.After(end) {
			e = end
		}

		if e.After(s) {
			busy = append(busy, Interval{Start: s, End: e})
		}
	}

	sort.Slice(busy, func(i, j int) bool { return busy[i].Start.Before(busy[j].Start) })

	var merged []Interval

	for _, iv := range busy {
		if n := len(merged); n > 0 && !iv.Start.After(merged[n-1].End) {
			if iv.End.After(merged[n-1].End) {
				merged[n-1].End = iv.End
			}

			continue
		}

		merged = append(merged, iv)
	}

	return merged
}
