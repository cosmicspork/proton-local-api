package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/index"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

// The index caches, per calendar, the decrypted events of every range a
// reader has asked for, and the ranges themselves ("covered"). A calendar is
// tracked from the first read: its model event ID is taken before anything
// is fetched, and each tick follows /calendar/v1/{id}/modelevents from it,
// refetching changed events that fall in a covered range and dropping
// deleted ones. A read whose range is covered is answered from the index.
//
// Layout: bucket calendar/{calID} holds "meta" (calMeta), and its "events"
// bucket holds one cachedEvent per event ID.

const (
	// cacheVersion changes whenever what is cached per event changes; a
	// calendar cached under another version is dropped and fetched again.
	cacheVersion = 1

	// pad widens every range read and cached, so full-day events, which
	// Proton places by the query's time zone, are inside it whatever time
	// zone a reader asks in.
	pad = 24 * time.Hour

	// maxModelPages bounds how many pages of model events one tick follows.
	maxModelPages = 20

	calendarsBucket = "calendar"
	eventsBucket    = "events"
	metaKey         = "meta"
)

// errNoIndex sends a read to Proton directly when no index is attached.
var errNoIndex = errors.New("no index attached")

type syncState struct {
	mu       sync.RWMutex
	ix       *index.Index
	lastSync map[string]time.Time

	// locks serialize, per calendar, filling ranges and applying model
	// events, so a range fetched before a change cannot be stored after it.
	locks sync.Map
}

// span is [Start, End) in Unix seconds.
type span struct {
	Start int64 `json:"s"`
	End   int64 `json:"e"`
}

type calMeta struct {
	Version      int    `json:"v"`
	ModelEventID string `json:"model_event_id"`
	Covered      []span `json:"covered"`
}

// cachedEvent is an event as decrypted. Err is set when it could not be
// read; Raw (with Seal, for an invitation sealed to an address) then keeps
// Proton's still encrypted event so a later read can try again.
type cachedEvent struct {
	ID           string                    `json:"id"`
	CalendarID   string                    `json:"calendar_id"`
	UID          string                    `json:"uid"`
	Attendees    []proton.CalendarAttendee `json:"attendees,omitempty"`
	Parts        []cachedPart              `json:"parts,omitempty"`
	Start        int64                     `json:"start"`
	End          int64                     `json:"end"`
	Recurring    bool                      `json:"recurring,omitempty"`
	RecurrenceID bool                      `json:"recurrence_id,omitempty"`
	Err          string                    `json:"err,omitempty"`
	Raw          *proton.CalendarEvent     `json:"raw,omitempty"`
	// Seal is kept with the event: Proton sends it only in raw responses,
	// and a retry after a restart has no other way to know it.
	Seal *addressSeal `json:"seal,omitempty"`
}

type cachedPart struct {
	Data         string       `json:"data"`
	Verification Verification `json:"verification"`
}

// eventMeta is the unencrypted part of an event that model events carry.
type eventMeta struct {
	StartTime    int64
	EndTime      int64
	RRule        *string
	RecurrenceID *int64
}

type modelEvents struct {
	CalendarModelEventID string
	More                 proton.Bool
	Refresh              int
	CalendarEvents       []struct {
		ID     string
		Action proton.EventAction
		Event  *eventMeta
	}
	CalendarKeys []json.RawMessage
}

// Name labels the calendar in sync status.
func (s *Service) Name() string { return "calendar" }

// Attach starts serving reads from ix.
func (s *Service) Attach(ix *index.Index) {
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()

	s.sync.ix = ix
	s.sync.lastSync = map[string]time.Time{}
}

// Detach goes back to live reads.
func (s *Service) Detach() {
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()

	s.sync.ix = nil
	s.sync.lastSync = nil
}

func (s *Service) currentIndex() *index.Index {
	s.sync.mu.RLock()
	defer s.sync.mu.RUnlock()

	return s.sync.ix
}

func (s *Service) markSynced(calID string) {
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()

	if s.sync.lastSync != nil {
		s.sync.lastSync[calID] = time.Now()
	}
}

