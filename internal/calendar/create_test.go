package calendar_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/emersion/go-ical"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

// setupWrites logs in with writes allowed (or not) and no index, so reads
// are live. permissions, when set, replaces the member's permissions.
func setupWrites(t *testing.T, allow bool, permissions proton.CalendarPermissions) *fixture {
	t.Helper()

	env := protontest.New(t)
	addrKR := env.AddressKeyRing(t)
	cal := env.AddCalendar(t, "Work", addrKR)

	if permissions != 0 {
		cal.Members[0].Permissions = permissions
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
		AllowWrites:       allow,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if _, err := sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	return &fixture{env: env, sess: sess, svc: calendar.New(sess).WithWriter(sess), cal: cal, addrKR: addrKR}
}

func (f *fixture) create(t *testing.T, n calendar.NewEvent) *calendar.Created {
	t.Helper()

	vevent, err := n.VEvent()
	if err != nil {
		t.Fatal(err)
	}

	c, err := f.svc.CreateEvent(context.Background(), f.cal.ID, vevent)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// syncPayload is the last event sync request, with its parts decrypted
// where they are encrypted.
type syncPayload struct {
	MemberID string
	Events   []struct {
		Overwrite int
		Event     map[string]json.RawMessage
	}
}

func lastSync(t *testing.T, env *protontest.Env) syncPayload {
	t.Helper()

	syncs := env.Writes.EventSyncs()
	if len(syncs) == 0 {
		t.Fatal("no event sync reached Proton")
	}

	var p syncPayload
	if err := json.Unmarshal([]byte(syncs[len(syncs)-1]), &p); err != nil {
		t.Fatal(err)
	}

	return p
}

func parts(t *testing.T, raw json.RawMessage) []proton.CalendarEventPart {
	t.Helper()

	var out []proton.CalendarEventPart
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}

	return out
}

func TestCreateTimedEventRoundTrip(t *testing.T) {
	f := setupWrites(t, true, 0)

	desc := "Bring the forms, the insurance card; and the list of questions. " + strings.Repeat("Long line ", 12) + "\nSecond line: ünïcödé."

	c := f.create(t, calendar.NewEvent{
		Summary:      "Dentist",
		Description:  desc,
		Location:     "Rue de Rivoli, Paris",
		Start:        "2026-12-15T10:00",
		End:          "2026-12-15T11:30",
		TZ:           "Europe/Paris",
		Status:       "tentative",
		Transparency: "transparent",
	})

	ev := c.Event
	if ev.Summary != "Dentist" || ev.Description != desc || ev.Location != "Rue de Rivoli, Paris" || ev.AllDay ||
		!ev.Start.Equal(utc("2026-12-15T09:00:00Z")) || !ev.End.Equal(utc("2026-12-15T10:30:00Z")) ||
		ev.StartTZ != "Europe/Paris" || ev.Status != "TENTATIVE" || !ev.Transparent || ev.RRule != "" ||
		ev.Organizer != nil || len(ev.Attendees) != 0 || !strings.HasSuffix(ev.UID, "@proton-local-api") {
		t.Fatalf("created: %+v", ev)
	}

	if ev.Verification != calendar.Verified {
		t.Fatalf("verification %s", ev.Verification)
	}

	// The normal read path sees the same event.
	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-14T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil || len(r.Errors) != 0 || len(r.Events) != 1 || r.Events[0].ID != ev.ID || r.Events[0].Verification != calendar.Verified ||
		r.Events[0].Description != desc || len(r.Occurrences) != 1 {
		t.Fatalf("read back: %+v %v", r, err)
	}

	p := lastSync(t, f.env)
	if p.MemberID != f.cal.Members[0].ID || len(p.Events) != 1 || p.Events[0].Overwrite != 0 {
		t.Fatalf("sync: %+v", p)
	}

	e := p.Events[0].Event
	for field, want := range map[string]string{
		"Permissions": "1", "IsPersonalSingleEdit": "false", "Notifications": "null", "Color": "null", "Attendees": "[]",
	} {
		if got := string(e[field]); got != want {
			t.Errorf("%s = %s, want %s", field, got, want)
		}
	}

	for _, absent := range []string{"AttendeesEventContent", "CalendarKeyPacket", "AddedProtonAttendees", "IsOrganizer"} {
		if _, ok := e[absent]; ok {
			t.Errorf("payload has %s", absent)
		}
	}

	shared := parts(t, e["SharedEventContent"])
	if len(shared) != 2 || shared[0].Type != proton.CalendarEventTypeSigned ||
		shared[1].Type != proton.CalendarEventTypeSigned|proton.CalendarEventTypeEncrypted {
		t.Fatalf("shared parts: %+v", shared)
	}

	signed := shared[0].Data
	if !strings.Contains(signed, "DTSTART;TZID=Europe/Paris:20261215T100000\r\n") || !strings.Contains(signed, "SEQUENCE:0") ||
		strings.Contains(signed, "Dentist") || strings.Contains(signed, "SUMMARY") || strings.HasSuffix(signed, "\r\n") {
		t.Fatalf("shared signed part:\n%s", signed)
	}

	for _, line := range strings.Split(signed, "\r\n") {
		if len(line) > 75 {
			t.Errorf("unfolded line: %q", line)
		}
	}

	cal := parts(t, e["CalendarEventContent"])
	if len(cal) != 1 || cal[0].Type != proton.CalendarEventTypeSigned || !strings.Contains(cal[0].Data, "STATUS:TENTATIVE") ||
		!strings.Contains(cal[0].Data, "TRANSP:TRANSPARENT") {
		t.Fatalf("calendar parts: %+v", cal)
	}

	// Summary and description travel only encrypted, sealed to the calendar
	// key, with the signature by the member's address key.
	var kp string
	if err := json.Unmarshal(e["SharedKeyPacket"], &kp); err != nil {
		t.Fatal(err)
	}

	plain := decryptWithCalendar(t, f, kp, shared[1].Data)
	if !strings.Contains(plain, "SUMMARY:Dentist") || !strings.Contains(plain, `Bring the forms\, the insurance card\; and`) {
		t.Fatalf("shared encrypted part:\n%s", plain)
	}
}

func decryptWithCalendar(t *testing.T, f *fixture, keyPacket, data string) string {
	t.Helper()

	cals, err := f.svc.Calendars(context.Background())
	if err != nil || len(cals) != 1 {
		t.Fatal(err)
	}

	pass, err := f.cal.Passphrase.Decrypt(f.cal.Members[0].ID, f.addrKR)
	if err != nil {
		t.Fatal(err)
	}

	calKR, err := f.cal.Keys.Unlock(pass)
	if err != nil {
		t.Fatal(err)
	}

	kp, _ := base64.StdEncoding.DecodeString(keyPacket)

	sk, err := calKR.DecryptSessionKey(kp)
	if err != nil {
		t.Fatal(err)
	}

	enc, _ := base64.StdEncoding.DecodeString(data)

	dec, err := sk.Decrypt(enc)
	if err != nil {
		t.Fatal(err)
	}

	return dec.GetString()
}

func TestCreateAllDayEvents(t *testing.T) {
	f := setupWrites(t, true, 0)

	one := f.create(t, calendar.NewEvent{Summary: "Holiday", Start: "2026-12-24", AllDay: true}).Event
	if !one.AllDay || one.Start.Format(time.DateOnly) != "2026-12-24" || one.End.Format(time.DateOnly) != "2026-12-25" ||
		one.Verification != calendar.Verified {
		t.Fatalf("one day: %+v", one)
	}

	if signed := parts(t, lastSync(t, f.env).Events[0].Event["SharedEventContent"])[0].Data; !strings.Contains(signed, "DTSTART;VALUE=DATE:20261224") ||
		strings.Contains(signed, "DTEND") {
		t.Fatalf("one-day signed part (DTEND is left out, as the web client does):\n%s", signed)
	}

	trip := f.create(t, calendar.NewEvent{Summary: "Trip", Start: "2026-12-26", End: "2026-12-29", AllDay: true, TZ: "America/St_Johns"}).Event
	if !trip.AllDay || trip.End.Format(time.DateOnly) != "2026-12-29" {
		t.Fatalf("trip: %+v", trip)
	}

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-20T00:00:00Z"), utc("2027-01-01T00:00:00Z"), time.UTC)
	if err != nil || len(r.Errors) != 0 || len(r.Occurrences) != 2 || !r.Occurrences[0].AllDay {
		t.Fatalf("read back: %+v %v", r, err)
	}
}

func TestCreateRecurringFromICS(t *testing.T) {
	f := setupWrites(t, true, 0)

	ics := strings.Join([]string{
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Someone//EN", "METHOD:PUBLISH",
		"BEGIN:VTIMEZONE", "TZID:America/New_York",
		"BEGIN:STANDARD", "DTSTART:19701101T020000", "TZOFFSETFROM:-0400", "TZOFFSETTO:-0500", "END:STANDARD",
		"END:VTIMEZONE",
		"BEGIN:VEVENT", "UID:weekly-sync@example.com", "DTSTAMP:20261201T000000Z",
		"DTSTART;TZID=America/New_York:20261216T093000", "DURATION:PT45M",
		"RRULE:FREQ=WEEKLY;COUNT=3", "SUMMARY:Weekly sync", "CATEGORIES:WORK", "X-FOO:bar", "COMMENT:private note",
		"END:VEVENT", "END:VCALENDAR", "",
	}, "\r\n")

	vevent, err := calendar.ParseICS([]byte(ics))
	if err != nil {
		t.Fatal(err)
	}

	c, err := f.svc.CreateEvent(context.Background(), f.cal.ID, vevent)
	if err != nil {
		t.Fatal(err)
	}

	if c.Event.UID != "weekly-sync@example.com" || c.Event.RRule != "FREQ=WEEKLY;COUNT=3" || c.Event.Verification != calendar.Verified ||
		c.Event.End.Sub(c.Event.Start) != 45*time.Minute || strings.Join(c.Ignored, ",") != "CATEGORIES,X-FOO" {
		t.Fatalf("created: %+v ignored %v", c.Event, c.Ignored)
	}

	// COMMENT is the one property that goes in the calendar encrypted part,
	// under its own session key.
	e := lastSync(t, f.env).Events[0].Event
	if _, ok := e["CalendarKeyPacket"]; !ok || len(parts(t, e["CalendarEventContent"])) != 1 {
		t.Fatalf("calendar encrypted part missing: %s / %s", e["CalendarKeyPacket"], e["CalendarEventContent"])
	}

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-14T00:00:00Z"), utc("2027-01-14T00:00:00Z"), time.UTC)
	if err != nil || len(r.Errors) != 0 || len(r.Occurrences) != 3 {
		t.Fatalf("occurrences: %+v %v", r, err)
	}

	if got := r.Occurrences[2].Start; !got.Equal(utc("2026-12-30T14:30:00Z")) {
		t.Fatalf("third occurrence at %s", got)
	}
}

func TestCreateRefusesAttendees(t *testing.T) {
	f := setupWrites(t, true, 0)

	for _, extra := range []string{
		"ATTENDEE;CN=Ana:mailto:ana@example.com",
		"ORGANIZER:mailto:" + f.env.Email,
	} {
		ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:x@test\r\nDTSTAMP:20261201T000000Z\r\n" +
			"DTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\n" + extra + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

		vevent, err := calendar.ParseICS([]byte(ics))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := f.svc.CreateEvent(context.Background(), f.cal.ID, vevent); !errors.Is(err, calendar.ErrAttendees) {
			t.Errorf("%s: %v", extra, err)
		}
	}

	if n := len(f.env.Writes.EventSyncs()); n != 0 {
		t.Fatalf("%d refused events reached Proton", n)
	}
}

func TestCreateChecks(t *testing.T) {
	f := setupWrites(t, true, 0)

	for name, n := range map[string]calendar.NewEvent{
		"end before start": {Start: "2026-12-15T10:00", End: "2026-12-15T09:00"},
		"timed, no end":    {Start: "2026-12-15T10:00"},
		"bad start":        {Start: "tomorrow", End: "2026-12-15T09:00"},
		"bad tz":           {Start: "2026-12-15T10:00", End: "2026-12-15T11:00", TZ: "Mars/Olympus"},
		"local tz":         {Start: "2026-12-15T10:00", End: "2026-12-15T11:00", TZ: "Local"},
		"all-day times":    {Start: "2026-12-15T10:00", AllDay: true},
		"all-day reversed": {Start: "2026-12-15", End: "2026-12-14", AllDay: true},
		"bad rrule":        {Start: "2026-12-15T10:00", End: "2026-12-15T11:00", RRule: "FREQ=SOMETIMES"},
		"bad status":       {Start: "2026-12-15T10:00", End: "2026-12-15T11:00", Status: "maybe"},
		"bad transparency": {Start: "2026-12-15T10:00", End: "2026-12-15T11:00", Transparency: "glass"},
	} {
		vevent, err := n.VEvent()
		if err == nil {
			_, err = f.svc.CreateEvent(context.Background(), f.cal.ID, vevent)
		}

		if !errors.Is(err, calendar.ErrInvalidEvent) {
			t.Errorf("%s: %v", name, err)
		}
	}

	head := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\n"
	ev := func(lines ...string) string {
		return head + "BEGIN:VEVENT\r\nUID:x@test\r\nDTSTAMP:20261201T000000Z\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}

	for name, ics := range map[string]string{
		"not iCalendar":   "hello",
		"no event":        head + "BEGIN:VTODO\r\nUID:x\r\nDTSTAMP:20261201T000000Z\r\nEND:VTODO\r\nEND:VCALENDAR\r\n",
		"two events":      strings.Replace(ev("DTSTART:20261215T090000Z"), "END:VCALENDAR", "BEGIN:VEVENT\r\nUID:y@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR", 1),
		"no start":        ev("SUMMARY:x"),
		"floating":        ev("DTSTART:20261215T090000", "DTEND:20261215T100000"),
		"windows tz":      ev("DTSTART;TZID=W. Europe Standard Time:20261215T090000"),
		"mixed types":     ev("DTSTART;VALUE=DATE:20261215", "DTEND:20261216T100000Z"),
		"occurrence edit": ev("DTSTART:20261215T090000Z", "RECURRENCE-ID:20261215T090000Z"),
		"alarm":           ev("DTSTART:20261215T090000Z", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT10M", "END:VALARM"),
		"proton internal": ev("DTSTART:20261215T090000Z", "X-PM-SESSION-KEY:abc"),
	} {
		vevent, err := calendar.ParseICS([]byte(ics))
		if err == nil {
			_, err = f.svc.CreateEvent(context.Background(), f.cal.ID, vevent)
		}

		if !errors.Is(err, calendar.ErrInvalidEvent) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if _, err := f.svc.CreateEvent(context.Background(), "no-such-calendar", mustVEvent(t)); !errors.Is(err, calendar.ErrNotFound) {
		t.Errorf("unknown calendar: %v", err)
	}

	if n := len(f.env.Writes.EventSyncs()); n != 0 {
		t.Fatalf("%d refused events reached Proton", n)
	}
}

func mustVEvent(t *testing.T) *ical.Component {
	t.Helper()

	v, err := calendar.NewEvent{Summary: "x", Start: "2026-12-15T10:00", End: "2026-12-15T11:00"}.VEvent()
	if err != nil {
		t.Fatal(err)
	}

	return v
}

func TestCreateGates(t *testing.T) {
	ctx := context.Background()

	off := setupWrites(t, false, 0)
	if _, err := off.svc.CreateEvent(ctx, off.cal.ID, mustVEvent(t)); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	if _, err := calendar.New(off.sess).CreateEvent(ctx, off.cal.ID, mustVEvent(t)); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("no writer: %v", err)
	}

	// READ and AVAILABILITY only.
	ro := setupWrites(t, true, 32|64)
	if _, err := ro.svc.CreateEvent(ctx, ro.cal.ID, mustVEvent(t)); !errors.Is(err, calendar.ErrReadOnly) {
		t.Fatalf("read-only member: %v", err)
	}

	ro.sess.Seal()

	if _, err := ro.svc.CreateEvent(ctx, ro.cal.ID, mustVEvent(t)); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("sealed: %v", err)
	}

	for _, env := range []*protontest.Env{off.env, ro.env} {
		if n := len(env.Writes.EventSyncs()); n != 0 {
			t.Fatalf("%d refused events reached Proton", n)
		}
	}
}

// A created event reaches the index through the calendar's model events,
// like any other change: no special case inserts it.
func TestCreatedEventReachesIndexThroughModelEvents(t *testing.T) {
	f := &syncFixture{fixture: &fixture{}, stateDir: t.TempDir(), writes: true}
	f.env = protontest.New(t)
	f.addrKR = f.env.AddressKeyRing(t)
	f.cal = f.env.AddCalendar(t, "Work", f.addrKR)
	f.start(t)

	if _, err := f.sess.Login(context.Background(), f.env.Username, f.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	f.awaitLoop(t)

	if r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z"); len(r.Occurrences) != 0 {
		t.Fatalf("calendar not empty: %v", summaries(r))
	}

	changes, stop := f.loop.Subscribe()
	defer stop()

	c := f.create(t, calendar.NewEvent{Summary: "Review", Start: "2026-12-16T15:00:00Z", End: "2026-12-16T16:00:00Z"})

	f.env.Calendars.ResetRequests()

	// Until the next tick the index does not know the event.
	if r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z"); len(r.Occurrences) != 0 {
		t.Fatalf("event appeared before the model events were read: %v", summaries(r))
	}

	f.sync(t)

	r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")
	if got := summaries(r); len(got) != 1 || got[0] != "Review" || r.Events[0].ID != c.Event.ID || r.Events[0].Verification != calendar.Verified {
		t.Fatalf("after sync: %v", got)
	}

	if len(f.rangeRequests()) != 0 || len(f.requests("/events/"+c.Event.ID)) != 1 {
		t.Fatalf("the event should come from its model event: %v", f.env.Calendars.Requests())
	}

	select {
	case ch := <-changes:
		if ch.Kind != eventloop.KindCalendarEvent || ch.Action != eventloop.ActionCreate || ch.EventID != c.Event.ID {
			t.Fatalf("change: %+v", ch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no change published")
	}
}
