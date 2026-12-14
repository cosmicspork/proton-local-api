// Package calendar reads Proton Calendar: it unlocks calendar keys, queries
// events by range, decrypts and merges their parts into VEVENTs, expands
// recurrences, and computes free/busy.
package calendar

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// pageSize matches what the web client asks for.
const pageSize = 100

// Range query types the events endpoint takes: part-day and full-day events
// inside the window, and recurring series that started before it.
var queryTypes = []int{0, 1, 2, 3}

// ErrNotFound is returned for an unknown calendar ID.
var ErrNotFound = errors.New("no such calendar")

// Source is the unsealed session the service reads through.
type Source interface {
	Unsealed() (*proton.Client, *session.Keys, error)
	OnSeal(func())
	OnResponse(func(path string, body []byte))
	// Get reads endpoints go-proton-api has no method for (model events).
	Get(ctx context.Context, path string, query url.Values, out any) error
}

// Calendar is a calendar as the API lists it.
type Calendar struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Color       string `json:"color,omitempty"`
	Display     bool   `json:"display"`
	Type        string `json:"type"`
	Active      bool   `json:"active"`
}

// Service caches calendar keyrings for the life of one unseal. With an index
// attached (see sync.go), it also caches decrypted events and keeps them in
// step with Proton's calendar model events.
type Service struct {
	src Source
	w   Writer

	mu      sync.Mutex
	keys    *session.Keys // the unseal the cache belongs to
	list    []Calendar
	members map[string]*unlocked
	// retired keyrings were replaced mid-unseal (a calendar key changed);
	// a read may still be using one, so they are cleared only at seal.
	retired []*unlocked

	sync syncState

	// meta and seals hold fields go-proton-api does not decode, read from raw
	// responses. They have their own lock: responses arrive while mu is held.
	metaMu sync.Mutex
	meta   map[string][]memberMeta // by calendar ID
	seals  map[string]addressSeal  // by event ID
}

// memberMeta is the part of a calendar member that carries the calendar's
// name, color, visibility and state for that member.
type memberMeta struct {
	AddressID   string
	Email       string
	Name        string
	Description string
	Color       string
	Display     proton.Bool
	Flags       int64
}

type unlocked struct {
	memberID string
	email    string
	calKR    *crypto.KeyRing
	// perms and primaryKey are what creating an event needs: the member's
	// permissions and the calendar's primary key, which new events' session
	// keys are sealed to.
	perms      proton.CalendarPermissions
	primaryKey proton.CalendarKey
}

// New builds a Service and clears its cache whenever the session seals.
func New(src Source) *Service {
	s := &Service{src: src, members: map[string]*unlocked{}, meta: map[string][]memberMeta{}, seals: map[string]addressSeal{}}
	src.OnSeal(s.clear)
	src.OnResponse(s.observe)

	return s
}

func (s *Service) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.resetLocked(nil)
}

func (s *Service) resetLocked(keys *session.Keys) {
	for _, u := range s.members {
		u.calKR.ClearPrivateParams()
	}

	for _, u := range s.retired {
		u.calKR.ClearPrivateParams()
	}

	s.keys = keys
	s.list = nil
	s.members = map[string]*unlocked{}
	s.retired = nil

	s.metaMu.Lock()
	s.meta = map[string][]memberMeta{}
	s.seals = map[string]addressSeal{}
	s.metaMu.Unlock()
}

// observe picks member fields out of calendar list and member responses, and
// address seals out of event responses.
func (s *Service) observe(path string, body []byte) {
	i := strings.Index(path, "/calendar/v1")
	if i < 0 {
		return
	}

	rest := strings.Trim(path[i+len("/calendar/v1"):], "/")
	parts := strings.Split(rest, "/")

	found := map[string][]memberMeta{}

	switch {
	case rest == "":
		var res struct {
			Calendars []struct {
				ID      string
				Members []memberMeta
			}
		}

		if json.Unmarshal(body, &res) != nil {
			return
		}

		for _, c := range res.Calendars {
			if len(c.Members) > 0 {
				found[c.ID] = c.Members
			}
		}

	case len(parts) == 2 && parts[1] == "members":
		var res struct{ Members []memberMeta }
		if json.Unmarshal(body, &res) != nil {
			return
		}

		found[parts[0]] = res.Members

	case (len(parts) == 2 || len(parts) == 3) && parts[1] == "events":
		s.observeEvents(body)
		return

	default:
		return
	}

	s.metaMu.Lock()
	defer s.metaMu.Unlock()

	maps.Copy(s.meta, found)
}

