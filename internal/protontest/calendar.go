package protontest

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-ical"
)

// Which VEVENT properties go in which part. These are API facts about how
// Proton stores events; the server rejects other splits.
var (
	sharedSigned      = []string{"UID", "DTSTAMP", "DTSTART", "DTEND", "RECURRENCE-ID", "RRULE", "EXDATE", "ORGANIZER", "SEQUENCE", "X-PM-CONFERENCE-ID"}
	sharedEncrypted   = []string{"UID", "DTSTAMP", "CREATED", "DESCRIPTION", "SUMMARY", "LOCATION", "X-PM-CONFERENCE-URL"}
	calendarSigned    = []string{"UID", "DTSTAMP", "EXDATE", "STATUS", "TRANSP"}
	calendarEncrypted = []string{"UID", "DTSTAMP", "COMMENT"}
	attendeeEncrypted = []string{"UID", "DTSTAMP", "ATTENDEE"}
)

// Member is a calendar member as Proton returns it now: the name, color,
// display and flags live here, not on the calendar, and go-proton-api's
// CalendarMember does not decode them.
type Member struct {
	proton.CalendarMember
	AddressID   string
	Name        string
	Description string
	Flags       int64
}

// Calendar is a calendar fixture held by the fake.
type Calendar struct {
	proton.Calendar
	Keys       proton.CalendarKeys
	Members    []Member
	Passphrase proton.CalendarPassphrase

	b      *CalendarBackend
	calKR  *crypto.KeyRing
	addrKR *crypto.KeyRing
	events []*fakeEvent
}

// fakeEvent adds the fields Proton sends for an address-sealed event, which
// go-proton-api's CalendarEvent does not have.
type fakeEvent struct {
	proton.CalendarEvent
	AddressKeyPacket string
	AddressID        string

	recurring bool
}

// AddCalendar creates a calendar owned by the env's user. addrKR is the
// unlocked address keyring from Env.AddressKeyRing.
func (e *Env) AddCalendar(t testing.TB, name string, addrKR *crypto.KeyRing) *Calendar {
	t.Helper()

	calID, memberID, keyID, passID := randID(), randID(), randID(), randID()

	calKey, err := crypto.GenerateKey(name, e.Email, "x25519", 0)
	must(t, err)

	passphrase := []byte(base64.StdEncoding.EncodeToString(randBytes(32)))

	locked, err := calKey.Lock(passphrase)
	must(t, err)

	armoredKey, err := locked.Armor()
	must(t, err)

	calKR, err := crypto.NewKeyRing(calKey)
	must(t, err)

	encPass, err := addrKR.Encrypt(crypto.NewPlainMessage(passphrase), nil)
	must(t, err)

	armoredPass, err := encPass.GetArmored()
	must(t, err)

	sig, err := addrKR.SignDetached(crypto.NewPlainMessage(passphrase))
	must(t, err)

	armoredSig, err := sig.GetArmored()
	must(t, err)

	cal := &Calendar{
		// Like Proton today, the calendar itself carries no name, color,
		// display or flags; the member does.
		Calendar: proton.Calendar{ID: calID, Type: proton.CalendarTypeNormal},
		Keys: proton.CalendarKeys{{
			ID:           keyID,
			CalendarID:   calID,
			PassphraseID: passID,
			PrivateKey:   armoredKey,
			Flags:        proton.CalendarKeyFlagActive | proton.CalendarKeyFlagPrimary,
		}},
		Members: []Member{{
			CalendarMember: proton.CalendarMember{
				ID:          memberID,
				Email:       e.Email,
				CalendarID:  calID,
				Permissions: 127,
				Color:       "#8080FF",
				Display:     true,
			},
			AddressID: e.AddrID,
			Name:      name,
			Flags:     int64(proton.CalendarFlagActive),
		}},
		Passphrase: proton.CalendarPassphrase{
			ID: passID,
			MemberPassphrases: []proton.MemberPassphrase{{
				MemberID:   memberID,
				Passphrase: armoredPass,
				Signature:  armoredSig,
			}},
		},
		b:      e.Calendars,
		calKR:  calKR,
		addrKR: addrKR,
	}

	b := e.Calendars
	b.mu.Lock()
	b.calendars[calID] = cal
	b.order = append(b.order, calID)
	b.mu.Unlock()

	return cal
}

