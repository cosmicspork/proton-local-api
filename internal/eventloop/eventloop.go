// Package eventloop follows Proton's core event stream while the session is
// unsealed, the way a desktop client does: one poll about every 30 seconds,
// resuming from the last event ID, which is kept in the encrypted index.
//
// It owns the index's lifecycle (open on unseal, close on seal and wipe),
// hands the index and every page of core events to the components that keep
// caches (calendar and mail), lets each poll its own event loops on
// the same tick, and broadcasts what changed to subscribers.
package eventloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/index"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

const (
	// Interval is how often the event stream is polled. Proton's own clients
	// poll every 30 seconds; this never goes faster.
	Interval = 30 * time.Second
	// Jitter is added at random to each interval, so restarts spread out.
	Jitter = 5 * time.Second

	// maxPages bounds how many pages of events one poll follows; the rest
	// wait for the next tick.
	maxPages = 50

	coreBucket  = "core"
	coreEventID = "event_id"
)

// backoff multiplies Interval after consecutive failures, as the web client
// does, so a failing Proton is asked less often, at most every 4 minutes.
var backoff = []int{1, 1, 2, 3, 5, 8}

// ErrNotRunning is returned by Sync while the session is sealed.
var ErrNotRunning = errors.New("event loop is not running: the session is sealed")

// Source is the session the loop runs on.
type Source interface {
	Unsealed() (*proton.Client, *session.Keys, error)
	Get(ctx context.Context, path string, query url.Values, out any) error
	OnUnseal(func())
	OnSeal(func())
	OnWipe(func())
}

// Component keeps a cache in step with Proton.
type Component interface {
	// Name labels the component in status output.
	Name() string
	// Attach hands over the index opened for this unseal. After Detach the
	// component must not use it.
	Attach(ix *index.Index)
	Detach()
	// Core applies one page of core events. The page's event ID is saved
	// only after every component returns nil, so an error retries the page.
	Core(ctx context.Context, ev *CoreEvent) ([]Change, error)
	// Poll runs on every tick after the core events, for event loops of the
	// component's own (calendar model events).
	Poll(ctx context.Context) ([]Change, error)
	// SyncStatus is shown on the admin page and /v1/status.
	SyncStatus() any
}

