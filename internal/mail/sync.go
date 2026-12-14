package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"golang.org/x/time/rate"

	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/index"
)

// The index keeps every message's metadata, never a body or an attachment.
// It is filled once by a backfill that pages the whole mailbox newest first
// in the background, saving its cursor after every page so it resumes after
// a seal or a restart, and is kept current by the core event stream. Once
// the backfill is complete, message queries are answered from an in-memory
// table decrypted from it at unseal.
//
// Layout: bucket mail holds "state" (mailState); mail/messages holds one
// indexedMessage per message ID; mail/touched holds the IDs events changed
// ("u") or deleted ("d") while a backfill runs, which its pages must not
// overwrite or bring back.

const (
	// BackfillPageSize is how many messages one backfill page asks for.
	BackfillPageSize = 128
	// BackfillInterval is the least time between two backfill requests. The
	// session's own limit (2 per second by default) still applies on top,
	// so the backfill takes at most a quarter of it and reads stay quick.
	BackfillInterval = 2 * time.Second

	// mailCacheVersion changes whenever what is stored per message
	// changes; mail stored under another version is dropped and fetched
	// again.
	mailCacheVersion = 1

	mailBucket     = "mail"
	messagesBucket = "messages"
	touchedBucket  = "touched"
	stateKey       = "state"

	retryBase = 30 * time.Second
	retryMax  = 5 * time.Minute
	// maxStale is how many stale answers in a row are asked again at the
	// backfill's own pace before backing off as for an error.
	maxStale = 5
)

// Sync states, as SyncStatus reports them.
const (
	stateLive        = "live"
	stateLoading     = "loading"
	stateWaiting     = "waiting"
	stateBackfilling = "backfilling"
	stateReady       = "ready"
	stateError       = "error"
)

var (
	// errNoProgress stops a backfill whose cursor did not move: Proton
	// answered the same page again, and asking more would not help.
	errNoProgress = errors.New("backfill cursor did not advance")
	// errStale is a page Proton marked Stale (its listing is behind); the
	// page is asked for again, as Bridge does.
	errStale = errors.New("message list is stale")
)

// SyncOptions tunes the backfill. Zero values take the defaults.
type SyncOptions struct {
	PageSize int
	Interval time.Duration
	Logger   *slog.Logger
}

// Sync is the mail event loop component: it fills the index with message
// metadata, applies message, label and count changes from the core event
// stream, and answers message queries from the index once it holds the
// whole mailbox. Until then, queries go to Proton.
type Sync struct {
	src      Source
	live     ProtonSearcher
	log      *slog.Logger
	pageSize int
	// limiter paces backfill requests on top of the session's limiter. It
	// outlives runs, so sealing and unsealing cannot reset it.
	limiter *rate.Limiter

	mu     sync.Mutex
	run    *mailRun
	labels *labelCache
}

// mailRun is the index state of one unseal.
type mailRun struct {
	ix     *index.Index
	ctx    context.Context
	cancel context.CancelFunc
	// loaded is closed once the table is read from the index.
	loaded chan struct{}
	kick   chan struct{}

	mu       sync.RWMutex
	phase    string
	state    *mailState
	msgs     map[string]*indexedMessage
	touched  map[string]bool // true when deleted
	gen      int             // bumped by a refresh, so a page in flight is dropped
	lastSync time.Time
	err      string
}

type mailState struct {
	Version int `json:"v"`
	// StartEventID is the first core event page applied after the backfill
	// began; everything before it is in the backfill's pages.
	StartEventID string `json:"start_event_id"`
	CursorID     string `json:"cursor_id,omitempty"`
	CursorTime   int64  `json:"cursor_time,omitempty"`
	Pages        int    `json:"pages"`
	Total        int    `json:"total"`
	Complete     bool   `json:"complete"`
}

// indexedMessage is what the index keeps per message: Proton's metadata
// with the conversation ID go-proton-api leaves out.
type indexedMessage struct {
	proton.MessageMetadata

	ConversationID string
}

func (m *indexedMessage) meta() MessageMeta {
	return rawMessage{MessageMetadata: m.MessageMetadata, ConversationID: m.ConversationID}.meta()
}