func (s *Service) calLock(calID string) *sync.Mutex {
	l, _ := s.sync.locks.LoadOrStore(calID, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// indexedEvents answers a read from the index, first fetching whatever part
// of the (padded) range is not covered yet.
func (s *Service) indexedEvents(ctx context.Context, client *proton.Client, keys *session.Keys, u *unlocked, calID string, start, end time.Time, loc *time.Location) ([]*Event, []EventError, error) {
	ix := s.currentIndex()
	if ix == nil {
		return nil, nil, errNoIndex
	}

	want := span{Start: start.Add(-pad).Unix(), End: end.Add(pad).Unix()}

	lock := s.calLock(calID)
	lock.Lock()
	defer lock.Unlock()

	meta, err := loadMeta(ix, calID)
	if err != nil {
		return nil, nil, s.indexErr(err)
	}

	fresh := meta == nil
	if fresh {
		id, err := s.latestModelEventID(ctx, calID)
		if err != nil {
			return nil, nil, err
		}

		meta = &calMeta{Version: cacheVersion, ModelEventID: id}
	}

	gaps := missing(meta.Covered, want)

	var fetched []cachedEvent

	for _, g := range gaps {
		raw, err := fetchRange(ctx, client, calID, time.Unix(g.Start, 0), time.Unix(g.End, 0), loc)
		if err != nil {
			return nil, nil, err
		}

		for _, r := range raw {
			fetched = append(fetched, toCached(r, s.sealOf(r.ID), u, keys))
		}
	}

	if fresh || len(gaps) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		meta.Covered = cover(meta.Covered, gaps...)

		err := ix.Update(func(tx *index.Tx) error {
			if fresh {
				if err := tx.DeleteBucket(calendarsBucket, calID); err != nil {
					return err
				}
			}

			return storeEvents(tx, calID, meta, fetched, nil)
		})
		if err != nil {
			return nil, nil, s.indexErr(err)
		}
	}

	var (
		all  []*Event
		errs []EventError
	)

	err = ix.View(func(tx *index.Tx) error {
		b := tx.Bucket(calendarsBucket, calID, eventsBucket)
		if b == nil {
			return nil
		}

		return b.ForEach(func(_ string, v []byte) error {
			var c cachedEvent
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}

			if !c.Recurring && !c.RecurrenceID && (c.End <= want.Start || c.Start >= want.End) {
				return nil
			}

			if ev, err := c.event(u, keys, loc); err == nil {
				all = append(all, ev)
			} else {
				errs = append(errs, EventError{EventID: c.ID, Error: err.Error()})

				if c.Raw != nil {
					if b, berr := busyEvent(*c.Raw, eventVerifier(keys), loc); berr == nil {
						all = append(all, b)
					}
				}
			}

			return nil
		})
	})
	if err != nil {
		return nil, nil, s.indexErr(err)
	}

	return all, errs, nil
}

// indexErr turns an index closed under a read into the session's own error
// (sealed, logged out) when that is why.
func (s *Service) indexErr(err error) error {
	if errors.Is(err, index.ErrClosed) {
		if _, _, serr := s.src.Unsealed(); serr != nil {
			return serr
		}
	}

	return err
}

func toCached(r proton.CalendarEvent, seal addressSeal, u *unlocked, keys *session.Keys) cachedEvent {
	c := cachedEvent{
		ID:         r.ID,
		CalendarID: r.CalendarID,
		UID:        r.UID,
		Attendees:  r.Attendees,
		Start:      r.StartTime,
		End:        r.EndTime,
	}

	if seal.AddressKeyPacket != "" {
		c.Seal = &seal
	}

	fail := func(err error) cachedEvent {
		c.Err = err.Error()
		c.Raw = &r

		return c
	}

	parts, err := decryptEvent(r, seal, u, keys)
	if err != nil {
		return fail(err)
	}

	ev, err := buildEvent(r, parts, time.UTC)
	if err != nil {
		return fail(err)
	}

	c.Recurring = ev.RRule != ""
	c.RecurrenceID = ev.RecurrenceID != ""

	for _, p := range parts {
		c.Parts = append(c.Parts, cachedPart{Data: p.data, Verification: p.verification})
	}

	return c
}

