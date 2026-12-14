package calendar

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// Creating an event is the only calendar write. It follows the web client:
// the VEVENT is split into shared signed, shared encrypted, calendar signed
// and calendar encrypted parts; shared and calendar parts each get a new
// session key, sealed to the calendar's primary key; every part is signed
// (detached, over its bytes) by the member's address key; and the event is
// created with PUT /calendar/v1/{id}/events/sync.
//
// Events with attendees or an organizer are refused: saving one makes
// Proton's clients send invitations, and sending mail is out of scope.

var (
	// ErrInvalidEvent is returned for an event that cannot be created as given.
	ErrInvalidEvent = errors.New("invalid event")
	// ErrAttendees is returned for an event with attendees or an organizer.
	ErrAttendees = errors.New("events with attendees or an organizer are not supported: creating one would mean sending invitations")
	// ErrReadOnly is returned for a calendar this account cannot write to.
	ErrReadOnly = errors.New("calendar is read-only for this account")
)

// Writer sends the writes the session allows (session.Manager.Write).
type Writer interface {
	Write(ctx context.Context, method, path string, body, out any) error
}

// WithWriter lets the service create events through w.
func (s *Service) WithWriter(w Writer) *Service {
	s.w = w
	return s
}

// prodID names this service as the last writer of an event, where the web
// client puts its own name and version.
const prodID = "-//proton-local-api//EN"

// permWrite is the calendar member permission to create and edit events.
const permWrite proton.CalendarPermissions = 16

// defaultAttendeePermissions is what the web client sends as an event's
// Permissions (attendees may see the event).
const defaultAttendeePermissions = 1

// API part types: signed, and encrypted and signed.
const (
	partSigned          = int(proton.CalendarEventTypeSigned)
	partEncryptedSigned = int(proton.CalendarEventTypeSigned | proton.CalendarEventTypeEncrypted)
)

// Which VEVENT properties go in which part (Proton's split; the server
// checks it). Every supported property is in one of them.
var (
	sharedSignedProps      = []string{ical.PropUID, ical.PropDateTimeStamp, ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropRecurrenceID, ical.PropRecurrenceRule, ical.PropExceptionDates, ical.PropOrganizer, ical.PropSequence}
	sharedEncryptedProps   = []string{ical.PropUID, ical.PropDateTimeStamp, ical.PropCreated, ical.PropDescription, ical.PropSummary, ical.PropLocation}
	calendarSignedProps    = []string{ical.PropUID, ical.PropDateTimeStamp, ical.PropExceptionDates, ical.PropStatus, ical.PropTransparency}
	calendarEncryptedProps = []string{ical.PropUID, ical.PropDateTimeStamp, ical.PropComment}
)

// supportedProps are the VEVENT properties a created event keeps. Others in
// an iCalendar input are dropped and reported.
var supportedProps = []string{
	ical.PropUID, ical.PropDateTimeStamp, ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropDuration,
	ical.PropRecurrenceRule, ical.PropExceptionDates, ical.PropSequence, ical.PropCreated,
	ical.PropSummary, ical.PropDescription, ical.PropLocation, ical.PropStatus, ical.PropTransparency, ical.PropComment,
}

// NewEvent is an event as a reader writes it in JSON.
type NewEvent struct {
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
	Location    string `json:"location,omitempty"`
	// Start and End are local times in TZ (2026-12-15T10:00, seconds
	// optional) or RFC 3339 times; for all-day events, dates, End exclusive
	// and defaulting to the day after Start.
	Start  string `json:"start"`
	End    string `json:"end,omitempty"`
	TZ     string `json:"tz,omitempty"`
	AllDay bool   `json:"all_day,omitempty"`
	// RRule is an RFC 5545 recurrence rule, e.g. FREQ=WEEKLY;COUNT=4.
	RRule string `json:"rrule,omitempty"`
	// Status is confirmed, tentative or cancelled; Transparency is opaque
	// (busy, the default) or transparent (free).
	Status       string `json:"status,omitempty"`
	Transparency string `json:"transparency,omitempty"`
}

// Created is the answer to a create: the event as read back through the
// normal read path, and any iCalendar properties that were dropped.
type Created struct {
	Event   *Event   `json:"event"`
	Ignored []string `json:"ignored,omitempty"`
}

