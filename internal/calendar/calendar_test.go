package calendar_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-ical"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

type fixture struct {
	env    *protontest.Env
	sess   *session.Manager
	svc    *calendar.Service
	cal    *protontest.Calendar
	addrKR *crypto.KeyRing
}

func setup(t *testing.T) *fixture {
	t.Helper()

	env := protontest.New(t)
	addrKR := env.AddressKeyRing(t)
	cal := env.AddCalendar(t, "Work", addrKR)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if _, err := sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	return &fixture{env: env, sess: sess, svc: calendar.New(sess), cal: cal, addrKR: addrKR}
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}

	return t
}

func TestCalendarsList(t *testing.T) {
	f := setup(t)

	cals, err := f.svc.Calendars(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// The fake, like Proton, puts name, color, display and flags on the member.
	if len(cals) != 1 || cals[0].ID != f.cal.ID || cals[0].Name != "Work" || !cals[0].Active || cals[0].Type != "normal" ||
		cals[0].Color != "#8080FF" || !cals[0].Display {
		t.Fatalf("calendars: %+v", cals)
	}
}

func TestSingleEventDecryptsAndMerges(t *testing.T) {
	f := setup(t)

	id := f.cal.AddEvent(t, protontest.EventFixture{
		Props: fmt.Sprintf(`
UID:single-1@test
DTSTAMP:20261201T000000Z
DTSTART;TZID=Europe/Paris:20261215T100000
DTEND;TZID=Europe/Paris:20261215T113000
SUMMARY:Design review
DESCRIPTION:Bring the calendar notes
LOCATION:Room 4
STATUS:CONFIRMED
ORGANIZER;CN=Me:mailto:%s
ATTENDEE;CN=Ana;ROLE=REQ-PARTICIPANT:mailto:ana@example.com
ATTENDEE;CN=Ben:mailto:ben@example.com
COMMENT:calendar-only note
`, f.env.Email),
		Attendees: map[string]proton.CalendarAttendeeStatus{
			"ana@example.com": proton.CalendarAttendeeStatusYes,
			"ben@example.com": proton.CalendarAttendeeStatusNo,
		},
	})

	paris, _ := time.LoadLocation("Europe/Paris")

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), paris)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Errors) != 0 {
		t.Fatalf("errors: %+v", r.Errors)
	}

	if len(r.Events) != 1 {
		t.Fatalf("got %d events", len(r.Events))
	}

	ev := r.Events[0]
	if ev.ID != id || ev.UID != "single-1@test" || ev.Summary != "Design review" || ev.Location != "Room 4" ||
		ev.Description != "Bring the calendar notes" || ev.Status != "CONFIRMED" {
		t.Fatalf("event fields: %+v", ev)
	}

	if !ev.Start.Equal(utc("2026-12-15T09:00:00Z")) || !ev.End.Equal(utc("2026-12-15T10:30:00Z")) || ev.StartTZ != "Europe/Paris" {
		t.Fatalf("times: %v %v %q", ev.Start, ev.End, ev.StartTZ)
	}

	if ev.Verification != calendar.Verified {
		t.Fatalf("verification %q", ev.Verification)
	}

	if ev.Organizer == nil || ev.Organizer.Email != f.env.Email {
		t.Fatalf("organizer %+v", ev.Organizer)
	}

	status := map[string]string{}
	for _, a := range ev.Attendees {
		status[a.Email] = a.Status
	}

	if status["ana@example.com"] != "ACCEPTED" || status["ben@example.com"] != "DECLINED" {
		t.Fatalf("attendees %+v", ev.Attendees)
	}

	if len(r.Occurrences) != 1 || r.Occurrences[0].Recurring {
		t.Fatalf("occurrences %+v", r.Occurrences)
	}

	out, err := calendar.ICS(r.Events)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(out, []byte("X-PM-TOKEN")) {
		t.Fatal("ICS leaks X-PM-TOKEN")
	}

	parsed, err := ical.NewDecoder(bytes.NewReader(out)).Decode()
	if err != nil {
		t.Fatalf("ICS does not parse: %v\n%s", err, out)
	}

	events := parsed.Events()
	if len(events) != 1 {
		t.Fatalf("ICS has %d events", len(events))
	}

	if s, _ := events[0].Props.Text(ical.PropSummary); s != "Design review" {
		t.Fatalf("ICS summary %q", s)
	}

	if c, _ := events[0].Props.Text(ical.PropComment); c != "calendar-only note" {
		t.Fatalf("ICS comment %q (calendar part not merged)", c)
	}
}