// event rebuilds the Event for loc. An event that could not be read when it
// was cached is tried again, so a fix in decryption reaches cached events.
func (c *cachedEvent) event(u *unlocked, keys *session.Keys, loc *time.Location) (*Event, error) {
	raw := proton.CalendarEvent{ID: c.ID, CalendarID: c.CalendarID, UID: c.UID, Attendees: c.Attendees}

	if c.Err != "" {
		if c.Raw == nil {
			return nil, errors.New(c.Err)
		}

		var seal addressSeal
		if c.Seal != nil {
			seal = *c.Seal
		}

		parts, err := decryptEvent(*c.Raw, seal, u, keys)
		if err != nil {
			return nil, err
		}

		return buildEvent(*c.Raw, parts, loc)
	}

	parts := make([]decryptedPart, 0, len(c.Parts))
	for _, p := range c.Parts {
		parts = append(parts, decryptedPart{data: p.Data, verification: p.Verification})
	}

	return buildEvent(raw, parts, loc)
}

func loadMeta(ix *index.Index, calID string) (*calMeta, error) {
	var meta *calMeta

	err := ix.View(func(tx *index.Tx) error {
		b := tx.Bucket(calendarsBucket, calID)
		if b == nil {
			return nil
		}

		var m calMeta

		ok, err := index.GetJSON(b, metaKey, &m)
		if err != nil || !ok {
			return err
		}

		if m.Version == cacheVersion {
			meta = &m
		}

		return nil
	})

	return meta, err
}

// storeEvents writes events, deletes IDs and saves meta, in tx.
func storeEvents(tx *index.Tx, calID string, meta *calMeta, events []cachedEvent, deletes []string) error {
	cal, err := tx.CreateBucket(calendarsBucket, calID)
	if err != nil {
		return err
	}

	evb, err := tx.CreateBucket(calendarsBucket, calID, eventsBucket)
	if err != nil {
		return err
	}

	for _, id := range deletes {
		if err := evb.Delete(id); err != nil {
			return err
		}
	}

	for _, e := range events {
		if err := index.PutJSON(evb, e.ID, e); err != nil {
			return err
		}
	}

	return index.PutJSON(cal, metaKey, meta)
}

func (s *Service) latestModelEventID(ctx context.Context, calID string) (string, error) {
	var res struct{ CalendarModelEventID string }

	if err := s.src.Get(ctx, "/calendar/v1/"+url.PathEscape(calID)+"/modelevents/latest", nil, &res); err != nil {
		return "", fmt.Errorf("get latest calendar model event: %w", err)
	}

	if res.CalendarModelEventID == "" {
		return "", errors.New("latest calendar model event has no ID")
	}

	return res.CalendarModelEventID, nil
}

// Core applies calendar changes from the core event stream: calendars and
// memberships created, changed or deleted.
func (s *Service) Core(_ context.Context, ev *proton.Event) ([]eventloop.Change, error) {
	ix := s.currentIndex()
	now := time.Now()

	var changes []eventloop.Change

	if eventloop.RefreshCalendar(ev) {
		s.invalidateList()

		if ix != nil {
			ids, err := trackedCalendars(ix)
			if err != nil {
				return nil, err
			}

			for _, id := range ids {
				if err := s.dropCalendar(ix, id); err != nil {
					return nil, err
				}
			}
		}

		changes = append(changes, eventloop.Change{Kind: eventloop.KindCalendar, Action: eventloop.ActionRefresh, Time: now})
	}

	for _, c := range ev.Calendars {
		s.invalidateList()

		if c.Action == proton.EventDelete {
			s.retireKeyring(c.ID)

			if ix != nil {
				if err := s.dropCalendar(ix, c.ID); err != nil {
					return nil, err
				}
			}
		}

		changes = append(changes, eventloop.Change{
			Kind: eventloop.KindCalendar, Action: eventloop.ActionName(c.Action), CalendarID: c.ID, Time: now,
		})
	}

	for _, m := range ev.CalendarMembers {
		s.invalidateList()

		calID := m.Member.CalendarID
		if calID != "" {
			// A membership change can change which address key opens the
			// calendar; unlock it again on the next read.
			s.retireKeyring(calID)
		}

		changes = append(changes, eventloop.Change{
			Kind: eventloop.KindCalendar, Action: eventloop.ActionUpdate, CalendarID: calID, Time: now,
		})
	}

	return changes, nil
}