// VEvent builds the VEVENT for n.
func (n NewEvent) VEvent() (*ical.Component, error) {
	invalid := func(format string, args ...any) (*ical.Component, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrInvalidEvent}, args...)...)
	}

	loc, err := loadTZ(n.TZ)
	if err != nil {
		return nil, err
	}

	ev := ical.NewEvent()

	if n.AllDay {
		start, err := time.ParseInLocation(time.DateOnly, n.Start, time.UTC)
		if err != nil {
			return invalid("start must be YYYY-MM-DD for an all-day event")
		}

		end := start.AddDate(0, 0, 1)
		if n.End != "" {
			if end, err = time.ParseInLocation(time.DateOnly, n.End, time.UTC); err != nil {
				return invalid("end must be YYYY-MM-DD for an all-day event")
			}
		}

		if !end.After(start) {
			return invalid("end must be after start (the end date is exclusive)")
		}

		ev.Props.SetDate(ical.PropDateTimeStart, start)
		ev.Props.SetDate(ical.PropDateTimeEnd, end)
	} else {
		start, err := parseLocal(n.Start, loc)
		if err != nil {
			return invalid("start: %v", err)
		}

		if n.End == "" {
			return invalid("end is required for a timed event")
		}

		end, err := parseLocal(n.End, loc)
		if err != nil {
			return invalid("end: %v", err)
		}

		if end.Before(start) {
			return invalid("end must not be before start")
		}

		ev.Props.SetDateTime(ical.PropDateTimeStart, start.In(loc))
		ev.Props.SetDateTime(ical.PropDateTimeEnd, end.In(loc))
	}

	for name, v := range map[string]string{ical.PropSummary: n.Summary, ical.PropDescription: n.Description, ical.PropLocation: n.Location} {
		if v != "" {
			ev.Props.SetText(name, v)
		}
	}

	if n.RRule != "" {
		ev.Props.Set(&ical.Prop{Name: ical.PropRecurrenceRule, Params: ical.Params{}, Value: n.RRule})
	}

	if n.Status != "" {
		ev.Props.SetText(ical.PropStatus, strings.ToUpper(n.Status))
	}

	if n.Transparency != "" {
		ev.Props.SetText(ical.PropTransparency, strings.ToUpper(n.Transparency))
	}

	return ev.Component, nil
}

func loadTZ(tz string) (*time.Location, error) {
	if tz == "" {
		return time.UTC, nil
	}

	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "Local" {
		return nil, fmt.Errorf("%w: tz must be an IANA name such as Europe/Paris", ErrInvalidEvent)
	}

	return loc, nil
}

func parseLocal(v string, loc *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}

	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return t, nil
		}
	}

	return time.Time{}, errors.New("want 2006-01-02T15:04 (in tz) or an RFC 3339 time")
}

// ParseICS reads the one VEVENT of an iCalendar document. VTIMEZONEs are
// skipped: TZIDs must be IANA names.
func ParseICS(data []byte) (*ical.Component, error) {
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("%w: parse iCalendar: %w", ErrInvalidEvent, err)
	}

	var found *ical.Component

	for _, child := range cal.Children {
		switch child.Name {
		case ical.CompEvent:
			if found != nil {
				return nil, fmt.Errorf("%w: one VEVENT per request", ErrInvalidEvent)
			}

			found = child
		case ical.CompTimezone:
		default:
			return nil, fmt.Errorf("%w: %s is not supported", ErrInvalidEvent, child.Name)
		}
	}

	if found == nil {
		return nil, fmt.Errorf("%w: no VEVENT", ErrInvalidEvent)
	}

	return found, nil
}