func (s *Service) observeEvents(body []byte) {
	type sealed struct {
		ID string
		addressSeal
	}

	var res struct {
		Events []sealed
		Event  *sealed
	}

	if json.Unmarshal(body, &res) != nil {
		return
	}

	if res.Event != nil {
		res.Events = append(res.Events, *res.Event)
	}

	s.metaMu.Lock()
	defer s.metaMu.Unlock()

	for _, ev := range res.Events {
		if ev.AddressKeyPacket != "" && ev.AddressID != "" {
			s.seals[ev.ID] = ev.addressSeal
		} else {
			delete(s.seals, ev.ID)
		}
	}
}

// sealOf returns the address seal an event response carried, if any.
func (s *Service) sealOf(eventID string) addressSeal {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()

	return s.seals[eventID]
}

// ownMember is this account's membership of a calendar, if a response has
// shown it.
func (s *Service) ownMember(calID string, keys *session.Keys) (memberMeta, bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()

	for _, m := range s.meta[calID] {
		for _, a := range keys.Addresses {
			if a.ID == m.AddressID || session.EqualFoldEmail(a.Email, m.Email) {
				return m, true
			}
		}
	}

	return memberMeta{}, false
}

// session returns the client and keys, resetting the cache if the keys
// belong to a different unseal. Call with mu held.
func (s *Service) sessionLocked() (*proton.Client, *session.Keys, error) {
	client, keys, err := s.src.Unsealed()
	if err != nil {
		return nil, nil, err
	}

	if keys != s.keys {
		s.resetLocked(keys)
	}

	return client, keys, nil
}

// Calendars lists the account's calendars.
func (s *Service) Calendars(ctx context.Context) ([]Calendar, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	client, keys, err := s.sessionLocked()
	if err != nil {
		return nil, err
	}

	return s.listLocked(ctx, client, keys)
}

// listLocked lists calendars once per unseal. Proton keeps a calendar's name,
// color, display and active flag on the member, so they come from this
// account's membership, falling back to the calendar's own fields.
func (s *Service) listLocked(ctx context.Context, client *proton.Client, keys *session.Keys) ([]Calendar, error) {
	if s.list != nil {
		return s.list, nil
	}

	raw, err := client.GetCalendars(ctx)
	if err != nil {
		return nil, fmt.Errorf("get calendars: %w", err)
	}

	list := make([]Calendar, 0, len(raw))

	for _, c := range raw {
		typ := "normal"
		if c.Type == proton.CalendarTypeSubscribed {
			typ = "subscribed"
		}

		cal := Calendar{
			ID:          c.ID,
			Name:        c.Name,
			Description: c.Description,
			Color:       c.Color,
			Display:     bool(c.Display),
			Type:        typ,
			Active:      c.Flags&proton.CalendarFlagActive != 0,
		}

		m, ok := s.ownMember(c.ID, keys)
		if !ok {
			// The list did not carry members; the members endpoint does.
			if _, err := client.GetCalendarMembers(ctx, c.ID); err != nil {
				return nil, fmt.Errorf("get calendar members: %w", err)
			}

			m, ok = s.ownMember(c.ID, keys)
		}

		if ok {
			cal.Name = cmp.Or(m.Name, cal.Name)
			cal.Description = cmp.Or(m.Description, cal.Description)
			cal.Color = cmp.Or(m.Color, cal.Color)
			cal.Display = bool(m.Display)
			cal.Active = m.Flags&int64(proton.CalendarFlagActive) != 0
		}

		list = append(list, cal)
	}

	s.list = list

	return list, nil
}