// EventFixture describes one event to store.
type EventFixture struct {
	// Props are VEVENT content lines, without BEGIN/END, separated by newlines.
	Props string
	// Attendees maps attendee email to the status Proton keeps for it.
	Attendees map[string]proton.CalendarAttendeeStatus
	// Author is the signing address. Defaults to the calendar member's email.
	Author string
	// Signer signs the signed parts. Defaults to the user's address keyring.
	Signer *crypto.KeyRing
	// SealToAddress seals the session keys to the member's address key, as
	// Proton stores an invitation it added to the calendar: AddressKeyPacket
	// and AddressID are set and SharedKeyPacket is empty.
	SealToAddress bool
	// SealToOther, with SealToAddress, seals to this keyring under the address
	// ID "other-address" instead: another member's invitation, which this
	// account cannot open.
	SealToOther *crypto.KeyRing
}

// AddEvent splits the event into Proton's parts, encrypts and signs them, and
// stores it. It returns the event ID.
func (c *Calendar) AddEvent(t testing.TB, f EventFixture) string {
	t.Helper()

	vevent := parseVEvent(t, f.Props)

	signer := f.Signer
	if signer == nil {
		signer = c.addrKR
	}

	author := f.Author
	if author == "" {
		author = c.Members[0].Email
	}

	var attendees []proton.CalendarAttendee

	for _, prop := range vevent.Props["ATTENDEE"] {
		email := strings.TrimPrefix(strings.ToLower(prop.Value), "mailto:")
		token := hex.EncodeToString(randBytes(20))
		prop.Params.Set("X-PM-TOKEN", token)

		attendees = append(attendees, proton.CalendarAttendee{
			ID:     randID(),
			Token:  token,
			Status: f.Attendees[email],
		})
	}

	sharedSK, err := crypto.GenerateSessionKey()
	must(t, err)

	calSK, err := crypto.GenerateSessionKey()
	must(t, err)

	sealKR := c.calKR
	if f.SealToAddress {
		sealKR = c.addrKR
		if f.SealToOther != nil {
			sealKR = f.SealToOther
		}
	}

	sharedKP, err := sealKR.EncryptSessionKey(sharedSK)
	must(t, err)

	calKP, err := sealKR.EncryptSessionKey(calSK)
	must(t, err)

	part := func(fields []string, sk *crypto.SessionKey) (proton.CalendarEventPart, bool) {
		data, ok := encodePart(t, vevent, fields)
		if !ok {
			return proton.CalendarEventPart{}, false
		}

		sig, err := signer.SignDetached(crypto.NewPlainMessage([]byte(data)))
		must(t, err)

		armoredSig, err := sig.GetArmored()
		must(t, err)

		p := proton.CalendarEventPart{Type: proton.CalendarEventTypeSigned, Data: data, Signature: armoredSig, Author: author}

		if sk != nil {
			enc, err := sk.Encrypt(crypto.NewPlainMessage([]byte(data)))
			must(t, err)

			p.Type |= proton.CalendarEventTypeEncrypted
			p.Data = base64.StdEncoding.EncodeToString(enc)
		}

		return p, true
	}

	ev := &fakeEvent{CalendarEvent: proton.CalendarEvent{
		ID:                randID(),
		CalendarID:        c.ID,
		SharedEventID:     randID(),
		CreateTime:        time.Now().Unix(),
		LastEditTime:      time.Now().Unix(),
		Author:            author,
		Permissions:       127,
		Attendees:         attendees,
		SharedKeyPacket:   base64.StdEncoding.EncodeToString(sharedKP),
		CalendarKeyPacket: base64.StdEncoding.EncodeToString(calKP),
	}}

	if f.SealToAddress {
		ev.AddressKeyPacket, ev.AddressID = ev.SharedKeyPacket, c.Members[0].AddressID
		ev.SharedKeyPacket = ""

		if f.SealToOther != nil {
			ev.AddressID = "other-address"
		}
	}

	if p, ok := part(sharedSigned, nil); ok {
		ev.SharedEvents = append(ev.SharedEvents, p)
	}

	if p, ok := part(sharedEncrypted, sharedSK); ok {
		ev.SharedEvents = append(ev.SharedEvents, p)
	}

	if p, ok := part(calendarSigned, nil); ok {
		ev.CalendarEvents = append(ev.CalendarEvents, p)
	}

	if p, ok := part(calendarEncrypted, calSK); ok {
		ev.CalendarEvents = append(ev.CalendarEvents, p)
	}

	if p, ok := part(attendeeEncrypted, sharedSK); ok {
		ev.AttendeesEvents = append(ev.AttendeesEvents, p)
	}

	if uid := vevent.Props.Get("UID"); uid != nil {
		ev.UID = uid.Value
	}

	start, err := vevent.DateTimeStart(time.UTC)
	must(t, err)

	end, err := vevent.DateTimeEnd(time.UTC)
	must(t, err)

	dtstart := vevent.Props.Get("DTSTART")
	ev.StartTime, ev.EndTime = start.Unix(), end.Unix()
	ev.FullDay = dtstart.ValueType() == ical.ValueDate || len(dtstart.Value) == 8
	ev.StartTimezone = dtstart.Params.Get("TZID")
	ev.recurring = vevent.Props.Get("RRULE") != nil

	c.b.mu.Lock()
	c.events = append(c.events, ev)
	c.b.logChange(c.ID, proton.EventCreate, ev, ev.ID)
	c.b.mu.Unlock()

	return ev.ID
}