// prepare checks a VEVENT and completes it the way the web client does for
// a new event: UID, DTSTAMP and SEQUENCE:0 when missing, DURATION turned
// into DTEND, and a DTEND equal to the default dropped. It returns the
// names of unsupported properties it dropped.
func prepare(in *ical.Component, now time.Time) (*ical.Component, []string, error) {
	invalid := func(format string, args ...any) (*ical.Component, []string, error) {
		return nil, nil, fmt.Errorf("%w: "+format, append([]any{ErrInvalidEvent}, args...)...)
	}

	if in.Props.Get(ical.PropAttendee) != nil || in.Props.Get(ical.PropOrganizer) != nil {
		return nil, nil, ErrAttendees
	}

	if in.Props.Get(ical.PropRecurrenceID) != nil {
		return invalid("RECURRENCE-ID: editing one occurrence of a series is not supported")
	}

	if len(in.Children) > 0 {
		return invalid("%s inside VEVENT is not supported; the calendar's default notifications apply", in.Children[0].Name)
	}

	ev := ical.NewEvent()

	var ignored []string

	for name, props := range in.Props {
		switch {
		case strings.HasPrefix(name, "X-PM-"):
			return invalid("%s is a Proton-internal property", name)
		case slices.Contains(supportedProps, name):
			ev.Props[name] = slices.Clone(props)
		default:
			ignored = append(ignored, name)
		}
	}

	slices.Sort(ignored)

	for _, name := range []string{ical.PropUID, ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropDuration, ical.PropRecurrenceRule, ical.PropSequence, ical.PropStatus, ical.PropTransparency, ical.PropDateTimeStamp, ical.PropCreated} {
		if len(ev.Props[name]) > 1 {
			return invalid("more than one %s", name)
		}
	}

	dtstart := ev.Props.Get(ical.PropDateTimeStart)
	if dtstart == nil {
		return invalid("DTSTART is required")
	}

	allDay := isDate(dtstart)

	for _, name := range []string{ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropExceptionDates} {
		for _, p := range ev.Props[name] {
			if err := checkTime(&p, allDay); err != nil {
				return invalid("%s: %v", name, err)
			}
		}
	}

	vev := ical.Event{Component: ev.Component}

	start, err := vev.DateTimeStart(time.UTC)
	if err != nil {
		return invalid("DTSTART: %v", err)
	}

	end, err := vev.DateTimeEnd(time.UTC)
	if err != nil {
		return invalid("DTEND or DURATION: %v", err)
	}

	if dtend := ev.Props.Get(ical.PropDateTimeEnd); dtend != nil && isDate(dtend) != allDay {
		return invalid("DTSTART and DTEND must both be dates or both be times")
	}

	if end.Before(start) || (allDay && !end.After(start)) {
		return invalid("the event ends before it starts")
	}

	if ev.Props.Get(ical.PropDuration) != nil {
		ev.Props.Del(ical.PropDuration)

		p := ical.NewProp(ical.PropDateTimeEnd)
		if allDay {
			p.SetDate(end)
		} else {
			p.SetDateTime(end.In(locOf(dtstart)))
		}

		ev.Props.Set(p)
	}

	// The web client leaves out a DTEND that says no more than DTSTART does.
	if (allDay && end.Sub(start) <= 24*time.Hour) || (!allDay && end.Equal(start)) {
		ev.Props.Del(ical.PropDateTimeEnd)
	}

	if rr := ev.Props.Get(ical.PropRecurrenceRule); rr != nil {
		if _, err := rrule.StrToROption(rr.Value); err != nil {
			return invalid("RRULE: %v", err)
		}
	}

	if st := ev.Props.Get(ical.PropStatus); st != nil {
		st.Value = strings.ToUpper(st.Value)
		if !slices.Contains([]string{"CONFIRMED", "TENTATIVE", "CANCELLED"}, st.Value) {
			return invalid("status must be confirmed, tentative or cancelled")
		}
	}

	if tr := ev.Props.Get(ical.PropTransparency); tr != nil {
		tr.Value = strings.ToUpper(tr.Value)
		if tr.Value != "OPAQUE" && tr.Value != "TRANSPARENT" {
			return invalid("transparency must be opaque or transparent")
		}
	}

	if ev.Props.Get(ical.PropUID) == nil || ev.Props.Get(ical.PropUID).Value == "" {
		ev.Props.SetText(ical.PropUID, newUID())
	}

	if ev.Props.Get(ical.PropDateTimeStamp) == nil {
		ev.Props.SetDateTime(ical.PropDateTimeStamp, now.UTC().Truncate(time.Second))
	}

	if ev.Props.Get(ical.PropSequence) == nil {
		ev.Props.Set(&ical.Prop{Name: ical.PropSequence, Params: ical.Params{}, Value: "0"})
	}

	return ev.Component, ignored, nil
}

// checkTime requires an IANA TZID or UTC on times; floating times would be
// placed by whoever reads them.
func checkTime(p *ical.Prop, allDay bool) error {
	if isDate(p) {
		if !allDay {
			return errors.New("a date in a timed event")
		}

		return nil
	}

	if allDay {
		return errors.New("a time in an all-day event")
	}

	if strings.HasSuffix(p.Value, "Z") {
		return nil
	}

	tzid := p.Params.Get(ical.PropTimezoneID)
	if tzid == "" {
		return errors.New("floating times are not supported: give a TZID or a UTC time")
	}

	if _, err := loadTZ(tzid); err != nil {
		return fmt.Errorf("TZID %q is not an IANA time zone", tzid)
	}

	return nil
}