// unlock returns the keyring for one calendar, fetching members, passphrase
// and keys the first time. Call with mu held.
func (s *Service) unlockLocked(ctx context.Context, client *proton.Client, keys *session.Keys, calID string) (*unlocked, error) {
	if u, ok := s.members[calID]; ok {
		return u, nil
	}

	list, err := s.listLocked(ctx, client, keys)
	if err != nil {
		return nil, err
	}

	found := false

	for _, c := range list {
		if c.ID == calID {
			found = true
			break
		}
	}

	if !found {
		return nil, ErrNotFound
	}

	members, err := client.GetCalendarMembers(ctx, calID)
	if err != nil {
		return nil, fmt.Errorf("get calendar members: %w", err)
	}

	var (
		member proton.CalendarMember
		addrKR *crypto.KeyRing
	)

	for _, m := range members {
		if addr, ok := keys.AddressByEmail(m.Email); ok {
			if kr := keys.AddrKRs[addr.ID]; kr != nil {
				member, addrKR = m, kr
				break
			}
		}
	}

	if addrKR == nil {
		return nil, errors.New("none of this calendar's members is an unlocked address of this account")
	}

	passphrase, err := client.GetCalendarPassphrase(ctx, calID)
	if err != nil {
		return nil, fmt.Errorf("get calendar passphrase: %w", err)
	}

	pass, err := passphrase.Decrypt(member.ID, addrKR)
	if err != nil {
		return nil, fmt.Errorf("decrypt calendar passphrase: %w", err)
	}

	calKeys, err := client.GetCalendarKeys(ctx, calID)
	if err != nil {
		return nil, fmt.Errorf("get calendar keys: %w", err)
	}

	calKR, err := calKeys.Unlock(pass)
	if err != nil {
		return nil, fmt.Errorf("unlock calendar keys: %w", err)
	}

	if calKR.CountDecryptionEntities() == 0 {
		return nil, errors.New("calendar passphrase unlocked none of the calendar keys")
	}

	u := &unlocked{memberID: member.ID, email: member.Email, calKR: calKR, perms: member.Permissions}

	for _, k := range calKeys {
		if k.Flags&proton.CalendarKeyFlagPrimary != 0 {
			u.primaryKey = k
		}
	}
	s.members[calID] = u

	return u, nil
}

// Range is the result of an events query.
type Range struct {
	CalendarID  string       `json:"calendar_id"`
	Start       time.Time    `json:"start"`
	End         time.Time    `json:"end"`
	Timezone    string       `json:"timezone"`
	Events      []*Event     `json:"events"`
	Occurrences []Occurrence `json:"occurrences"`
	Errors      []EventError `json:"errors,omitempty"`
}

// EventError reports an event that could not be read. The rest still are.
type EventError struct {
	EventID string `json:"event_id"`
	Error   string `json:"error"`
}

// Events returns the events of one calendar that have an occurrence in
// [start, end). loc names the time zone for the query, all-day dates and
// floating times.
func (s *Service) Events(ctx context.Context, calID string, start, end time.Time, loc *time.Location) (*Range, error) {
	if !end.After(start) {
		return nil, errors.New("end must be after start")
	}

	s.mu.Lock()
	client, keys, err := s.sessionLocked()

	var u *unlocked
	if err == nil {
		u, err = s.unlockLocked(ctx, client, keys, calID)
	}
	s.mu.Unlock()

	if err != nil {
		return nil, err
	}

	res := &Range{CalendarID: calID, Start: start, End: end, Timezone: loc.String()}

	all, errs, err := s.indexedEvents(ctx, client, keys, u, calID, start, end, loc)
	if errors.Is(err, errNoIndex) {
		all, errs, err = s.liveEvents(ctx, client, keys, u, calID, start, end, loc)
	}

	if err != nil {
		return nil, err
	}

	res.Errors = errs

	self := func(email string) bool {
		_, ok := keys.AddressByEmail(email)
		return ok
	}

	occs, used, err := expand(all, start, end, loc, self)
	if err != nil {
		return nil, err
	}

	res.Occurrences = occs
	res.Events = []*Event{}

	for _, ev := range all {
		if used[ev.ID] {
			res.Events = append(res.Events, ev)
		}
	}

	if res.Occurrences == nil {
		res.Occurrences = []Occurrence{}
	}

	return res, nil
}