func (s *Service) invalidateList() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.list = nil
}

func (s *Service) retireKeyring(calID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if u, ok := s.members[calID]; ok {
		delete(s.members, calID)
		s.retired = append(s.retired, u)
	}
}

func (s *Service) dropCalendar(ix *index.Index, calID string) error {
	lock := s.calLock(calID)
	lock.Lock()
	defer lock.Unlock()

	return s.dropCalendarLocked(ix, calID)
}

func (s *Service) dropCalendarLocked(ix *index.Index, calID string) error {
	return ix.Update(func(tx *index.Tx) error {
		return tx.DeleteBucket(calendarsBucket, calID)
	})
}

// forget stops tracking a calendar that is gone and reports it.
func (s *Service) forget(calID string) eventloop.Change {
	s.invalidateList()
	s.retireKeyring(calID)

	return eventloop.Change{Kind: eventloop.KindCalendar, Action: eventloop.ActionDelete, CalendarID: calID, Time: time.Now()}
}

func trackedCalendars(ix *index.Index) ([]string, error) {
	var ids []string

	err := ix.View(func(tx *index.Tx) error {
		if b := tx.Bucket(calendarsBucket); b != nil {
			ids = b.Buckets()
		}

		return nil
	})

	return ids, err
}

// Poll follows each tracked calendar's model events.
func (s *Service) Poll(ctx context.Context) ([]eventloop.Change, error) {
	ix := s.currentIndex()
	if ix == nil {
		return nil, nil
	}

	ids, err := trackedCalendars(ix)
	if err != nil {
		return nil, err
	}

	var (
		changes []eventloop.Change
		errs    []error
	)

	for _, id := range ids {
		ch, err := s.pollCalendar(ctx, ix, id)
		changes = append(changes, ch...)

		if err != nil {
			errs = append(errs, fmt.Errorf("calendar %s: %w", id, err))
		}
	}

	return changes, errors.Join(errs...)
}

func (s *Service) pollCalendar(ctx context.Context, ix *index.Index, calID string) ([]eventloop.Change, error) {
	lock := s.calLock(calID)
	lock.Lock()
	defer lock.Unlock()

	meta, err := loadMeta(ix, calID)
	if err != nil || meta == nil {
		return nil, err
	}

	var changes []eventloop.Change

	for range maxModelPages {
		var res modelEvents

		err := s.src.Get(ctx, "/calendar/v1/"+url.PathEscape(calID)+"/modelevents/"+url.PathEscape(meta.ModelEventID), nil, &res)
		if eventloop.IsGone(err) {
			latest, lerr := s.latestModelEventID(ctx, calID)
			if eventloop.IsGone(lerr) {
				// The calendar itself is gone (or no longer shared with us).
				return append(changes, s.forget(calID)), s.dropCalendarLocked(ix, calID)
			} else if lerr != nil {
				return changes, lerr
			}

			res = modelEvents{CalendarModelEventID: latest, Refresh: 1}
		} else if err != nil {
			return changes, fmt.Errorf("get model events: %w", err)
		}

		if res.CalendarModelEventID == "" {
			return changes, errors.New("model events answer has no CalendarModelEventID")
		}

		if res.Refresh != 0 {
			// Proton cannot say what changed: forget the calendar's events and
			// ranges; the next read fetches again.
			meta = &calMeta{Version: cacheVersion, ModelEventID: res.CalendarModelEventID}

			err := ix.Update(func(tx *index.Tx) error {
				if err := tx.DeleteBucket(calendarsBucket, calID); err != nil {
					return err
				}

				return storeEvents(tx, calID, meta, nil, nil)
			})
			if err != nil {
				return changes, err
			}

			changes = append(changes, eventloop.Change{Kind: eventloop.KindCalendar, Action: eventloop.ActionRefresh, CalendarID: calID, Time: time.Now()})
		} else {
			ch, err := s.applyModelEvents(ctx, ix, calID, meta, &res)
			if errors.Is(err, ErrNotFound) {
				return append(changes, s.forget(calID)), s.dropCalendarLocked(ix, calID)
			}

			changes = append(changes, ch...)

			if err != nil {
				return changes, err
			}
		}

		if !res.More {
			break
		}
	}

	s.markSynced(calID)

	return changes, nil
}