func locOf(p *ical.Prop) *time.Location {
	if loc, err := time.LoadLocation(p.Params.Get(ical.PropTimezoneID)); err == nil && !strings.HasSuffix(p.Value, "Z") {
		return loc
	}

	return time.UTC
}

// newUID makes a UID of 21 random bytes, as Proton's clients do, under this
// service's own name.
func newUID() string {
	b := make([]byte, 21)
	_, _ = rand.Read(b)

	return base64.RawURLEncoding.EncodeToString(b) + "@proton-local-api"
}

// eventPart is a part as the sync endpoint takes it.
type eventPart struct {
	Type      int
	Data      string
	Signature string
}

// eventData is a new event as the web client sends it: default
// notifications (null), no color, no attendees.
type eventData struct {
	Permissions           int
	IsPersonalSingleEdit  bool
	Notifications         []struct{}
	Color                 *string
	VideoConferencingData *struct{}
	SharedKeyPacket       string
	SharedEventContent    []eventPart
	CalendarKeyPacket     string      `json:",omitempty"`
	CalendarEventContent  []eventPart `json:",omitempty"`
	Attendees             []struct{}
}

type syncCreate struct {
	Overwrite int
	Event     eventData
}

type syncReq struct {
	MemberID string
	Events   []syncCreate
}

type syncRes struct {
	Responses []struct {
		Index    int
		Response struct {
			Code  proton.Code
			Error string
			Event *proton.CalendarEvent
		}
	}
}

// CreateEvent creates vevent in a calendar and returns it as the normal
// read path reads it back from Proton's answer.
func (s *Service) CreateEvent(ctx context.Context, calID string, vevent *ical.Component) (*Created, error) {
	if s.w == nil {
		return nil, session.ErrWritesDisabled
	}

	ev, ignored, err := prepare(vevent, time.Now())
	if err != nil {
		return nil, err
	}

	cals, err := s.Calendars(ctx)
	if err != nil {
		return nil, err
	}

	i := slices.IndexFunc(cals, func(c Calendar) bool { return c.ID == calID })
	if i < 0 {
		return nil, ErrNotFound
	}

	if cals[i].Type != "normal" {
		return nil, ErrReadOnly
	}

	u, keys, err := s.unlocked(ctx, calID)
	if err != nil {
		return nil, err
	}

	if u.perms&permWrite == 0 {
		return nil, ErrReadOnly
	}

	data, err := encryptEvent(ev, u, keys)
	if err != nil {
		return nil, err
	}

	req := syncReq{MemberID: u.memberID, Events: []syncCreate{{Event: data}}}

	var res syncRes
	if err := s.w.Write(ctx, http.MethodPut, "/calendar/v1/"+url.PathEscape(calID)+"/events/sync", req, &res); err != nil {
		return nil, err
	}

	if len(res.Responses) != 1 {
		return nil, fmt.Errorf("event sync answered %d responses for one event", len(res.Responses))
	}

	r := res.Responses[0].Response
	if r.Code != proton.SuccessCode || r.Event == nil {
		return nil, &proton.APIError{Status: http.StatusUnprocessableEntity, Code: r.Code, Message: cmp.Or(r.Error, "event was not created")}
	}

	loc := locOf(ev.Props.Get(ical.PropDateTimeStart))

	parts, err := decryptEvent(*r.Event, addressSeal{}, u, keys)
	if err != nil {
		return nil, fmt.Errorf("created event %s, but reading it back failed: %w", r.Event.ID, err)
	}

	out, err := buildEvent(*r.Event, parts, loc)
	if err != nil {
		return nil, fmt.Errorf("created event %s, but reading it back failed: %w", r.Event.ID, err)
	}

	return &Created{Event: out, Ignored: ignored}, nil
}

