package protontest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/go-proton-api"
	"github.com/emersion/go-ical"
)

// modelLog is one calendar's model event stream: ids[0] is where it began,
// and changes[i] took the stream to ids[i+1].
type modelLog struct {
	ids     []string
	changes []modelChange
}

type modelChange struct {
	eventID string
	action  proton.EventAction
	meta    map[string]any
	refresh bool
}

func (b *CalendarBackend) logFor(calID string) *modelLog {
	l, ok := b.model[calID]
	if !ok {
		l = &modelLog{ids: []string{randID()}}
		b.model[calID] = l
	}

	return l
}

// logChange records a change to an event. Call with the backend lock held.
func (b *CalendarBackend) logChange(calID string, action proton.EventAction, ev *fakeEvent, eventID string) {
	l := b.logFor(calID)

	ch := modelChange{eventID: eventID, action: action}
	if ev != nil {
		ch.meta = eventMetadata(ev)
	}

	l.changes = append(l.changes, ch)
	l.ids = append(l.ids, randID())
}

// SetModelPageSize sets how many model event changes one answer carries
// (default 50), so tests can exercise More.
func (b *CalendarBackend) SetModelPageSize(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.modelPage = n
}

// UpdateEvent replaces an event's content, keeping its ID, and records an
// update in the calendar's model events.
func (c *Calendar) UpdateEvent(t testing.TB, id string, f EventFixture) {
	t.Helper()

	newID := c.AddEvent(t, f)

	c.b.mu.Lock()
	defer c.b.mu.Unlock()

	var fresh *fakeEvent

	c.events = slices.DeleteFunc(c.events, func(ev *fakeEvent) bool {
		if ev.ID == newID {
			fresh = ev
			return true
		}

		return false
	})

	// AddEvent logged a create for newID; this is an update of id instead.
	l := c.b.logFor(c.ID)
	l.changes = l.changes[:len(l.changes)-1]
	l.ids = l.ids[:len(l.ids)-1]

	fresh.ID = id

	for i, ev := range c.events {
		if ev.ID == id {
			c.events[i] = fresh
			c.b.logChange(c.ID, proton.EventUpdate, fresh, id)

			return
		}
	}

	t.Fatalf("no event %s to update", id)
}

// DeleteEvent removes an event and records the deletion.
func (c *Calendar) DeleteEvent(t testing.TB, id string) {
	t.Helper()

	c.b.mu.Lock()
	defer c.b.mu.Unlock()

	n := len(c.events)
	c.events = slices.DeleteFunc(c.events, func(ev *fakeEvent) bool { return ev.ID == id })

	if len(c.events) == n {
		t.Fatalf("no event %s to delete", id)
	}

	c.b.logChange(c.ID, proton.EventDelete, nil, id)
}

// RefreshModelEvents makes the next model events answer ask the client to
// refetch the calendar, as Proton does when it cannot list what changed.
func (c *Calendar) RefreshModelEvents() {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()

	l := c.b.logFor(c.ID)
	l.changes = append(l.changes, modelChange{refresh: true})
	l.ids = append(l.ids, randID())
}

// RemoveCalendar deletes a calendar and announces it on the core event
// stream, as Proton does.
func (e *Env) RemoveCalendar(id string) {
	b := e.Calendars

	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.calendars, id)
	delete(b.model, id)
	b.order = slices.DeleteFunc(b.order, func(s string) bool { return s == id })
	b.core = append(b.core, map[string]any{"ID": id, "Action": proton.EventDelete})
}

// CoreEventRequests counts GETs of /core/v4/events/{id} (not latest).
func (e *Env) CoreEventRequests() int64 { return e.coreReqs.Load() }

// coreEvents adds pending calendar and mail changes to the next core events
// answer; go-proton-api's fake knows nothing of calendars, and mail is
// served by MailBackend instead of the fake's own store.
func (e *Env) coreEvents(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/core/v4/events/latest" {
			next.ServeHTTP(w, r)
			return
		}

		e.coreReqs.Add(1)

		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		b := e.Calendars
		b.mu.Lock()
		pending := b.core
		b.mu.Unlock()

		var body map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}

			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())

			return
		}

		b.mu.Lock()
		b.core = b.core[len(pending):]
		b.mu.Unlock()

		if len(pending) > 0 {
			body["Calendars"] = pending
		}

		msgs, counts, refresh := e.Mail.takeCore()
		if len(msgs) > 0 {
			body["Messages"] = msgs
			body["MessageCounts"] = counts
		}

		if refresh {
			flags, _ := body["Refresh"].(float64)
			body["Refresh"] = int(flags) | int(proton.RefreshMail)
		}

		writeJSON(w, body)
	})
}

// serveModelEvents answers /calendar/v1/{id}/modelevents/{eventID}. Called
// with the backend lock held.
func (b *CalendarBackend) serveModelEvents(w http.ResponseWriter, calID, eventID string) {
	l := b.logFor(calID)

	if eventID == "latest" {
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "CalendarModelEventID": l.ids[len(l.ids)-1]})
		return
	}

	at := -1

	for i, id := range l.ids {
		if id == eventID {
			at = i
			break
		}
	}

	if at < 0 {
		writeErr(w, http.StatusBadRequest, "invalid model event ID")
		return
	}

	size := b.modelPage
	if size <= 0 {
		size = 50
	}

	var (
		items   []map[string]any
		refresh = 0
		next    = at
	)

	for next < len(l.changes) && len(items) < size {
		ch := l.changes[next]

		if ch.refresh {
			if len(items) > 0 {
				break
			}

			refresh = 1
			next++

			break
		}

		item := map[string]any{"ID": ch.eventID, "Action": ch.action}
		if ch.meta != nil {
			item["Event"] = ch.meta
		}

		items = append(items, item)
		next++
	}

	more := 0
	if next < len(l.changes) {
		more = 1
	}

	writeJSON(w, map[string]any{
		"Code":                 proton.SuccessCode,
		"CalendarModelEventID": l.ids[next],
		"CalendarEvents":       items,
		"Refresh":              refresh,
		"More":                 more,
	})
}

// eventMetadata is the unencrypted event Proton puts in model events, read
// back from the fixture's signed-only shared part.
func eventMetadata(ev *fakeEvent) map[string]any {
	meta := map[string]any{
		"ID":           ev.ID,
		"CalendarID":   ev.CalendarID,
		"UID":          ev.UID,
		"StartTime":    ev.StartTime,
		"EndTime":      ev.EndTime,
		"FullDay":      ev.FullDay,
		"RRule":        nil,
		"RecurrenceID": nil,
	}

	for _, p := range ev.SharedEvents {
		if p.Type&proton.CalendarEventTypeEncrypted != 0 {
			continue
		}

		cal, err := ical.NewDecoder(strings.NewReader(p.Data)).Decode()
		if err != nil {
			continue
		}

		for _, vev := range cal.Events() {
			if rr := vev.Props.Get(ical.PropRecurrenceRule); rr != nil {
				meta["RRule"] = rr.Value
			}

			if rid, err := vev.Props.DateTime(ical.PropRecurrenceID, nil); err == nil && !rid.IsZero() {
				meta["RecurrenceID"] = rid.Unix()
			}
		}
	}

	return meta
}