// CoreEvent is one page of /core/v4/events. go-proton-api's Event does not
// decode the calendar fields or the message counts, so they are added here.
type CoreEvent struct {
	proton.Event

	More            proton.Bool
	Calendars       []CalendarChange
	CalendarMembers []MemberChange
	MessageCounts   []proton.MessageGroupCount

	// RawMessages are the Messages items as Proton sent them. An update
	// may carry only the fields that changed, which proton.MessageEvent
	// cannot tell from zero values.
	RawMessages []json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes the page and keeps the raw message items.
func (ev *CoreEvent) UnmarshalJSON(data []byte) error {
	type plain CoreEvent

	if err := json.Unmarshal(data, (*plain)(ev)); err != nil {
		return err
	}

	var raw struct{ Messages []json.RawMessage }
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	ev.RawMessages = raw.Messages

	return nil
}

// RefreshCalendar reports whether a core refresh asks for more than mail,
// which drops calendar caches too.
func (ev *CoreEvent) RefreshCalendar() bool {
	return ev.Refresh&^proton.RefreshMail != 0
}

// RefreshMail reports whether a core refresh includes mail.
func (ev *CoreEvent) RefreshMail() bool {
	return ev.Refresh&proton.RefreshMail != 0
}

// CalendarChange is a calendar created, updated or deleted.
type CalendarChange struct {
	ID     string
	Action proton.EventAction
}

// MemberChange is a calendar membership created, updated or deleted.
type MemberChange struct {
	ID     string
	Action proton.EventAction
	Member struct {
		CalendarID string
	}
}

// Change is what subscribers are told. It carries IDs only, never content:
// readers fetch what they need through the API.
type Change struct {
	Kind       string    `json:"kind"`
	Action     string    `json:"action"`
	CalendarID string    `json:"calendar_id,omitempty"`
	EventID    string    `json:"event_id,omitempty"`
	MessageID  string    `json:"message_id,omitempty"`
	LabelID    string    `json:"label_id,omitempty"`
	Time       time.Time `json:"time"`
}

// Change kinds and actions.
const (
	KindCalendar      = "calendar"
	KindCalendarEvent = "calendar_event"
	KindMail          = "mail"
	KindMailMessage   = "mail_message"
	KindMailLabel     = "mail_label"
	KindSession       = "session"

	ActionCreate  = "create"
	ActionUpdate  = "update"
	ActionDelete  = "delete"
	ActionRefresh = "refresh"
	ActionSealed  = "sealed"
	ActionWiped   = "wiped"
)

// ActionName names a Proton event action.
func ActionName(a proton.EventAction) string {
	switch a {
	case proton.EventDelete:
		return ActionDelete
	case proton.EventCreate:
		return ActionCreate
	default:
		return ActionUpdate
	}
}

// Status is the loop's state for display.
type Status struct {
	// State is sealed, starting, ok or error.
	State       string         `json:"state"`
	Interval    string         `json:"interval"`
	Index       string         `json:"index"`
	LastPoll    *time.Time     `json:"last_poll,omitempty"`
	LastSuccess *time.Time     `json:"last_success,omitempty"`
	LastChange  *time.Time     `json:"last_change,omitempty"`
	LastError   string         `json:"last_error,omitempty"`
	Components  map[string]any `json:"components,omitempty"`
}

// Loop is the event loop. Create it with New before the session starts.
type Loop struct {
	src        Source
	dir        string
	log        *slog.Logger
	components []Component

	// pollMu serializes polls (the ticker and Sync).
	pollMu sync.Mutex

	mu     sync.Mutex
	run    *run
	status Status
	subs   map[chan Change]struct{}
	closed bool
}

type run struct {
	ctx    context.Context
	cancel context.CancelFunc
	ix     *index.Index
}

// New builds the loop. dir is where the index lives (the cache directory).
func New(src Source, dir string, log *slog.Logger, components ...Component) *Loop {
	if log == nil {
		log = slog.Default()
	}

	l := &Loop{
		src:        src,
		dir:        dir,
		log:        log,
		components: components,
		subs:       map[chan Change]struct{}{},
		status:     Status{State: "sealed", Interval: Interval.String(), Index: "closed"},
	}

	src.OnUnseal(l.start)
	src.OnSeal(func() { l.stop(ActionSealed) })
	src.OnWipe(func() { l.stop(ActionWiped) })

	return l
}

// start opens the index and starts polling. Without an index the components
// stay detached and serve live reads.
func (l *Loop) start() {
	_, keys, err := l.src.Unsealed()
	if err != nil {
		return
	}

	l.stop("")

	ix, err := openIndex(l.dir, keys)
	if err != nil {
		l.log.Error("could not open the local index; reads stay live", "err", err)
		l.setStatus(func(s *Status) {
			s.State, s.Index, s.LastError = "error", "unavailable", err.Error()
		})

		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &run{ctx: ctx, cancel: cancel, ix: ix}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		cancel()
		_ = ix.Close()

		return
	}

	l.run = r
	l.status.State, l.status.Index, l.status.LastError = "starting", "open", ""
	l.mu.Unlock()

	for _, c := range l.components {
		c.Attach(ix)
	}

	go l.loop(r)
}

func openIndex(dir string, keys *session.Keys) (*index.Index, error) {
	primary, err := keys.PrimaryKeyRing()
	if err != nil {
		return nil, err
	}

	return index.Open(dir, keys.UserKR, primary)
}

// stop ends the current run without waiting for its goroutine: it can be
// called from inside a request the goroutine is making (deauth). Closing the
// index waits only for local transactions, and the goroutine finds the index
// closed and its context cancelled.
func (l *Loop) stop(reason string) {
	l.mu.Lock()
	r := l.run
	l.run = nil

	if r != nil {
		l.status.State, l.status.Index = "sealed", "closed"
	}
	l.mu.Unlock()

	if r == nil {
		return
	}

	r.cancel()

	for _, c := range l.components {
		c.Detach()
	}

	if err := r.ix.Close(); err != nil {
		l.log.Warn("close index", "err", err)
	}

	if reason != "" {
		l.publish([]Change{{Kind: KindSession, Action: reason, Time: time.Now()}})
	}
}

func (l *Loop) current() *run {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.run
}

func (l *Loop) loop(r *run) {
	failures := 0
	timer := time.NewTimer(0)

	defer timer.Stop()

	for {
		select {
		case <-r.ctx.Done():
			return
		case <-timer.C:
		}

		if err := l.poll(r.ctx, r); err != nil {
			if r.ctx.Err() != nil || errors.Is(err, index.ErrClosed) {
				return
			}

			l.log.Warn("event loop poll failed", "err", err)

			failures++
			timer.Reset(Interval * time.Duration(backoff[min(failures, len(backoff)-1)]))

			continue
		}

		failures = 0
		timer.Reset(Interval + rand.N(Jitter)) //nolint:gosec // jitter, not a secret
	}
}

// Sync polls once now and returns when done. The API runs it after a write,
// so what was written arrives through the normal event path straight away.
func (l *Loop) Sync(ctx context.Context) error {
	r := l.current()
	if r == nil {
		return ErrNotRunning
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()

	return l.poll(ctx, r)
}

func (l *Loop) poll(ctx context.Context, r *run) error {
	l.pollMu.Lock()
	defer l.pollMu.Unlock()

	now := time.Now()
	l.setStatus(func(s *Status) { s.LastPoll = &now })

	err := l.pollCore(ctx, r)

	for _, c := range l.components {
		if ctx.Err() != nil {
			break
		}

		changes, perr := c.Poll(ctx)
		l.publish(changes)

		if perr != nil && err == nil {
			err = fmt.Errorf("%s: %w", c.Name(), perr)
		}
	}

	done := time.Now()

	l.setStatus(func(s *Status) {
		if l.run != r {
			return
		}

		if err != nil {
			s.State, s.LastError = "error", err.Error()
			return
		}

		s.State, s.LastError, s.LastSuccess = "ok", "", &done
	})

	return err
}

func (l *Loop) pollCore(ctx context.Context, r *run) error {
	eventID, err := l.loadEventID(r.ix)
	if err != nil {
		return err
	}

	if eventID == "" {
		// A fresh index starts from now: nothing cached needs catching up.
		if eventID, err = l.latestEventID(ctx); err != nil {
			return err
		}

		if err := l.saveEventID(ctx, r.ix, eventID); err != nil {
			return err
		}
	}

	for range maxPages {
		var ev CoreEvent

		err := l.src.Get(ctx, "/core/v4/events/"+url.PathEscape(eventID), nil, &ev)
		if IsGone(err) {
			// Proton no longer knows the event ID: start over from now and
			// drop what may have been missed.
			l.log.Warn("core event ID refused; resynchronizing", "err", err)

			latest, lerr := l.latestEventID(ctx)
			if lerr != nil {
				return lerr
			}

			ev = CoreEvent{Event: proton.Event{EventID: latest, Refresh: proton.RefreshAll}}
		} else if err != nil {
			return fmt.Errorf("get core events: %w", err)
		}

		if ev.EventID == "" {
			return errors.New("core events answer has no EventID")
		}

		var changes []Change

		for _, c := range l.components {
			ch, err := c.Core(ctx, &ev)
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name(), err)
			}

			changes = append(changes, ch...)
		}

		if err := l.saveEventID(ctx, r.ix, ev.EventID); err != nil {
			return err
		}

		l.publish(changes)

		eventID = ev.EventID

		if !ev.More {
			break
		}
	}

	return nil
}