// encryptEvent splits ev into its parts, encrypts and signs them.
func encryptEvent(ev *ical.Component, u *unlocked, keys *session.Keys) (eventData, error) {
	addr, ok := keys.AddressByEmail(u.email)
	if !ok {
		return eventData{}, fmt.Errorf("calendar member %s is not an address of this account", u.email)
	}

	signer, err := keys.AddressKeyRing(addr.ID)
	if err != nil {
		return eventData{}, err
	}

	if u.primaryKey.PrivateKey == "" {
		return eventData{}, errors.New("the calendar has no primary key")
	}

	calKey, err := crypto.NewKeyFromArmored(u.primaryKey.PrivateKey)
	if err != nil {
		return eventData{}, fmt.Errorf("read the calendar's primary key: %w", err)
	}

	pub, err := calKey.ToPublic()
	if err != nil {
		return eventData{}, err
	}

	calKR, err := crypto.NewKeyRing(pub)
	if err != nil {
		return eventData{}, err
	}

	sharedSigned := encodePart(ev, sharedSignedProps)
	sharedEncrypted := encodePart(ev, sharedEncryptedProps)
	calendarSigned := encodePart(ev, calendarSignedProps)
	calendarEncrypted := encodePart(ev, calendarEncryptedProps)

	if !sharedSigned.more {
		return eventData{}, errors.New("shared signed part is empty")
	}

	sign := func(data string) (eventPart, error) {
		sig, err := signer.SignDetached(crypto.NewPlainMessage([]byte(data)))
		if err != nil {
			return eventPart{}, fmt.Errorf("sign part: %w", err)
		}

		armored, err := sig.GetArmored()

		return eventPart{Type: partSigned, Data: data, Signature: armored}, err
	}

	encrypt := func(data string, sk *crypto.SessionKey) (eventPart, error) {
		p, err := sign(data)
		if err != nil {
			return p, err
		}

		enc, err := sk.Encrypt(crypto.NewPlainMessage([]byte(data)))
		if err != nil {
			return p, fmt.Errorf("encrypt part: %w", err)
		}

		p.Type, p.Data = partEncryptedSigned, base64.StdEncoding.EncodeToString(enc)

		return p, nil
	}

	seal := func() (*crypto.SessionKey, string, error) {
		sk, err := crypto.GenerateSessionKey()
		if err != nil {
			return nil, "", err
		}

		kp, err := calKR.EncryptSessionKey(sk)
		if err != nil {
			return nil, "", fmt.Errorf("seal session key: %w", err)
		}

		return sk, base64.StdEncoding.EncodeToString(kp), nil
	}

	data := eventData{Permissions: defaultAttendeePermissions, Attendees: []struct{}{}}

	sharedSK, kp, err := seal()
	if err != nil {
		return eventData{}, err
	}

	data.SharedKeyPacket = kp

	signed, err := sign(sharedSigned.data)
	if err != nil {
		return eventData{}, err
	}

	encrypted, err := encrypt(sharedEncrypted.data, sharedSK)
	if err != nil {
		return eventData{}, err
	}

	data.SharedEventContent = []eventPart{signed, encrypted}

	if calendarSigned.more {
		part, err := sign(calendarSigned.data)
		if err != nil {
			return eventData{}, err
		}

		data.CalendarEventContent = append(data.CalendarEventContent, part)
	}

	if calendarEncrypted.more {
		calSK, kp, err := seal()
		if err != nil {
			return eventData{}, err
		}

		part, err := encrypt(calendarEncrypted.data, calSK)
		if err != nil {
			return eventData{}, err
		}

		data.CalendarKeyPacket = kp
		data.CalendarEventContent = append(data.CalendarEventContent, part)
	}

	return data, nil
}

type encodedPart struct {
	data string
	// more is set when the part holds anything beyond UID and DTSTAMP.
	more bool
}

// encodePart serializes a VCALENDAR holding a VEVENT with the given
// properties of ev. Lines are folded at 75 octets and the last line has no
// line break, as the web client writes parts.
func encodePart(ev *ical.Component, names []string) encodedPart {
	out := ical.NewEvent()
	more := false

	for name, props := range ev.Props {
		if !slices.Contains(names, name) {
			continue
		}

		out.Props[name] = props

		if name != ical.PropUID && name != ical.PropDateTimeStamp {
			more = true
		}
	}

	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, prodID)
	cal.Children = append(cal.Children, out.Component)

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		// prepare has checked what the encoder checks.
		panic(fmt.Sprintf("encode event part: %v", err))
	}

	return encodedPart{data: strings.TrimSuffix(fold(buf.String()), "\r\n"), more: more}
}

// fold breaks content lines longer than 75 octets (RFC 5545, 3.1), never
// inside a UTF-8 sequence.
func fold(s string) string {
	var b strings.Builder

	for _, line := range strings.SplitAfter(s, "\r\n") {
		content := strings.TrimSuffix(line, "\r\n")
		limit := 75

		for len(content) > limit {
			cut := limit
			for cut > 0 && !utf8.RuneStart(content[cut]) {
				cut--
			}

			b.WriteString(content[:cut])
			b.WriteString("\r\n ")
			content = content[cut:]
			limit = 74
		}

		b.WriteString(content)

		if strings.HasSuffix(line, "\r\n") {
			b.WriteString("\r\n")
		}
	}

	return b.String()
}