func TestRecurringSeriesWithExceptions(t *testing.T) {
	f := setup(t)

	// Weekly on Mondays from 2 November, one occurrence deleted (EXDATE),
	// one moved (an override with RECURRENCE-ID).
	f.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:weekly@test
DTSTAMP:20261101T000000Z
DTSTART;TZID=America/New_York:20261102T090000
DTEND;TZID=America/New_York:20261102T093000
RRULE:FREQ=WEEKLY;BYDAY=MO
EXDATE;TZID=America/New_York:20261207T090000
SUMMARY:Standup
`})

	f.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:weekly@test
DTSTAMP:20261101T000000Z
RECURRENCE-ID;TZID=America/New_York:20261214T090000
DTSTART;TZID=America/New_York:20261214T110000
DTEND;TZID=America/New_York:20261214T113000
SUMMARY:Standup (moved)
`})

	ny, _ := time.LoadLocation("America/New_York")
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, ny)
	end := time.Date(2026, 12, 22, 0, 0, 0, 0, ny)

	r, err := f.svc.Events(context.Background(), f.cal.ID, start, end, ny)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Errors) != 0 {
		t.Fatalf("errors: %+v", r.Errors)
	}

	var got []string
	for _, o := range r.Occurrences {
		got = append(got, o.Start.In(ny).Format("2006-01-02T15:04")+" "+o.Summary)
	}

	want := []string{
		"2026-12-14T11:00 Standup (moved)",
		"2026-12-21T09:00 Standup",
	}

	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("occurrences\n got %v\nwant %v", got, want)
	}

	if len(r.Events) != 2 {
		t.Fatalf("events in range: %d", len(r.Events))
	}
}