// MaxEventsWindow is the longest range the fake accepts in one events query.
// Proton accepts 42 days and refuses a year; the exact limit is unknown.
const MaxEventsWindow = 42 * 24 * time.Hour

// serveEvents answers a range query. Types 0 and 2 are part-day and full-day
// events overlapping the window; 1 and 3 are recurring series that began
// before it. Called with the backend lock held.
func (c *Calendar) serveEvents(w http.ResponseWriter, q url.Values) {
	if q.Get("Start") == "" {
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Total": len(c.events)})
		return
	}

	start, _ := strconv.ParseInt(q.Get("Start"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("End"), 10, 64)

	if end-start > int64(MaxEventsWindow/time.Second) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"Code": 2000, "Error": "Time window is too big"})

		return
	}
	typ, _ := strconv.Atoi(q.Get("Type"))
	page, _ := strconv.Atoi(q.Get("Page"))
	pageSize, _ := strconv.Atoi(q.Get("PageSize"))

	if pageSize <= 0 {
		pageSize = 100
	}

	fullDay := typ >= 2
	before := typ%2 == 1

	var matched []*fakeEvent

	for _, ev := range c.events {
		if bool(ev.FullDay) != fullDay {
			continue
		}

		if before {
			if ev.recurring && ev.StartTime < start {
				matched = append(matched, ev)
			}
		} else if ev.StartTime < end && ev.EndTime > start {
			matched = append(matched, ev)
		}
	}

	sort.SliceStable(matched, func(i, j int) bool { return matched[i].StartTime < matched[j].StartTime })

	lo := min(page*pageSize, len(matched))
	hi := min(lo+pageSize, len(matched))
	more := 0

	if hi < len(matched) {
		more = 1
	}

	writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Events": matched[lo:hi], "More": more})
}

func parseVEvent(t testing.TB, props string) *ical.Event {
	t.Helper()

	var sb strings.Builder
	sb.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//protontest//EN\r\nBEGIN:VEVENT\r\n")

	for _, line := range strings.Split(strings.TrimSpace(props), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			sb.WriteString(line + "\r\n")
		}
	}

	sb.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")

	cal, err := ical.NewDecoder(strings.NewReader(sb.String())).Decode()
	must(t, err)

	events := cal.Events()
	if len(events) != 1 {
		t.Fatalf("fixture has %d VEVENTs", len(events))
	}

	return &events[0]
}

// encodePart writes a VCALENDAR holding a VEVENT with only the given fields.
// It reports false when nothing beyond UID and DTSTAMP would be in it.
func encodePart(t testing.TB, ev *ical.Event, fields []string) (string, bool) {
	t.Helper()

	out := ical.NewEvent()
	extra := false

	for _, name := range fields {
		if props, ok := ev.Props[name]; ok {
			out.Props[name] = props

			if name != "UID" && name != "DTSTAMP" {
				extra = true
			}
		}
	}

	if !extra {
		return "", false
	}

	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, "-//protontest//EN")
	cal.Children = append(cal.Children, out.Component)

	var buf bytes.Buffer
	must(t, ical.NewEncoder(&buf).Encode(cal))

	return buf.String(), true
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}

	return b
}

func randID() string {
	return base64.URLEncoding.EncodeToString(randBytes(24))
}

func must(t testing.TB, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}