// applyModelEvents fetches what changed in covered ranges, then writes the
// page's changes and its event ID in one transaction.
func (s *Service) applyModelEvents(ctx context.Context, ix *index.Index, calID string, meta *calMeta, res *modelEvents) ([]eventloop.Change, error) {
	if len(res.CalendarKeys) > 0 {
		s.retireKeyring(calID)
	}

	now := time.Now()

	var (
		changes []eventloop.Change
		order   []string
		last    = map[string]int{}
	)

	for i, item := range res.CalendarEvents {
		changes = append(changes, eventloop.Change{
			Kind: eventloop.KindCalendarEvent, Action: eventloop.ActionName(item.Action), CalendarID: calID, EventID: item.ID, Time: now,
		})

		if _, ok := last[item.ID]; !ok {
			order = append(order, item.ID)
		}

		last[item.ID] = i
	}

	held, err := heldEvents(ix, calID, order)
	if err != nil {
		return nil, err
	}

	client, _, err := s.src.Unsealed()
	if err != nil {
		return nil, err
	}

	var (
		puts    []cachedEvent
		deletes []string
		u       *unlocked
		keys    *session.Keys
	)

	for _, id := range order {
		item := res.CalendarEvents[last[id]]

		if item.Action == proton.EventDelete || (!held[id] && item.Event != nil && !meta.wants(*item.Event)) {
			deletes = append(deletes, id)
			continue
		}

		if u == nil {
			if u, keys, err = s.unlocked(ctx, calID); err != nil {
				return nil, err
			}
		}

		ev, err := client.GetCalendarEvent(ctx, calID, id)
		if eventloop.IsGone(err) {
			deletes = append(deletes, id)
			continue
		} else if err != nil {
			return nil, fmt.Errorf("get event %s: %w", id, err)
		}

		// The fetch went through the response hook, which recorded any
		// address seal.
		puts = append(puts, toCached(ev, s.sealOf(id), u, keys))
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	next := *meta
	next.ModelEventID = res.CalendarModelEventID

	if err := ix.Update(func(tx *index.Tx) error { return storeEvents(tx, calID, &next, puts, deletes) }); err != nil {
		return nil, err
	}

	*meta = next

	return changes, nil
}

// unlocked returns the calendar's keyring for this unseal.
func (s *Service) unlocked(ctx context.Context, calID string) (*unlocked, *session.Keys, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	client, keys, err := s.sessionLocked()
	if err != nil {
		return nil, nil, err
	}

	u, err := s.unlockLocked(ctx, client, keys, calID)

	return u, keys, err
}

func heldEvents(ix *index.Index, calID string, ids []string) (map[string]bool, error) {
	held := map[string]bool{}

	err := ix.View(func(tx *index.Tx) error {
		b := tx.Bucket(calendarsBucket, calID, eventsBucket)
		if b == nil {
			return nil
		}

		for _, id := range ids {
			v, err := b.Get(id)
			if err != nil {
				return err
			}

			held[id] = v != nil
		}

		return nil
	})

	return held, err
}

// wants reports whether an event belongs in the cache: it has an occurrence
// (or, for an edited occurrence, an original time) in a covered range. A
// recurring series may reach any covered range after its start.
func (m *calMeta) wants(e eventMeta) bool {
	if e.RRule != nil && *e.RRule != "" {
		return slices.ContainsFunc(m.Covered, func(c span) bool { return c.End > e.StartTime })
	}

	if m.overlaps(span{Start: e.StartTime, End: max(e.EndTime, e.StartTime+1)}) {
		return true
	}

	return e.RecurrenceID != nil && m.overlaps(span{Start: *e.RecurrenceID, End: *e.RecurrenceID + 1})
}

func (m *calMeta) overlaps(x span) bool {
	return slices.ContainsFunc(m.Covered, func(c span) bool { return c.Start < x.End && x.Start < c.End })
}

// missing returns the parts of want not inside covered (sorted, merged).
func missing(covered []span, want span) []span {
	var gaps []span

	from := want.Start

	for _, c := range covered {
		if c.End <= from {
			continue
		}

		if c.Start >= want.End {
			break
		}

		if c.Start > from {
			gaps = append(gaps, span{Start: from, End: c.Start})
		}

		from = max(from, c.End)
	}

	if from < want.End {
		gaps = append(gaps, span{Start: from, End: want.End})
	}

	return gaps
}

// cover adds spans to covered and returns it sorted and merged.
func cover(covered []span, add ...span) []span {
	all := append(slices.Clone(covered), add...)
	slices.SortFunc(all, func(a, b span) int { return int(a.Start - b.Start) })

	var out []span

	for _, c := range all {
		if n := len(out); n > 0 && c.Start <= out[n-1].End {
			out[n-1].End = max(out[n-1].End, c.End)
			continue
		}

		out = append(out, c)
	}

	return out
}

// SyncStatus is the calendar's part of the sync status.
type SyncStatus struct {
	// Mode is "index" when reads are served from the local index, "live"
	// when every read goes to Proton.
	Mode      string            `json:"mode"`
	Calendars []TrackedCalendar `json:"calendars,omitempty"`
	Error     string            `json:"error,omitempty"`
}

// TrackedCalendar describes one tracked calendar.
type TrackedCalendar struct {
	CalendarID string     `json:"calendar_id"`
	Events     int        `json:"events"`
	Covered    []Window   `json:"covered"`
	LastSync   *time.Time `json:"last_sync,omitempty"`
}

// Window is a covered time range.
type Window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// SyncStatus reports what the index holds.
func (s *Service) SyncStatus() any {
	s.sync.mu.RLock()
	ix := s.sync.ix
	last := make(map[string]time.Time, len(s.sync.lastSync))

	for k, v := range s.sync.lastSync {
		last[k] = v
	}
	s.sync.mu.RUnlock()

	if ix == nil {
		return SyncStatus{Mode: "live"}
	}

	st := SyncStatus{Mode: "index"}

	err := ix.View(func(tx *index.Tx) error {
		root := tx.Bucket(calendarsBucket)
		if root == nil {
			return nil
		}

		for _, id := range root.Buckets() {
			cs := TrackedCalendar{CalendarID: id, Covered: []Window{}}

			var m calMeta
			if _, err := index.GetJSON(tx.Bucket(calendarsBucket, id), metaKey, &m); err != nil {
				return err
			}

			for _, c := range m.Covered {
				cs.Covered = append(cs.Covered, Window{Start: time.Unix(c.Start, 0).UTC(), End: time.Unix(c.End, 0).UTC()})
			}

			if b := tx.Bucket(calendarsBucket, id, eventsBucket); b != nil {
				cs.Events = b.Len()
			}

			if t, ok := last[id]; ok {
				cs.LastSync = &t
			}

			st.Calendars = append(st.Calendars, cs)
		}

		return nil
	})
	if err != nil {
		st.Error = err.Error()
	}

	return st
}

// Summary describes the status in one line for the admin page.
func (st SyncStatus) Summary() string {
	if st.Mode != "index" {
		return "live reads on request (no index)"
	}

	if st.Error != "" {
		return "index unreadable: " + st.Error
	}

	if len(st.Calendars) == 0 {
		return "index open, nothing cached yet (ranges are cached as they are read)"
	}

	var (
		events   int
		from, to time.Time
	)

	for _, c := range st.Calendars {
		events += c.Events

		for _, w := range c.Covered {
			if from.IsZero() || w.Start.Before(from) {
				from = w.Start
			}

			if w.End.After(to) {
				to = w.End
			}
		}
	}

	out := fmt.Sprintf("%d calendars tracked, %d events cached", len(st.Calendars), events)
	if !from.IsZero() {
		out += fmt.Sprintf(", %s to %s", from.Format(time.DateOnly), to.Format(time.DateOnly))
	}

	return out
}