// NewSync builds the mail component. Hand it to the event loop and to
// Service.UseSync.
func NewSync(src Source, opts SyncOptions) *Sync {
	if opts.PageSize <= 0 {
		opts.PageSize = BackfillPageSize
	}

	if opts.Interval <= 0 {
		opts.Interval = BackfillInterval
	}

	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	return &Sync{
		src:      src,
		live:     ProtonSearcher{src: src},
		log:      opts.Logger,
		pageSize: opts.PageSize,
		limiter:  rate.NewLimiter(rate.Every(opts.Interval), 1),
	}
}

// Name labels mail in sync status.
func (s *Sync) Name() string { return "mail" }

// Attach starts loading the index's mail into memory, then resumes or
// waits to begin the backfill. Loading runs in the background: unsealing
// must stay quick.
func (s *Sync) Attach(ix *index.Index) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &mailRun{
		ix:      ix,
		ctx:     ctx,
		cancel:  cancel,
		loaded:  make(chan struct{}),
		kick:    make(chan struct{}, 1),
		phase:   stateLoading,
		msgs:    map[string]*indexedMessage{},
		touched: map[string]bool{},
	}

	s.mu.Lock()
	s.run = r
	s.labels = &labelCache{}
	s.mu.Unlock()

	go s.runLoop(r)
}

// Detach drops the table and stops the backfill. It does not wait for the
// backfill to return: it can be called from inside a request it made
// (deauth). The backfill finds its context cancelled and the index closed.
func (s *Sync) Detach() {
	s.mu.Lock()
	r := s.run
	s.run, s.labels = nil, nil
	s.mu.Unlock()

	if r != nil {
		r.cancel()
	}
}

func (s *Sync) current() (*mailRun, *labelCache) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.run, s.labels
}

func (s *Sync) runLoop(r *mailRun) {
	s.load(r)
	close(r.loaded)

	for {
		r.mu.RLock()
		pending := r.state != nil && !r.state.Complete && r.phase != stateError
		r.mu.RUnlock()

		if pending {
			s.backfill(r)
		}

		select {
		case <-r.ctx.Done():
			return
		case <-r.kick:
		}
	}
}

// load reads the index's mail into memory. Mail the index cannot read
// (another cache version, a record that fails authentication) is dropped
// and fetched again: it is a cache.
func (s *Sync) load(r *mailRun) {
	var (
		st      *mailState
		msgs    = map[string]*indexedMessage{}
		touched = map[string]bool{}
	)

	err := r.ix.View(func(tx *index.Tx) error {
		root := tx.Bucket(mailBucket)
		if root == nil {
			return nil
		}

		var m mailState
		if ok, err := index.GetJSON(root, stateKey, &m); err != nil || !ok || m.Version != mailCacheVersion {
			return err
		}

		if b := tx.Bucket(mailBucket, messagesBucket); b != nil {
			err := b.ForEach(func(id string, v []byte) error {
				var msg indexedMessage
				if err := json.Unmarshal(v, &msg); err != nil {
					return fmt.Errorf("message %s: %w", id, err)
				}

				msgs[id] = &msg

				return nil
			})
			if err != nil {
				return err
			}
		}

		if b := tx.Bucket(mailBucket, touchedBucket); b != nil {
			err := b.ForEach(func(id string, v []byte) error {
				touched[id] = string(v) == "d"
				return nil
			})
			if err != nil {
				return err
			}
		}

		st = &m

		return nil
	})

	r.mu.Lock()
	defer r.mu.Unlock()

	if err != nil || st == nil {
		if err != nil && !errors.Is(err, index.ErrClosed) {
			s.log.Warn("mail index unreadable; starting over", "err", err)
		}

		if err := r.ix.Update(func(tx *index.Tx) error { return tx.DeleteBucket(mailBucket) }); err != nil && !errors.Is(err, index.ErrClosed) {
			s.log.Warn("drop mail index", "err", err)
		}

		r.phase = stateWaiting

		return
	}

	r.state, r.msgs, r.touched = st, msgs, touched

	if st.Complete {
		r.phase = stateReady
	} else {
		r.phase = stateBackfilling
	}
}

// begin starts a backfill from nothing: on the first core event page after
// the index is new, and on a mail refresh. Call with r.mu held.
func (s *Sync) begin(r *mailRun, eventID string) error {
	st := &mailState{Version: mailCacheVersion, StartEventID: eventID}

	err := r.ix.Update(func(tx *index.Tx) error {
		if err := tx.DeleteBucket(mailBucket); err != nil {
			return err
		}

		root, err := tx.CreateBucket(mailBucket)
		if err != nil {
			return err
		}

		return index.PutJSON(root, stateKey, st)
	})
	if err != nil {
		return err
	}

	r.gen++
	r.state, r.msgs, r.touched = st, map[string]*indexedMessage{}, map[string]bool{}
	r.phase, r.err = stateBackfilling, ""

	select {
	case r.kick <- struct{}{}:
	default:
	}

	return nil
}