// liveEvents fetches and decrypts a range straight from Proton.
func (s *Service) liveEvents(ctx context.Context, client *proton.Client, keys *session.Keys, u *unlocked, calID string, start, end time.Time, loc *time.Location) ([]*Event, []EventError, error) {
	raw, err := fetchRange(ctx, client, calID, start, end, loc)
	if err != nil {
		return nil, nil, err
	}

	var (
		all  []*Event
		errs []EventError
	)

	for _, r := range raw {
		parts, err := decryptEvent(r, s.sealOf(r.ID), u, keys)
		if err != nil {
			errs = append(errs, EventError{EventID: r.ID, Error: err.Error()})

			if b, berr := busyEvent(r, eventVerifier(keys), loc); berr == nil {
				all = append(all, b)
			}

			continue
		}

		ev, err := buildEvent(r, parts, loc)
		if err != nil {
			errs = append(errs, EventError{EventID: r.ID, Error: err.Error()})
			continue
		}

		all = append(all, ev)
	}

	return all, errs, nil
}

// decryptEvent decrypts a raw event's parts with the calendar's keyring (or,
// for an invitation sealed to an address, that address's keys), checking
// signatures against the account's address keys.
func decryptEvent(r proton.CalendarEvent, seal addressSeal, u *unlocked, keys *session.Keys) ([]decryptedPart, error) {
	return decryptParts(r, seal, u.calKR, keys.AddrKRs, eventVerifier(keys))
}

// eventVerifier checks part signatures against the account's address keys.
func eventVerifier(keys *session.Keys) VerifierFunc {
	return func(author string) *crypto.KeyRing {
		if addr, ok := keys.AddressByEmail(author); ok {
			return keys.AddrKRs[addr.ID]
		}

		return nil
	}
}

// FreeBusy merges busy time across calendars. No calendar IDs means all.
func (s *Service) FreeBusy(ctx context.Context, calIDs []string, start, end time.Time, loc *time.Location) ([]Interval, []EventError, error) {
	if len(calIDs) == 0 {
		cals, err := s.Calendars(ctx)
		if err != nil {
			return nil, nil, err
		}

		for _, c := range cals {
			calIDs = append(calIDs, c.ID)
		}
	}

	var (
		occs []Occurrence
		errs []EventError
	)

	for _, id := range calIDs {
		r, err := s.Events(ctx, id, start, end, loc)
		if err != nil {
			return nil, nil, fmt.Errorf("calendar %s: %w", id, err)
		}

		occs = append(occs, r.Occurrences...)
		errs = append(errs, r.Errors...)
	}

	busy := freeBusy(occs, start, end)
	if busy == nil {
		busy = []Interval{}
	}

	return busy, errs, nil
}

// maxWindow is the longest range one events query may cover. Proton refuses
// a year ("Time window is too big") and accepts the six weeks the web
// client's month view asks for.
const maxWindow = 42 * 24 * time.Hour

// fetchRange splits the range into windows Proton accepts and asks for each
// query type page by page until a short page. It drops duplicates: an event
// can match more than one type or window.
func fetchRange(ctx context.Context, client *proton.Client, calID string, start, end time.Time, loc *time.Location) ([]proton.CalendarEvent, error) {
	seen := map[string]bool{}

	var out []proton.CalendarEvent

	for from := start; from.Before(end); from = from.Add(maxWindow) {
		to := from.Add(maxWindow)
		if to.After(end) {
			to = end
		}

		events, err := fetchWindow(ctx, client, calID, from, to, loc)
		if err != nil {
			return nil, err
		}

		for _, ev := range events {
			if !seen[ev.ID] {
				seen[ev.ID] = true
				out = append(out, ev)
			}
		}
	}

	return out, nil
}

func fetchWindow(ctx context.Context, client *proton.Client, calID string, start, end time.Time, loc *time.Location) ([]proton.CalendarEvent, error) {
	var out []proton.CalendarEvent

	for _, typ := range queryTypes {
		filter := url.Values{
			"Start":    {strconv.FormatInt(max(0, start.Unix()), 10)},
			"End":      {strconv.FormatInt(max(0, end.Unix()), 10)},
			"Timezone": {loc.String()},
			"Type":     {strconv.Itoa(typ)},
		}

		for page := 0; ; page++ {
			events, err := client.GetCalendarEvents(ctx, calID, page, pageSize, filter)
			if err != nil {
				return nil, fmt.Errorf("get events (type %d, page %d): %w", typ, page, err)
			}

			out = append(out, events...)

			if len(events) < pageSize {
				break
			}
		}
	}

	return out, nil
}