func TestAllDayEvent(t *testing.T) {
	f := setup(t)

	f.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:allday@test
DTSTAMP:20261201T000000Z
DTSTART;VALUE=DATE:20261224
DTEND;VALUE=DATE:20261226
SUMMARY:Holiday
TRANSP:TRANSPARENT
`})

	stJohns, _ := time.LoadLocation("America/St_Johns")
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, stJohns)
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, stJohns)

	r, err := f.svc.Events(context.Background(), f.cal.ID, start, end, stJohns)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Occurrences) != 1 {
		t.Fatalf("occurrences %+v errors %+v", r.Occurrences, r.Errors)
	}

	o := r.Occurrences[0]
	if !o.AllDay || !o.Transparent || !o.Start.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, stJohns)) ||
		!o.End.Equal(time.Date(2026, 12, 26, 0, 0, 0, 0, stJohns)) {
		t.Fatalf("all-day occurrence %+v", o)
	}
}

func TestSignatureStatuses(t *testing.T) {
	f := setup(t)

	outsider, err := crypto.GenerateKey("Org", "org@elsewhere.test", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}

	outsiderKR, _ := crypto.NewKeyRing(outsider)

	f.cal.AddEvent(t, protontest.EventFixture{
		Props: `
UID:invite@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T150000Z
DTEND:20261215T160000Z
SUMMARY:Invite from outside
ORGANIZER:mailto:org@elsewhere.test
`,
		Author: "org@elsewhere.test",
		Signer: outsiderKR,
	})

	// Claims to be from the account, but signed with another key.
	f.cal.AddEvent(t, protontest.EventFixture{
		Props: `
UID:forged@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T170000Z
DTEND:20261215T180000Z
SUMMARY:Forged
`,
		Signer: outsiderKR,
	})

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]calendar.Verification{}
	for _, ev := range r.Events {
		got[ev.UID] = ev.Verification
	}

	if got["invite@test"] != calendar.Unverified || got["forged@test"] != calendar.Failed {
		t.Fatalf("verification %v errors %+v", got, r.Errors)
	}
}

func TestAddressSealedInvitation(t *testing.T) {
	f := setup(t)

	outsider, err := crypto.GenerateKey("Org", "org@elsewhere.test", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}

	outsiderKR, _ := crypto.NewKeyRing(outsider)

	inviteID := f.cal.AddEvent(t, protontest.EventFixture{
		Props: fmt.Sprintf(`
UID:sealed-invite@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T150000Z
DTEND:20261215T160000Z
SUMMARY:Quarterly sync
DESCRIPTION:Agenda attached
LOCATION:Their office
STATUS:CONFIRMED
ORGANIZER:mailto:org@elsewhere.test
ATTENDEE;CN=Me:mailto:%s
COMMENT:calendar-only note
`, f.env.Email),
		Attendees:     map[string]proton.CalendarAttendeeStatus{strings.ToLower(f.env.Email): proton.CalendarAttendeeStatusMaybe},
		Author:        "org@elsewhere.test",
		Signer:        outsiderKR,
		SealToAddress: true,
	})

	f.cal.AddEvent(t, protontest.EventFixture{
		Props: `
UID:sealed-own@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T170000Z
DTEND:20261215T180000Z
SUMMARY:Sealed but signed by us
`,
		SealToAddress: true,
	})

	f.cal.AddEvent(t, protontest.EventFixture{
		Props: `
UID:plain@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T190000Z
DTEND:20261215T200000Z
SUMMARY:Ordinary
`,
	})

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Errors) != 0 || len(r.Events) != 3 {
		t.Fatalf("events %d errors %+v", len(r.Events), r.Errors)
	}

	byUID := map[string]*calendar.Event{}
	for _, ev := range r.Events {
		byUID[ev.UID] = ev
	}

	inv := byUID["sealed-invite@test"]
	if inv == nil || inv.ID != inviteID || inv.Summary != "Quarterly sync" || inv.Description != "Agenda attached" ||
		inv.Location != "Their office" || inv.Status != "CONFIRMED" {
		t.Fatalf("invitation: %+v", inv)
	}

	if len(inv.Attendees) != 1 || !strings.EqualFold(inv.Attendees[0].Email, f.env.Email) || inv.Attendees[0].Status != "TENTATIVE" {
		t.Fatalf("attendees: %+v", inv.Attendees)
	}

	// The organizer is outside the account, so their signature cannot be checked.
	if inv.Verification != calendar.Unverified {
		t.Fatalf("invitation verification %q", inv.Verification)
	}

	if v := byUID["sealed-own@test"].Verification; v != calendar.Verified {
		t.Fatalf("own sealed event verification %q", v)
	}

	if byUID["plain@test"].Summary != "Ordinary" {
		t.Fatalf("plain event: %+v", byUID["plain@test"])
	}
}

func TestFreeBusy(t *testing.T) {
	f := setup(t)

	for _, props := range []string{
		"UID:a@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T090000Z\nDTEND:20261215T100000Z\nSUMMARY:A",
		"UID:b@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T093000Z\nDTEND:20261215T110000Z\nSUMMARY:B",
		"UID:c@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T120000Z\nDTEND:20261215T130000Z\nSUMMARY:Free\nTRANSP:TRANSPARENT",
		"UID:d@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T140000Z\nDTEND:20261215T150000Z\nSUMMARY:Off\nSTATUS:CANCELLED",
	} {
		f.cal.AddEvent(t, protontest.EventFixture{Props: props})
	}

	f.cal.AddEvent(t, protontest.EventFixture{
		Props:     "UID:e@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T160000Z\nDTEND:20261215T170000Z\nSUMMARY:Declined\nORGANIZER:mailto:x@elsewhere.test\nATTENDEE:mailto:" + f.env.Email,
		Attendees: map[string]proton.CalendarAttendeeStatus{f.env.Email: proton.CalendarAttendeeStatusNo},
	})

	busy, errs, err := f.svc.FreeBusy(context.Background(), nil, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(errs) != 0 {
		t.Fatalf("errors %+v", errs)
	}

	if len(busy) != 1 || !busy[0].Start.Equal(utc("2026-12-15T09:00:00Z")) || !busy[0].End.Equal(utc("2026-12-15T11:00:00Z")) {
		t.Fatalf("busy %+v", busy)
	}
}

func TestPagingAndRequestShape(t *testing.T) {
	f := setup(t)

	for i := range 150 {
		f.cal.AddEvent(t, protontest.EventFixture{Props: fmt.Sprintf(
			"UID:bulk-%d@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T%02d%02d00Z\nDTEND:20261215T%02d%02d30Z\nSUMMARY:E%d",
			i, i/60, i%60, i/60, i%60, i)})
	}

	ctx := context.Background()
	if _, err := f.svc.Calendars(ctx); err != nil {
		t.Fatal(err)
	}

	f.env.Calendars.ResetRequests()

	r, err := f.svc.Events(ctx, f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Events) != 150 || len(r.Occurrences) != 150 {
		t.Fatalf("got %d events, %d occurrences", len(r.Events), len(r.Occurrences))
	}

	var eventReqs []string
	for _, req := range f.env.Calendars.Requests() {
		if strings.Contains(req, "/events") {
			eventReqs = append(eventReqs, req)
		}

		if strings.HasSuffix(req, "/events") {
			t.Fatalf("unfiltered events request (a full count): %s", req)
		}
	}

	// Type 0 needs two pages; types 1, 2 and 3 one each.
	if len(eventReqs) != 5 {
		t.Fatalf("event requests: %d\n%s", len(eventReqs), strings.Join(eventReqs, "\n"))
	}

	f.env.Calendars.ResetRequests()

	if _, err := f.svc.Events(ctx, f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC); err != nil {
		t.Fatal(err)
	}

	for _, req := range f.env.Calendars.Requests() {
		if strings.Contains(req, "/keys") || strings.Contains(req, "/passphrase") || strings.Contains(req, "/members") {
			t.Fatalf("calendar keys fetched again within one unseal: %s", req)
		}
	}
}

func TestSealedAndCacheCleared(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	if _, err := f.svc.Events(ctx, f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC); err != nil {
		t.Fatal(err)
	}

	f.sess.Seal()

	if _, err := f.svc.Calendars(ctx); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("Calendars while sealed: %v", err)
	}

	if err := f.sess.Unseal(ctx, f.env.Password); err != nil {
		t.Fatal(err)
	}

	f.env.Calendars.ResetRequests()

	if _, err := f.svc.Events(ctx, f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC); err != nil {
		t.Fatal(err)
	}

	refetched := false
	for _, req := range f.env.Calendars.Requests() {
		if strings.HasSuffix(req, "/passphrase") {
			refetched = true
		}
	}

	if !refetched {
		t.Fatal("calendar keyring survived a seal")
	}
}

func TestEmptyICS(t *testing.T) {
	for _, events := range [][]*calendar.Event{nil, {}} {
		out, err := calendar.ICS(events)
		if err != nil {
			t.Fatal(err)
		}

		want := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:" + calendar.ProductID + "\r\nCALSCALE:GREGORIAN\r\nEND:VCALENDAR\r\n"
		if string(out) != want {
			t.Fatalf("got %q, want %q", out, want)
		}

		cal, err := ical.NewDecoder(bytes.NewReader(out)).Decode()
		if err != nil {
			t.Fatalf("does not parse: %v", err)
		}

		if v, _ := cal.Props.Text(ical.PropVersion); v != "2.0" {
			t.Fatalf("VERSION %q", v)
		}

		if p, _ := cal.Props.Text(ical.PropProductID); p != calendar.ProductID {
			t.Fatalf("PRODID %q", p)
		}

		if len(cal.Events()) != 0 || len(cal.Children) != 0 {
			t.Fatalf("components %v", cal.Children)
		}
	}
}

func TestUnknownCalendar(t *testing.T) {
	f := setup(t)

	_, err := f.svc.Events(context.Background(), "nope", utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestExpiredAccessTokenDuringCalendarRead(t *testing.T) {
	f := setup(t)

	f.cal.AddEvent(t, protontest.EventFixture{Props: "UID:x@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T090000Z\nDTEND:20261215T100000Z\nSUMMARY:X"})

	f.env.Server.SetAuthLife(time.Second)
	time.Sleep(1500 * time.Millisecond)

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-15T00:00:00Z"), utc("2026-12-16T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Events) != 1 {
		t.Fatalf("events %d errors %+v", len(r.Events), r.Errors)
	}
}

func TestLongRangeIsSplit(t *testing.T) {
	f := setup(t)

	// One event a month through 2026, plus one that crosses the first
	// window boundary (Feb 12) and must not be counted twice.
	for m := 1; m <= 12; m++ {
		f.cal.AddEvent(t, protontest.EventFixture{Props: fmt.Sprintf(
			"UID:monthly-%d@test\nDTSTAMP:20260101T000000Z\nDTSTART:2026%02d10T090000Z\nDTEND:2026%02d10T100000Z\nSUMMARY:M%d", m, m, m, m)})
	}

	f.cal.AddEvent(t, protontest.EventFixture{Props: "UID:straddle@test\nDTSTAMP:20260101T000000Z\nDTSTART:20260211T090000Z\nDTEND:20260213T090000Z\nSUMMARY:S"})

	ctx := context.Background()

	r, err := f.svc.Events(ctx, f.cal.ID, utc("2026-01-01T00:00:00Z"), utc("2027-01-01T00:00:00Z"), time.UTC)
	if err != nil {
		t.Fatalf("year range: %v", err)
	}

	if len(r.Events) != 13 || len(r.Occurrences) != 13 {
		t.Fatalf("got %d events, %d occurrences; want 13 each", len(r.Events), len(r.Occurrences))
	}
}

func TestOtherMembersInvitationIsPrivateBusy(t *testing.T) {
	f := setup(t)

	other, err := crypto.GenerateKey("Other", "other@elsewhere.test", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}

	otherKR, _ := crypto.NewKeyRing(other)

	id := f.cal.AddEvent(t, protontest.EventFixture{
		Props: `
UID:not-ours@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T150000Z
DTEND:20261215T160000Z
RRULE:FREQ=DAILY;COUNT=2
SUMMARY:Someone else's meeting
`,
		SealToAddress: true,
		SealToOther:   otherKR,
	})

	ctx := context.Background()
	start, end := utc("2026-12-15T00:00:00Z"), utc("2026-12-17T00:00:00Z")

	r, err := f.svc.Events(ctx, f.cal.ID, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Errors) != 1 || r.Errors[0].EventID != id {
		t.Fatalf("errors: %+v", r.Errors)
	}

	if len(r.Events) != 1 || !r.Events[0].Private || r.Events[0].Summary != "" {
		t.Fatalf("events: %+v", r.Events)
	}

	if len(r.Occurrences) != 2 || !r.Occurrences[0].Private || !r.Occurrences[0].Start.Equal(utc("2026-12-15T15:00:00Z")) {
		t.Fatalf("occurrences: %+v", r.Occurrences)
	}

	busy, _, err := f.svc.FreeBusy(ctx, []string{f.cal.ID}, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(busy) != 2 {
		t.Fatalf("free/busy: %+v", busy)
	}
}