// backfill pages the mailbox until it is complete, the run ends, or
// Proton answers in a way that cannot make progress. Failures are retried
// with a growing wait.
func (s *Sync) backfill(r *mailRun) {
	failures, stale := 0, 0
	totalGen := -1

	for {
		r.mu.RLock()
		gen, st := r.gen, r.state
		r.mu.RUnlock()

		if r.ctx.Err() != nil || st == nil || st.Complete {
			return
		}

		var err error

		if totalGen != gen {
			if err = s.fetchTotal(r, gen); err == nil {
				totalGen = gen
			}
		}

		if err == nil {
			err = s.backfillPage(r, gen, *st)
		}

		if err == nil {
			failures, stale = 0, 0
			continue
		}

		if r.ctx.Err() != nil || errors.Is(err, index.ErrClosed) {
			return
		}

		if errors.Is(err, errStale) {
			if stale++; stale <= maxStale {
				continue
			}
		}

		s.log.Warn("mail backfill", "err", err)

		r.mu.Lock()
		r.err = err.Error()
		if errors.Is(err, errNoProgress) {
			r.phase = stateError
		}
		r.mu.Unlock()

		if errors.Is(err, errNoProgress) {
			return
		}

		failures++

		select {
		case <-r.ctx.Done():
			return
		case <-time.After(min(retryBase*time.Duration(failures), retryMax)):
		}
	}
}

