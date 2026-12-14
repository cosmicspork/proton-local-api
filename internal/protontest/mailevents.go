package protontest

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"
)

// afterEndID drops the messages a list sorted newest first holds before
// EndID, keeping EndID itself: the next page of a backfill starts again at
// the last message of the one before, as Proton's paging is understood to.
// When EndID is no longer in the mailbox, End (its time) places the cursor.
func afterEndID(sorted []*fakeMessage, q url.Values) []*fakeMessage {
	endID := q.Get("EndID")
	if endID == "" {
		return sorted
	}

	end, err := strconv.ParseInt(q.Get("End"), 10, 64)
	if i := slices.IndexFunc(sorted, func(m *fakeMessage) bool { return m.ID == endID }); i >= 0 {
		return sorted[i:]
	} else if err != nil {
		return sorted
	}

	return slices.DeleteFunc(sorted, func(m *fakeMessage) bool { return m.Time == end && m.ID > endID })
}

// SetListHook calls fn with the query of every message list request, after
// the page is computed and before it is sent. fn runs without the backend
// lock, so it may change the mailbox; what it changes is not in that page.
func (b *MailBackend) SetListHook(fn func(q url.Values)) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.listHook = fn
}

// SetStale marks the next n message list answers Stale, as Proton does
// while its listing is behind.
func (b *MailBackend) SetStale(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.stale = n
}

// RequestTimes returns when each mail request whose "METHOD URI" contains
// substr arrived.
func (b *MailBackend) RequestTimes(substr string) []time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()

	var out []time.Time

	for i, r := range b.requests {
		if strings.Contains(r, substr) {
			out = append(out, b.times[i])
		}
	}

	return out
}

// ResetRequests clears the request log.
func (b *MailBackend) ResetRequests() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.requests, b.times = nil, nil
}

// Deliver adds a message as AddMessage does and announces it on the core
// event stream, as new mail is.
func (mb *Mailbox) Deliver(t testing.TB, f MessageFixture) string {
	t.Helper()

	id := mb.AddMessage(t, f)

	b := mb.b
	b.mu.Lock()
	defer b.mu.Unlock()

	b.announce(proton.EventCreate, b.message(id).metadata())

	return id
}

// MessageUpdate changes a message's metadata. Nil fields stay as they are.
type MessageUpdate struct {
	Subject  *string
	Unread   *bool
	LabelIDs []string
	// Partial announces only the changed fields, with Action 3 (flags),
	// as Proton is understood to for read state and labels. Otherwise the
	// whole metadata is sent with Action 2.
	Partial bool
}

// UpdateMessage applies u and announces the change on the core event stream.
func (b *MailBackend) UpdateMessage(t testing.TB, id string, u MessageUpdate) {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	m := b.message(id)
	if m == nil {
		t.Fatalf("no message %s to update", id)
	}

	changed := map[string]any{"ID": id}

	if u.Subject != nil {
		m.Subject = *u.Subject
		changed["Subject"] = m.Subject
	}

	if u.Unread != nil {
		m.Unread = proton.Bool(*u.Unread)
		changed["Unread"] = m.Unread
	}

	if u.LabelIDs != nil {
		m.LabelIDs = slices.Clone(u.LabelIDs)
		changed["LabelIDs"] = m.LabelIDs
	}

	if u.Partial {
		b.announce(proton.EventUpdateFlags, changed)
		return
	}

	b.announce(proton.EventUpdate, m.metadata())
}

// DeleteMessage removes a message for good and announces it.
func (b *MailBackend) DeleteMessage(t testing.TB, id string) {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(b.messages)
	b.messages = slices.DeleteFunc(b.messages, func(m *fakeMessage) bool { return m.ID == id })

	if len(b.messages) == n {
		t.Fatalf("no message %s to delete", id)
	}

	b.pending = append(b.pending, map[string]any{"ID": id, "Action": proton.EventDelete})
}

// RefreshMail makes the next core events answer carry Refresh with the mail
// flag, as Proton does when a client must resynchronize mail.
func (b *MailBackend) RefreshMail() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.refresh = true
}

// announce queues a message event. Call with the lock held.
func (b *MailBackend) announce(action proton.EventAction, msg any) {
	id := ""

	switch m := msg.(type) {
	case *fakeMessage:
		id = m.ID
	case map[string]any:
		id, _ = m["ID"].(string)
	}

	b.pending = append(b.pending, map[string]any{"ID": id, "Action": action, "Message": msg})
}

// takeCore returns and clears what the next core events answer reports for
// mail: message events, the message counts when there are any, and whether
// to ask for a refresh.
func (b *MailBackend) takeCore() (events []map[string]any, counts []proton.MessageGroupCount, refresh bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	events, refresh = b.pending, b.refresh
	b.pending, b.refresh = nil, false

	if len(events) > 0 {
		counts = b.counts()
	}

	return events, counts, refresh
}
