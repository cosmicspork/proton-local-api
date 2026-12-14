package calendar_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/index"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

type syncFixture struct {
	*fixture
	loop     *eventloop.Loop
	stateDir string
	cacheDir string
	writes   bool
}

// start builds a session, calendar service and event loop on the fixture's
// state directory, as the service does at startup.
func (f *syncFixture) start(t *testing.T) {
	t.Helper()

	st, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           f.env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
		AllowWrites:       f.writes,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	f.sess, f.svc = sess, calendar.New(sess).WithWriter(sess)
	f.loop = eventloop.New(sess, st.CacheDir(), nil, f.svc)
	f.cacheDir = st.CacheDir()
	t.Cleanup(f.loop.Close)
}

// awaitLoop waits for the loop's first poll after an unseal, so tests count
// only their own requests.
func (f *syncFixture) awaitLoop(t *testing.T) {
	t.Helper()

	if !f.loop.Running() {
		t.Fatal("event loop did not start on unseal")
	}

	for deadline := time.Now().Add(10 * time.Second); f.loop.Status().State == "starting"; {
		if time.Now().After(deadline) {
			t.Fatal("first poll did not finish")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// setupSync logs in with the event loop attached, so the calendar reads
// through the index.
func setupSync(t *testing.T) *syncFixture {
	t.Helper()

	env := protontest.New(t)
	addrKR := env.AddressKeyRing(t)
	cal := env.AddCalendar(t, "Work", addrKR)

	f := &syncFixture{fixture: &fixture{env: env, cal: cal, addrKR: addrKR}, stateDir: t.TempDir()}
	f.start(t)

	if _, err := f.sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	f.awaitLoop(t)

	return f
}

func (f *syncFixture) sync(t *testing.T) {
	t.Helper()

	if err := f.loop.Sync(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func (f *syncFixture) events(t *testing.T, start, end string) *calendar.Range {
	t.Helper()

	r, err := f.svc.Events(context.Background(), f.cal.ID, utc(start), utc(end), time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Errors) != 0 {
		t.Fatalf("errors: %+v", r.Errors)
	}

	return r
}

func (f *syncFixture) rangeRequests() []string {
	var out []string

	for _, r := range f.env.Calendars.Requests() {
		if strings.Contains(r, "/events?") {
			out = append(out, r)
		}
	}

	return out
}

func (f *syncFixture) requests(substr string) []string {
	var out []string

	for _, r := range f.env.Calendars.Requests() {
		if strings.Contains(r, substr) {
			out = append(out, r)
		}
	}

	return out
}

func summaries(r *calendar.Range) []string {
	var out []string
	for _, o := range r.Occurrences {
		out = append(out, o.Summary)
	}

	return out
}

func eventAt(uid, summary, start, end string) protontest.EventFixture {
	return protontest.EventFixture{Props: "UID:" + uid + "\nDTSTAMP:20261201T000000Z\nDTSTART:" + start + "\nDTEND:" + end + "\nSUMMARY:" + summary}
}

func TestIndexAnswersCoveredRanges(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, eventAt("a@test", "Standup", "20261215T090000Z", "20261215T091500Z"))
	f.cal.AddEvent(t, eventAt("b@test", "Retro", "20261222T150000Z", "20261222T160000Z"))
	f.env.Calendars.ResetRequests()

	r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-28T00:00:00Z")
	if got := summaries(r); len(got) != 2 || got[0] != "Standup" || got[1] != "Retro" {
		t.Fatalf("first read: %v", got)
	}

	if len(f.rangeRequests()) == 0 {
		t.Fatal("first read did not fetch the range")
	}

	if len(f.requests("/modelevents/latest")) != 1 {
		t.Fatalf("tracking should start from the latest model event: %v", f.env.Calendars.Requests())
	}

	f.env.Calendars.ResetRequests()

	r = f.events(t, "2026-12-20T00:00:00Z", "2026-12-23T00:00:00Z")
	if got := summaries(r); len(got) != 1 || got[0] != "Retro" {
		t.Fatalf("sub-range: %v", got)
	}

	if reqs := f.env.Calendars.Requests(); len(reqs) != 0 {
		t.Fatalf("covered range went to Proton: %v", reqs)
	}

	// A wider range fetches only what is missing.
	r = f.events(t, "2026-12-14T00:00:00Z", "2027-01-10T00:00:00Z")
	if len(r.Occurrences) != 2 {
		t.Fatalf("wider: %v", summaries(r))
	}

	for _, q := range f.rangeRequests() {
		if strings.Contains(q, "Start=1765670400") {
			t.Fatalf("refetched the covered start: %s", q)
		}
	}
}

func TestModelEventsKeepIndexCurrent(t *testing.T) {
	f := setupSync(t)

	keep := f.cal.AddEvent(t, eventAt("keep@test", "Planning", "20261215T090000Z", "20261215T100000Z"))
	gone := f.cal.AddEvent(t, eventAt("gone@test", "Cancelled sync", "20261216T090000Z", "20261216T100000Z"))

	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	changes, unsubscribe := f.loop.Subscribe()
	defer unsubscribe()

	f.cal.UpdateEvent(t, keep, eventAt("keep@test", "Planning (moved)", "20261217T090000Z", "20261217T100000Z"))
	f.cal.DeleteEvent(t, gone)
	added := f.cal.AddEvent(t, eventAt("new@test", "Lunch", "20261218T120000Z", "20261218T130000Z"))
	far := f.cal.AddEvent(t, eventAt("far@test", "Next year", "20270615T120000Z", "20270615T130000Z"))

	f.env.Calendars.ResetRequests()
	f.sync(t)

	fetched := f.requests("/events/")
	if len(fetched) != 2 || !strings.Contains(strings.Join(fetched, " "), keep) || !strings.Contains(strings.Join(fetched, " "), added) {
		t.Fatalf("should fetch the changed and new in-range events only: %v", fetched)
	}

	if len(f.requests(far)) != 0 {
		t.Fatal("fetched an event outside every cached range")
	}

	f.env.Calendars.ResetRequests()

	r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")
	if got := strings.Join(summaries(r), ","); got != "Planning (moved),Lunch" {
		t.Fatalf("after sync: %s", got)
	}

	if len(f.rangeRequests()) != 0 {
		t.Fatalf("read went to Proton: %v", f.rangeRequests())
	}

	want := map[string]string{keep: "update", gone: "delete", added: "create", far: "create"}

	for len(want) > 0 {
		select {
		case c := <-changes:
			if c.Kind == eventloop.KindCalendarEvent && want[c.EventID] == c.Action && c.CalendarID == f.cal.ID {
				delete(want, c.EventID)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("changes not published: %v", want)
		}
	}
}

func TestModelEventsArePaged(t *testing.T) {
	f := setupSync(t)
	f.env.Calendars.SetModelPageSize(2)

	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	for _, day := range []string{"15", "16", "17", "18", "19"} {
		f.cal.AddEvent(t, eventAt(day+"@test", "Event "+day, "202612"+day+"T090000Z", "202612"+day+"T100000Z"))
	}

	f.env.Calendars.ResetRequests()
	f.sync(t)

	if n := len(f.requests("/modelevents/")); n != 3 {
		t.Fatalf("five changes, two per page: %d model event requests", n)
	}

	if r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z"); len(r.Occurrences) != 5 {
		t.Fatalf("got %v", summaries(r))
	}
}

func TestModelRefreshRefetches(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, eventAt("a@test", "Standup", "20261215T090000Z", "20261215T091500Z"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	f.cal.RefreshModelEvents()
	f.sync(t)

	st := f.svc.SyncStatus().(calendar.SyncStatus)
	if len(st.Calendars) != 1 || len(st.Calendars[0].Covered) != 0 || st.Calendars[0].Events != 0 {
		t.Fatalf("refresh should drop the calendar's cache: %+v", st)
	}

	f.env.Calendars.ResetRequests()

	if r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z"); len(r.Occurrences) != 1 {
		t.Fatalf("after refresh: %v", summaries(r))
	}

	if len(f.rangeRequests()) == 0 {
		t.Fatal("range not fetched again after refresh")
	}
}

func TestRemovedCalendarIsDropped(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, eventAt("a@test", "Standup", "20261215T090000Z", "20261215T091500Z"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	changes, unsubscribe := f.loop.Subscribe()
	defer unsubscribe()

	f.env.RemoveCalendar(f.cal.ID)
	f.sync(t)

	st := f.svc.SyncStatus().(calendar.SyncStatus)
	if len(st.Calendars) != 0 {
		t.Fatalf("removed calendar still cached: %+v", st)
	}

	select {
	case c := <-changes:
		if c.Kind != eventloop.KindCalendar || c.Action != eventloop.ActionDelete || c.CalendarID != f.cal.ID {
			t.Fatalf("change: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("calendar deletion not published")
	}

	cals, err := f.svc.Calendars(context.Background())
	if err != nil || len(cals) != 0 {
		t.Fatalf("calendar list not refreshed: %v %+v", err, cals)
	}
}

func TestIndexSurvivesSealAndCatchesUp(t *testing.T) {
	f := setupSync(t)

	id := f.cal.AddEvent(t, eventAt("a@test", "Standup", "20261215T090000Z", "20261215T091500Z"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	f.sess.Seal()

	if f.loop.Running() {
		t.Fatal("loop still running while sealed")
	}

	if _, err := f.svc.Events(context.Background(), f.cal.ID, utc("2026-12-14T00:00:00Z"), utc("2026-12-21T00:00:00Z"), time.UTC); err == nil {
		t.Fatal("read while sealed")
	}

	// Changed while sealed: the unsealed loop resumes from the saved model
	// event ID and picks it up.
	f.cal.UpdateEvent(t, id, eventAt("a@test", "Standup (renamed)", "20261215T090000Z", "20261215T091500Z"))

	if err := f.sess.Unseal(context.Background(), f.env.Password); err != nil {
		t.Fatal(err)
	}

	f.sync(t)
	f.env.Calendars.ResetRequests()

	r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")
	if got := summaries(r); len(got) != 1 || got[0] != "Standup (renamed)" {
		t.Fatalf("after unseal: %v", got)
	}

	if len(f.rangeRequests()) != 0 {
		t.Fatalf("index not reused after unseal: %v", f.rangeRequests())
	}
}

func TestWipeCacheStartsFresh(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, eventAt("a@test", "Standup", "20261215T090000Z", "20261215T091500Z"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	keyBefore, err := os.ReadFile(filepath.Join(f.cacheDir, index.KeyFile))
	if err != nil {
		t.Fatal(err)
	}

	if err := f.sess.WipeCache(); err != nil {
		t.Fatal(err)
	}

	if !f.loop.Running() {
		t.Fatal("loop did not restart after the wipe")
	}

	keyAfter, err := os.ReadFile(filepath.Join(f.cacheDir, index.KeyFile))
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Equal(keyBefore, keyAfter) {
		t.Fatal("wipe kept the index key")
	}

	if st := f.svc.SyncStatus().(calendar.SyncStatus); st.Mode != "index" || len(st.Calendars) != 0 {
		t.Fatalf("after wipe: %+v", st)
	}

	f.env.Calendars.ResetRequests()

	if r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z"); len(r.Occurrences) != 1 {
		t.Fatalf("after wipe: %v", summaries(r))
	}

	if len(f.rangeRequests()) == 0 {
		t.Fatal("wiped range not fetched again")
	}
}

func TestRecurringSeriesFromIndex(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:weekly@test
DTSTAMP:20261201T000000Z
DTSTART:20261201T090000Z
DTEND:20261201T093000Z
RRULE:FREQ=WEEKLY;COUNT=10
SUMMARY:Weekly
`})
	f.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:weekly@test
DTSTAMP:20261201T000000Z
RECURRENCE-ID:20261215T090000Z
DTSTART:20261215T110000Z
DTEND:20261215T113000Z
SUMMARY:Weekly (late)
`})

	first := f.events(t, "2026-12-14T00:00:00Z", "2026-12-28T00:00:00Z")

	f.env.Calendars.ResetRequests()

	again := f.events(t, "2026-12-14T00:00:00Z", "2026-12-28T00:00:00Z")
	if len(f.env.Calendars.Requests()) != 0 {
		t.Fatalf("went to Proton: %v", f.env.Calendars.Requests())
	}

	if strings.Join(summaries(first), ",") != "Weekly (late),Weekly" || strings.Join(summaries(again), ",") != strings.Join(summaries(first), ",") {
		t.Fatalf("live-filled %v, indexed %v", summaries(first), summaries(again))
	}

	if !again.Occurrences[0].Start.Equal(utc("2026-12-15T11:00:00Z")) {
		t.Fatalf("override not applied: %+v", again.Occurrences[0])
	}
}

func TestNoPlaintextInIndex(t *testing.T) {
	f := setupSync(t)

	f.cal.AddEvent(t, eventAt("a@test", "Oncology follow-up", "20261215T090000Z", "20261215T091500Z"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	f.sess.Seal()

	for _, name := range []string{index.KeyFile, index.DBFile} {
		b, err := os.ReadFile(filepath.Join(f.cacheDir, name))
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(b, []byte("Oncology")) {
			t.Fatalf("%s holds plaintext", name)
		}
	}
}

func TestSyncNotRunningWhileSealed(t *testing.T) {
	f := setupSync(t)
	f.sess.Seal()

	if err := f.loop.Sync(context.Background()); err == nil {
		t.Fatal("sync while sealed")
	}

	if st := f.loop.Status(); st.State != "sealed" || st.Index != "closed" {
		t.Fatalf("status: %+v", st)
	}
}

func TestCorePollsFollowEventID(t *testing.T) {
	f := setupSync(t)

	before := f.env.CoreEventRequests()

	f.sync(t)
	f.sync(t)

	if n := f.env.CoreEventRequests() - before; n != 2 {
		t.Fatalf("each sync should ask for core events once: %d", n)
	}

	st := f.loop.Status()
	if st.State != "ok" || st.LastSuccess == nil || st.Interval != eventloop.Interval.String() {
		t.Fatalf("status: %+v", st)
	}

	if eventloop.Interval < 30*time.Second {
		t.Fatal("polling faster than Proton's clients")
	}
}

func TestAddressSealedInvitationFromIndex(t *testing.T) {
	f := setupSync(t)

	invite := func(summary string) protontest.EventFixture {
		fx := eventAt("sealed-invite@test", summary, "20261215T150000Z", "20261215T160000Z")
		fx.SealToAddress = true

		return fx
	}

	id := f.cal.AddEvent(t, invite("Quarterly sync"))
	f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")

	// Restart: a new session, service and loop on the same state, so no
	// seal is remembered from a response.
	f.sess.Seal()
	f.loop.Close()
	f.sess.Close()
	f.start(t)

	ctx := context.Background()
	if err := f.sess.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if err := f.sess.Unseal(ctx, f.env.Password); err != nil {
		t.Fatal(err)
	}

	f.awaitLoop(t)
	f.env.Calendars.ResetRequests()

	r := f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")
	if len(r.Events) != 1 || r.Events[0].Summary != "Quarterly sync" || r.Events[0].Verification != calendar.Verified {
		t.Fatalf("after restart: %+v", r.Events)
	}

	if len(f.rangeRequests()) != 0 {
		t.Fatalf("not served from the index: %v", f.rangeRequests())
	}

	// A model event update refetches the one event, which is sealed too.
	f.cal.UpdateEvent(t, id, invite("Quarterly sync (moved)"))
	f.sync(t)

	if got := f.requests("/events/" + id); len(got) != 1 {
		t.Fatalf("refetch: %v", f.env.Calendars.Requests())
	}

	f.env.Calendars.ResetRequests()

	r = f.events(t, "2026-12-14T00:00:00Z", "2026-12-21T00:00:00Z")
	if len(r.Events) != 1 || r.Events[0].Summary != "Quarterly sync (moved)" || r.Events[0].Verification != calendar.Verified {
		t.Fatalf("after update: %+v", r.Events)
	}

	if len(f.rangeRequests()) != 0 {
		t.Fatalf("update not applied to the index: %v", f.rangeRequests())
	}
}