// fetchTotal reads how many messages the mailbox holds, for progress.
func (s *Sync) fetchTotal(r *mailRun, gen int) error {
	if err := s.limiter.Wait(r.ctx); err != nil {
		return err
	}

	var res struct{ Counts []proton.MessageGroupCount }
	if err := s.src.Get(r.ctx, "/mail/v4/messages/count", nil, &res); err != nil {
		return fmt.Errorf("get message counts: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.gen == gen && r.state != nil {
		r.state.Total = allMailTotal(res.Counts, r.state.Total)
	}

	return nil
}

func allMailTotal(counts []proton.MessageGroupCount, fallback int) int {
	for _, c := range counts {
		if c.LabelID == proton.AllMailLabel {
			return c.Total
		}
	}

	return fallback
}

// backfillPage fetches the page after st's cursor and stores it with the
// new cursor in one transaction.
func (s *Sync) backfillPage(r *mailRun, gen int, st mailState) error {
	if err := s.limiter.Wait(r.ctx); err != nil {
		return err
	}

	q := url.Values{
		"Page":     {"0"},
		"PageSize": {strconv.Itoa(s.pageSize)},
		"Sort":     {"Time"},
		"Desc":     {"1"},
	}

	if st.CursorID != "" {
		// EndID is inclusive: the cursor comes back as the first result
		// and is stored again. End, its time, keeps the page in place if
		// the cursor message has been deleted since.
		q.Set("End", strconv.FormatInt(st.CursorTime, 10))
		q.Set("EndID", st.CursorID)
	}

	var res struct {
		Messages []indexedMessage
		Stale    proton.Bool
	}

	if err := s.src.Get(r.ctx, "/mail/v4/messages", q, &res); err != nil {
		return fmt.Errorf("get message page: %w", err)
	}

	if res.Stale {
		return errStale
	}

	return s.storePage(r, gen, res.Messages)
}

func (s *Sync) storePage(r *mailRun, gen int, page []indexedMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.gen != gen || r.state == nil || r.ctx.Err() != nil {
		return r.ctx.Err()
	}

	next := *r.state
	next.Pages++

	if len(page) < s.pageSize {
		next.Complete = true
	}

	if n := len(page); n > 0 {
		last := page[n-1]
		if !next.Complete && last.ID == next.CursorID {
			return errNoProgress
		}

		next.CursorID, next.CursorTime = last.ID, last.Time
	}

	var puts []*indexedMessage

	for i := range page {
		m := &page[i]
		// Events since the backfill began are newer than any page.
		if _, ok := r.touched[m.ID]; !ok && m.ID != "" {
			puts = append(puts, m)
		}
	}

	err := r.ix.Update(func(tx *index.Tx) error {
		b, err := tx.CreateBucket(mailBucket, messagesBucket)
		if err != nil {
			return err
		}

		for _, m := range puts {
			if err := index.PutJSON(b, m.ID, m); err != nil {
				return err
			}
		}

		if next.Complete {
			if err := tx.DeleteBucket(mailBucket, touchedBucket); err != nil {
				return err
			}
		}

		root, err := tx.CreateBucket(mailBucket)
		if err != nil {
			return err
		}

		return index.PutJSON(root, stateKey, &next)
	})
	if err != nil {
		return err
	}

	for _, m := range puts {
		r.msgs[m.ID] = m
	}

	r.state, r.lastSync, r.err = &next, time.Now(), ""

	if next.Complete {
		r.touched = map[string]bool{}
		r.phase = stateReady
	}

	return nil
}

// messageEvent is one item of a core event page's Messages.
type messageEvent struct {
	ID      string
	Action  proton.EventAction
	Message json.RawMessage
}

// Core applies mail changes from a core event page: a mail refresh, labels,
// message counts and messages. It reports every message and label change.
func (s *Sync) Core(ctx context.Context, ev *eventloop.CoreEvent) ([]eventloop.Change, error) {
	r, lc := s.current()

	if r != nil {
		select {
		case <-r.loaded:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	now := time.Now()

	var changes []eventloop.Change

	items := make([]messageEvent, 0, len(ev.RawMessages))

	for _, raw := range ev.RawMessages {
		var it messageEvent
		if err := json.Unmarshal(raw, &it); err != nil {
			return nil, fmt.Errorf("decode message event: %w", err)
		}

		items = append(items, it)
	}

	if ev.RefreshMail() {
		lc.reset()
		changes = append(changes, eventloop.Change{Kind: eventloop.KindMail, Action: eventloop.ActionRefresh, Time: now})
	}

	for _, l := range ev.Labels {
		lc.applyLabel(l)
		changes = append(changes, eventloop.Change{Kind: eventloop.KindMailLabel, Action: eventloop.ActionName(l.Action), LabelID: l.ID, Time: now})
	}

	if len(ev.MessageCounts) > 0 {
		lc.applyCounts(ev.MessageCounts)
	} else if len(items) > 0 {
		// Counts may have changed with the messages; read them again.
		lc.dropCounts()
	}

	for _, it := range items {
		changes = append(changes, eventloop.Change{Kind: eventloop.KindMailMessage, Action: eventloop.ActionName(it.Action), MessageID: it.ID, Time: now})
	}

	if r == nil {
		return changes, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.state == nil || ev.RefreshMail() {
		if err := s.begin(r, ev.EventID); err != nil {
			return nil, err
		}
	}

	if err := s.applyMessages(r, items); err != nil {
		return nil, err
	}

	if len(ev.MessageCounts) > 0 {
		r.state.Total = allMailTotal(ev.MessageCounts, r.state.Total)
	}

	r.lastSync = now

	return changes, nil
}

// applyMessages writes a page's message events to the index and the table.
// While a backfill runs, the IDs are recorded so its pages leave them be.
// Call with r.mu held.
func (s *Sync) applyMessages(r *mailRun, items []messageEvent) error {
	if len(items) == 0 {
		return nil
	}

	work := map[string]*indexedMessage{}

	var order []string

	for _, it := range items {
		if it.ID == "" {
			continue
		}

		if _, ok := work[it.ID]; !ok {
			order = append(order, it.ID)
		}

		if it.Action == proton.EventDelete {
			work[it.ID] = nil
			continue
		}

		base, seen := work[it.ID]
		if !seen {
			base = r.msgs[it.ID]
		}

		m, err := mergeMessage(base, it)
		if err != nil {
			return err
		}

		if m == nil {
			// An update with only some fields, for a message the index
			// does not hold yet: the backfill will bring it.
			if !seen {
				order = order[:len(order)-1]
			}

			continue
		}

		work[it.ID] = m
	}

	tracking := r.state != nil && !r.state.Complete

	err := r.ix.Update(func(tx *index.Tx) error {
		b, err := tx.CreateBucket(mailBucket, messagesBucket)
		if err != nil {
			return err
		}

		var tb *index.Bucket
		if tracking {
			if tb, err = tx.CreateBucket(mailBucket, touchedBucket); err != nil {
				return err
			}
		}

		for _, id := range order {
			m := work[id]
			mark := "u"

			if m == nil {
				mark = "d"
				err = b.Delete(id)
			} else {
				err = index.PutJSON(b, id, m)
			}

			if err == nil && tb != nil {
				err = tb.Put(id, []byte(mark))
			}

			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, id := range order {
		if m := work[id]; m == nil {
			delete(r.msgs, id)
		} else {
			r.msgs[id] = m
		}

		if tracking {
			r.touched[id] = work[id] == nil
		}
	}

	return nil
}

// mergeMessage applies a create or update to base. A create carries the
// whole metadata. An update may carry only what changed (and label changes
// as LabelIDsAdded and LabelIDsRemoved), so only the fields it has replace
// base's. It returns nil when there is no base and the update is partial.
func mergeMessage(base *indexedMessage, it messageEvent) (*indexedMessage, error) {
	var fields map[string]json.RawMessage
	if len(it.Message) > 0 {
		if err := json.Unmarshal(it.Message, &fields); err != nil {
			return nil, fmt.Errorf("decode message %s: %w", it.ID, err)
		}
	}

	_, full := fields["Time"]

	merged := map[string]json.RawMessage{}

	switch {
	case it.Action == proton.EventCreate || (base == nil && full):
	case base == nil:
		return nil, nil
	default:
		raw, err := json.Marshal(base)
		if err != nil {
			return nil, err
		}

		if err := json.Unmarshal(raw, &merged); err != nil {
			return nil, err
		}
	}

	for k, v := range fields {
		merged[k] = v
	}

	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}

	var m indexedMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode message %s: %w", it.ID, err)
	}

	var delta struct{ LabelIDsAdded, LabelIDsRemoved []string }
	if err := json.Unmarshal(raw, &delta); err != nil {
		return nil, err
	}

	for _, l := range delta.LabelIDsAdded {
		if !slices.Contains(m.LabelIDs, l) {
			m.LabelIDs = append(m.LabelIDs, l)
		}
	}

	m.LabelIDs = slices.DeleteFunc(m.LabelIDs, func(l string) bool { return slices.Contains(delta.LabelIDsRemoved, l) })
	m.ID = it.ID

	return &m, nil
}

// Poll has nothing to follow: mail changes arrive with the core events,
// and the backfill paces itself.
func (s *Sync) Poll(context.Context) ([]eventloop.Change, error) { return nil, nil }

// SyncStatus is mail's part of the sync status.
type SyncStatus struct {
	// Mode is "index" while the index is open, "live" otherwise.
	Mode string `json:"mode"`
	// State is loading, waiting (for the first event poll), backfilling,
	// ready or error; live when there is no index.
	State string `json:"state"`
	// Search names what answers message queries: "index" once the
	// backfill is complete, "proton" until then.
	Search   string     `json:"search"`
	Indexed  int        `json:"indexed"`
	Total    int        `json:"total"`
	LastSync *time.Time `json:"last_sync,omitempty"`
	Error    string     `json:"error,omitempty"`
}

// SyncStatus reports the backfill's progress.
func (s *Sync) SyncStatus() any {
	r, _ := s.current()
	if r == nil {
		return SyncStatus{Mode: "live", State: stateLive, Search: "proton"}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	st := SyncStatus{Mode: "index", State: r.phase, Search: "proton", Indexed: len(r.msgs), Error: r.err}

	if r.state != nil {
		st.Total = r.state.Total
	}

	if r.phase == stateReady {
		st.Search = "index"
	}

	if !r.lastSync.IsZero() {
		t := r.lastSync
		st.LastSync = &t
	}

	return st
}

// Summary describes the status in one line for the admin page.
func (st SyncStatus) Summary() string {
	var out string

	switch st.State {
	case stateLive:
		return "live reads on request (no index)"
	case stateLoading:
		return "loading the index"
	case stateWaiting:
		return "waiting for the first event poll"
	case stateBackfilling:
		out = fmt.Sprintf("backfilling %d/%d", st.Indexed, st.Total)
	case stateReady:
		out = fmt.Sprintf("ready, %d messages", st.Indexed)
	default:
		out = fmt.Sprintf("stopped at %d/%d", st.Indexed, st.Total)
	}

	if st.LastSync != nil {
		out += ", last sync " + st.LastSync.Local().Format(time.DateTime)
	}

	if st.Error != "" {
		out += ": " + st.Error
	}

	return out
}
