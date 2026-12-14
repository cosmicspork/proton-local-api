package calendar

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/emersion/go-ical"
)

// Event is one decrypted event: a single event, a recurring series' master,
// or one edited occurrence of a series (RecurrenceID set).
type Event struct {
	ID           string       `json:"id"`
	CalendarID   string       `json:"calendar_id"`
	UID          string       `json:"uid"`
	RecurrenceID string       `json:"recurrence_id,omitempty"`
	Summary      string       `json:"summary"`
	Description  string       `json:"description,omitempty"`
	Location     string       `json:"location,omitempty"`
	Start        time.Time    `json:"start"`
	End          time.Time    `json:"end"`
	AllDay       bool         `json:"all_day"`
	StartTZ      string       `json:"start_tz,omitempty"`
	EndTZ        string       `json:"end_tz,omitempty"`
	RRule        string       `json:"rrule,omitempty"`
	Status       string       `json:"status,omitempty"`
	Transparent  bool         `json:"transparent"`
	Organizer    *Person      `json:"organizer,omitempty"`
	Attendees    []Attendee   `json:"attendees,omitempty"`
	Verification Verification `json:"verification"`
	// Private marks an event whose encrypted parts this account cannot open,
	// such as another member's invitation in a shared calendar. Only its
	// signed, plain parts are shown: times, recurrence, status, transparency.
	Private bool `json:"private,omitempty"`

	vevent *ical.Component
}

// Person is an organizer.
type Person struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// Attendee is an invitee and their answer.
type Attendee struct {
	Email  string `json:"email"`
	Name   string `json:"name,omitempty"`
	Role   string `json:"role,omitempty"`
	Status string `json:"status"`
}

// VEvent returns the merged VEVENT component.
func (e *Event) VEvent() *ical.Component { return e.vevent }

var attendeeStatus = map[proton.CalendarAttendeeStatus]string{
	proton.CalendarAttendeeStatusPending: "NEEDS-ACTION",
	proton.CalendarAttendeeStatusMaybe:   "TENTATIVE",
	proton.CalendarAttendeeStatusNo:      "DECLINED",
	proton.CalendarAttendeeStatusYes:     "ACCEPTED",
}

// buildEvent merges decrypted parts into one VEVENT and reads its fields.
// loc is used for floating times and all-day dates.
func buildEvent(raw proton.CalendarEvent, parts []decryptedPart, loc *time.Location) (*Event, error) {
	merged := ical.NewComponent(ical.CompEvent)

	for i, p := range parts {
		vevent, err := firstVEvent(p.data)
		if err != nil {
			return nil, fmt.Errorf("part %d: %w", i, err)
		}

		mergeProps(merged, vevent)
		merged.Children = append(merged.Children, vevent.Children...)
	}

	applyAttendeeStatus(merged, raw.Attendees)

	ev := &Event{
		ID:           raw.ID,
		CalendarID:   raw.CalendarID,
		UID:          text(merged, ical.PropUID),
		Summary:      text(merged, ical.PropSummary),
		Description:  text(merged, ical.PropDescription),
		Location:     text(merged, ical.PropLocation),
		Status:       strings.ToUpper(text(merged, ical.PropStatus)),
		Transparent:  strings.EqualFold(text(merged, ical.PropTransparency), "TRANSPARENT"),
		Verification: combineVerification(parts),
		vevent:       merged,
	}

	if ev.UID == "" {
		ev.UID = raw.UID
	}

	if rr := merged.Props.Get(ical.PropRecurrenceRule); rr != nil {
		ev.RRule = rr.Value
	}

	if rid := merged.Props.Get(ical.PropRecurrenceID); rid != nil {
		ev.RecurrenceID = rid.Value
	}

	dtstart := merged.Props.Get(ical.PropDateTimeStart)
	if dtstart == nil {
		return nil, errors.New("event has no DTSTART")
	}

	vev := ical.Event{Component: merged}

	start, err := vev.DateTimeStart(loc)
	if err != nil {
		return nil, fmt.Errorf("DTSTART: %w", err)
	}

	end, err := vev.DateTimeEnd(loc)
	if err != nil {
		return nil, fmt.Errorf("DTEND: %w", err)
	}

	ev.Start, ev.End = start, end
	ev.AllDay = isDate(dtstart)
	ev.StartTZ = dtstart.Params.Get(ical.PropTimezoneID)

	if dtend := merged.Props.Get(ical.PropDateTimeEnd); dtend != nil {
		ev.EndTZ = dtend.Params.Get(ical.PropTimezoneID)
	}

	if org := merged.Props.Get(ical.PropOrganizer); org != nil {
		ev.Organizer = &Person{Email: mailto(org.Value), Name: org.Params.Get(ical.ParamCommonName)}
	}

	for _, a := range merged.Props[ical.PropAttendee] {
		ev.Attendees = append(ev.Attendees, Attendee{
			Email:  mailto(a.Value),
			Name:   a.Params.Get(ical.ParamCommonName),
			Role:   a.Params.Get(ical.ParamRole),
			Status: a.Params.Get(ical.ParamParticipationStatus),
		})
	}

	return ev, nil
}

func firstVEvent(data string) (*ical.Component, error) {
	cal, err := ical.NewDecoder(strings.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("parse iCalendar: %w", err)
	}

	for _, child := range cal.Children {
		if child.Name == ical.CompEvent {
			return child, nil
		}
	}

	return nil, errors.New("no VEVENT in part")
}

// mergeProps adds src's properties to dst. UID and DTSTAMP repeat in every
// part and are kept once; other properties are appended unless an identical
// value is already there (EXDATE appears in two parts).
func mergeProps(dst, src *ical.Component) {
	for name, props := range src.Props {
		if name == ical.PropUID || name == ical.PropDateTimeStamp {
			if dst.Props.Get(name) == nil {
				dst.Props[name] = append([]ical.Prop(nil), props...)
			}

			continue
		}

		for _, p := range props {
			if !hasProp(dst.Props[name], p) {
				dst.Props[name] = append(dst.Props[name], p)
			}
		}
	}
}

func hasProp(list []ical.Prop, p ical.Prop) bool {
	for _, q := range list {
		if q.Value == p.Value && q.Params.Get(ical.PropTimezoneID) == p.Params.Get(ical.PropTimezoneID) {
			return true
		}
	}

	return false
}

// applyAttendeeStatus sets PARTSTAT from the event's attendee list, matched
// by the X-PM-TOKEN parameter, and drops the token from the output.
func applyAttendeeStatus(vevent *ical.Component, attendees []proton.CalendarAttendee) {
	byToken := make(map[string]proton.CalendarAttendeeStatus, len(attendees))
	for _, a := range attendees {
		byToken[a.Token] = a.Status
	}

	props := vevent.Props[ical.PropAttendee]
	for i := range props {
		token := props[i].Params.Get("X-PM-TOKEN")
		if token == "" {
			continue
		}

		if st, ok := byToken[token]; ok {
			props[i].Params.Set(ical.ParamParticipationStatus, attendeeStatus[st])
		}

		props[i].Params.Del("X-PM-TOKEN")
	}
}

func text(c *ical.Component, name string) string {
	s, err := c.Props.Text(name)
	if err != nil {
		if p := c.Props.Get(name); p != nil {
			return p.Value
		}
	}

	return s
}

func isDate(p *ical.Prop) bool {
	return p.ValueType() == ical.ValueDate || (p.Params.Get(ical.ParamValue) == "" && len(p.Value) == 8)
}

func mailto(v string) string {
	if len(v) >= 7 && strings.EqualFold(v[:7], "mailto:") {
		return v[7:]
	}

	return v
}