func (l *Loop) latestEventID(ctx context.Context) (string, error) {
	client, _, err := l.src.Unsealed()
	if err != nil {
		return "", err
	}

	id, err := client.GetLatestEventID(ctx)
	if err != nil {
		return "", fmt.Errorf("get latest core event ID: %w", err)
	}

	return id, nil
}

func (l *Loop) loadEventID(ix *index.Index) (string, error) {
	var id string

	err := ix.View(func(tx *index.Tx) error {
		b := tx.Bucket(coreBucket)
		if b == nil {
			return nil
		}

		raw, err := b.Get(coreEventID)
		id = string(raw)

		return err
	})

	return id, err
}

func (l *Loop) saveEventID(ctx context.Context, ix *index.Index, id string) error {
	// A poll cut short by sealing must not record progress it did not make.
	if err := ctx.Err(); err != nil {
		return err
	}

	return ix.Update(func(tx *index.Tx) error {
		b, err := tx.CreateBucket(coreBucket)
		if err != nil {
			return err
		}

		return b.Put(coreEventID, []byte(id))
	})
}

// IsGone reports whether Proton refused an event ID for good (a client
// error other than auth, timeout or rate limiting), so polling it again
// cannot succeed.
func IsGone(err error) bool {
	var apiErr *proton.APIError
	if !errors.As(err, &apiErr) {
		return false
	}

	switch apiErr.Status {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}

	return apiErr.Status >= 400 && apiErr.Status < 500
}

// Subscribe returns a channel of changes and a function to stop receiving
// them. A subscriber that falls behind is dropped (its channel closed) and
// should reconnect and re-read what it shows.
func (l *Loop) Subscribe() (<-chan Change, func()) {
	ch := make(chan Change, 64)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		close(ch)
		return ch, func() {}
	}

	l.subs[ch] = struct{}{}

	return ch, func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		if _, ok := l.subs[ch]; ok {
			delete(l.subs, ch)
			close(ch)
		}
	}
}

func (l *Loop) publish(changes []Change) {
	if len(changes) == 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	last := changes[len(changes)-1].Time
	if last.IsZero() {
		last = time.Now()
	}

	if changes[0].Kind != KindSession {
		l.status.LastChange = &last
	}

	for ch := range l.subs {
		for _, c := range changes {
			select {
			case ch <- c:
				continue
			default:
			}

			delete(l.subs, ch)
			close(ch)

			break
		}
	}
}

// Running reports whether the loop is attached to an unsealed session.
func (l *Loop) Running() bool {
	return l.current() != nil
}

// Status reports the loop's state and each component's.
func (l *Loop) Status() Status {
	l.mu.Lock()
	st := l.status
	l.mu.Unlock()

	st.Components = map[string]any{}
	for _, c := range l.components {
		st.Components[c.Name()] = c.SyncStatus()
	}

	return st
}

func (l *Loop) setStatus(fn func(*Status)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	fn(&l.status)
}

// Close stops the loop for good and ends every subscription.
func (l *Loop) Close() {
	l.stop("")

	l.mu.Lock()
	defer l.mu.Unlock()

	l.closed = true

	for ch := range l.subs {
		delete(l.subs, ch)
		close(ch)
	}
}
