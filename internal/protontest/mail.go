package protontest

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/gluon/rfc822"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// MailBackend serves /mail/v4 (messages, conversations, counts and
// attachments) from in-memory fixtures, with the filters and pagination the
// web client relies on. go-proton-api's fake server has no conversations and
// filters by few fields, so mail is served here instead. It answers GETs
// only: every other method is logged and refused, so tests can check that
// reading never writes.
type MailBackend struct {
	authURL string
	hc      *http.Client

	mu       sync.Mutex
	messages []*fakeMessage
	atts     map[string][]byte
	requests []string
	times    []time.Time
	next     int

	// pending is what the next core events answer reports for mail.
	pending  []map[string]any
	refresh  bool
	listHook func(url.Values)
	stale    int
}

func newMailBackend(authURL string) *MailBackend {
	return &MailBackend{authURL: authURL, hc: &http.Client{}, atts: map[string][]byte{}}
}

// fakeMessage carries Proton's field names, so it marshals as Proton sends
// a message.
type fakeMessage struct {
	ID             string
	ConversationID string
	AddressID      string
	LabelIDs       []string
	ExternalID     string
	Subject        string
	Sender         *mail.Address
	ToList         []*mail.Address
	CCList         []*mail.Address
	BCCList        []*mail.Address
	ReplyTos       []*mail.Address
	Flags          proton.MessageFlag
	Time           int64
	Size           int
	Unread         proton.Bool
	IsReplied      proton.Bool
	IsRepliedAll   proton.Bool
	IsForwarded    proton.Bool
	NumAttachments int

	Header        string              `json:",omitempty"`
	ParsedHeaders map[string]string   `json:",omitempty"`
	Body          string              `json:",omitempty"`
	MIMEType      string              `json:",omitempty"`
	Attachments   []proton.Attachment `json:",omitempty"`
}

func (m *fakeMessage) metadata() *fakeMessage {
	c := *m
	c.Header, c.ParsedHeaders, c.Body, c.MIMEType, c.Attachments = "", nil, "", "", nil

	return &c
}

// Requests returns "METHOD URI" for every mail request seen so far.
func (b *MailBackend) Requests() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]string(nil), b.requests...)
}

// Mailbox adds messages received by one of the user's addresses.
type Mailbox struct {
	b         *MailBackend
	AddressID string
	Email     string
	kr        *crypto.KeyRing
}

// Mailbox returns the fixture mailbox of the user's address; kr is its
// keyring, from AddressKeyRing.
func (e *Env) Mailbox(kr *crypto.KeyRing) *Mailbox {
	return &Mailbox{b: e.Mail, AddressID: e.AddrID, Email: e.Email, kr: kr}
}

// AddUser creates another Proton user, whose public keys the fake server
// publishes, and returns its address and unlocked address keyring: an
// internal sender whose signatures can be verified.
func (e *Env) AddUser(t testing.TB, username string) (string, *crypto.KeyRing) {
	t.Helper()

	password := []byte("fixture-Other-9Kd")

	_, addrID, err := e.Server.CreateUser(username, password)
	if err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}

	return username + "@" + e.Server.GetDomain(), e.addressKeyRing(t, username, password, addrID)
}

// MessageFixture describes a message as it arrived.
type MessageFixture struct {
	// ID and ConversationID default to fresh IDs.
	ID             string
	ConversationID string
	Subject        string
	// From defaults to an outside sender.
	From mail.Address
	// To defaults to the mailbox's address.
	To []mail.Address
	CC []mail.Address
	// Time defaults to 2026-12-01T09:00:00Z.
	Time   time.Time
	Unread bool
	// LabelIDs default to Inbox and All Mail.
	LabelIDs []string
	// Flags default to received.
	Flags proton.MessageFlag
	// MIMEType defaults to text/plain. For multipart/*, Body is the whole
	// MIME message.
	MIMEType string
	Body     string
	// SignedBy signs the body inside its encryption, as Proton senders do.
	SignedBy    *crypto.KeyRing
	Attachments []AttachmentFixture
}

// AttachmentFixture is one attachment.
type AttachmentFixture struct {
	Name     string
	MIMEType string
	Data     []byte
	// SignedBy makes a detached signature over SignedData, or over Data
	// when SignedData is nil (set it to make a signature that fails).
	SignedBy   *crypto.KeyRing
	SignedData []byte
}

// AddMessage encrypts the message to the mailbox's key the way Proton stores
// it and returns its ID.
func (mb *Mailbox) AddMessage(t testing.TB, f MessageFixture) string {
	t.Helper()

	b := mb.b

	b.mu.Lock()
	b.next++
	n := b.next
	b.mu.Unlock()

	f.ID = cmp.Or(f.ID, fmt.Sprintf("msg-%d", n))
	f.ConversationID = cmp.Or(f.ConversationID, fmt.Sprintf("conv-%d", n))
	f.MIMEType = cmp.Or(f.MIMEType, "text/plain")

	if f.From.Address == "" {
		f.From = mail.Address{Name: "Outside Sender", Address: "sender@example.com"}
	}

	if f.To == nil {
		f.To = []mail.Address{{Address: mb.Email}}
	}

	if f.Time.IsZero() {
		f.Time = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	}

	if f.LabelIDs == nil {
		f.LabelIDs = []string{proton.InboxLabel, proton.AllMailLabel}
	}

	if f.Flags == 0 {
		f.Flags = proton.MessageFlagReceived
	}

	enc, err := mb.kr.Encrypt(crypto.NewPlainMessageFromString(f.Body), f.SignedBy)
	if err != nil {
		t.Fatalf("encrypt body: %v", err)
	}

	armored, err := enc.GetArmored()
	if err != nil {
		t.Fatal(err)
	}

	msg := &fakeMessage{
		ID:             f.ID,
		ConversationID: f.ConversationID,
		AddressID:      mb.AddressID,
		LabelIDs:       f.LabelIDs,
		ExternalID:     f.ID + "@fixture.test",
		Subject:        f.Subject,
		Sender:         &f.From,
		ToList:         ptrs(f.To),
		CCList:         ptrs(f.CC),
		Flags:          f.Flags,
		Time:           f.Time.Unix(),
		Size:           len(f.Body),
		Unread:         proton.Bool(f.Unread),
		NumAttachments: len(f.Attachments),
		Header:         fmt.Sprintf("From: %s\r\nSubject: %s\r\n", f.From.String(), f.Subject),
		ParsedHeaders: map[string]string{
			"From":       f.From.String(),
			"Subject":    f.Subject,
			"Message-Id": "<" + f.ID + "@fixture.test>",
		},
		Body:     armored,
		MIMEType: f.MIMEType,
	}

	for i, af := range f.Attachments {
		msg.Attachments = append(msg.Attachments, mb.attachment(t, fmt.Sprintf("%s-att-%d", f.ID, i), af))
	}

	b.mu.Lock()
	b.messages = append(b.messages, msg)
	b.mu.Unlock()

	return f.ID
}

func (mb *Mailbox) attachment(t testing.TB, id string, f AttachmentFixture) proton.Attachment {
	t.Helper()

	split, err := mb.kr.EncryptAttachment(crypto.NewPlainMessage(f.Data), f.Name)
	if err != nil {
		t.Fatalf("encrypt attachment: %v", err)
	}

	att := proton.Attachment{
		ID:          id,
		Name:        f.Name,
		Size:        int64(len(f.Data)),
		MIMEType:    rfc822.MIMEType(f.MIMEType),
		Disposition: proton.AttachmentDisposition,
		KeyPackets:  base64.StdEncoding.EncodeToString(split.GetBinaryKeyPacket()),
	}

	if f.SignedBy != nil {
		data := f.SignedData
		if data == nil {
			data = f.Data
		}

		sig, err := f.SignedBy.SignDetached(crypto.NewPlainMessage(data))
		if err != nil {
			t.Fatal(err)
		}

		if att.Signature, err = sig.GetArmored(); err != nil {
			t.Fatal(err)
		}
	}

	mb.b.mu.Lock()
	mb.b.atts[id] = split.GetBinaryDataPacket()
	mb.b.mu.Unlock()

	return att
}

func ptrs(list []mail.Address) []*mail.Address {
	out := make([]*mail.Address, 0, len(list))
	for i := range list {
		out = append(out, &list[i])
	}

	return out
}

func (b *MailBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
	b.times = append(b.times, time.Now())
	b.mu.Unlock()

	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "mail fake is read-only")
		return
	}

	ok, err := checkAuth(r, b.hc, b.authURL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	} else if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid access token")
		return
	}

	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/mail/v4"), "/"), "/")
	q := r.URL.Query()

	if len(parts) == 1 && parts[0] == "messages" {
		b.listMessages(w, q)
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	switch {
	case len(parts) == 2 && parts[0] == "messages" && parts[1] == "count":
		b.countMessages(w)
	case len(parts) == 2 && parts[0] == "messages":
		if m := b.message(parts[1]); m != nil {
			writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Message": m})
			return
		}

		writeNotFound(w)
	case len(parts) == 1 && parts[0] == "conversations":
		b.listConversations(w, q)
	case len(parts) == 2 && parts[0] == "conversations":
		b.getConversation(w, parts[1])
	case len(parts) == 2 && parts[0] == "attachments":
		data, ok := b.atts[parts[1]]
		if !ok {
			writeNotFound(w)
			return
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	default:
		writeErr(w, http.StatusNotFound, "not implemented in fake")
	}
}

func writeNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_, _ = fmt.Fprintf(w, `{"Code":2501,"Error":"Message does not exist"}`)
}

func (b *MailBackend) message(id string) *fakeMessage {
	for _, m := range b.messages {
		if m.ID == id {
			return m
		}
	}

	return nil
}

// matches applies the list filters the web client sends.
func matches(m *fakeMessage, q url.Values) bool {
	has := func(list []*mail.Address, needle string) bool {
		for _, a := range list {
			if containsFold(a.Address, needle) || containsFold(a.Name, needle) {
				return true
			}
		}

		return false
	}

	recipients := slices.Concat(m.ToList, m.CCList, m.BCCList)

	if v := q.Get("LabelID"); v != "" && !slices.Contains(m.LabelIDs, v) {
		return false
	}

	if v := q.Get("AddressID"); v != "" && m.AddressID != v {
		return false
	}

	if v := q.Get("Subject"); v != "" && !containsFold(m.Subject, v) {
		return false
	}

	if v := q.Get("From"); v != "" && !has([]*mail.Address{m.Sender}, v) {
		return false
	}

	if v := q.Get("Recipients"); v != "" && !has(recipients, v) {
		return false
	}

	if v := q.Get("Keyword"); v != "" && !containsFold(m.Subject, v) && !has([]*mail.Address{m.Sender}, v) && !has(recipients, v) {
		return false
	}

	if v, err := strconv.ParseInt(q.Get("Begin"), 10, 64); err == nil && m.Time < v {
		return false
	}

	if v, err := strconv.ParseInt(q.Get("End"), 10, 64); err == nil && m.Time > v {
		return false
	}

	if v := q.Get("Unread"); v != "" && bool(m.Unread) != (v == "1") {
		return false
	}

	return true
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

func pageOf[T any](items []T, q url.Values) []T {
	page, _ := strconv.Atoi(q.Get("Page"))
	size, err := strconv.Atoi(q.Get("PageSize"))

	if err != nil || size <= 0 {
		size = 100
	}

	start := min(page*size, len(items))

	return items[start:min(start+size, len(items))]
}

func (b *MailBackend) sorted(q url.Values) []*fakeMessage {
	var out []*fakeMessage

	for _, m := range b.messages {
		if matches(m, q) {
			out = append(out, m)
		}
	}

	slices.SortStableFunc(out, func(a, c *fakeMessage) int { return cmp.Or(cmp.Compare(c.Time, a.Time), cmp.Compare(c.ID, a.ID)) })

	return afterEndID(out, q)
}

// listMessages answers outside the lock, after the list hook, so a hook
// can change the mailbox while a page it already computed is held back.
func (b *MailBackend) listMessages(w http.ResponseWriter, q url.Values) {
	b.mu.Lock()
	all := b.sorted(q)

	var list []*fakeMessage
	for _, m := range pageOf(all, q) {
		list = append(list, m.metadata())
	}

	hook := b.listHook

	stale := 0
	if b.stale > 0 {
		b.stale--
		stale = 1
	}
	b.mu.Unlock()

	if hook != nil {
		hook(q)
	}

	writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Messages": list, "Total": len(all), "Limit": len(all), "Stale": stale})
}

func (b *MailBackend) countMessages(w http.ResponseWriter) {
	writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Counts": b.counts()})
}

// counts totals messages per label. Call with the lock held.
func (b *MailBackend) counts() []proton.MessageGroupCount {
	counts := map[string]*proton.MessageGroupCount{}

	var order []string

	for _, m := range b.messages {
		for _, l := range m.LabelIDs {
			c, ok := counts[l]
			if !ok {
				c = &proton.MessageGroupCount{LabelID: l}
				counts[l] = c
				order = append(order, l)
			}

			c.Total++
			if m.Unread {
				c.Unread++
			}
		}
	}

	list := make([]proton.MessageGroupCount, 0, len(order))
	for _, l := range order {
		list = append(list, *counts[l])
	}

	return list
}

type fakeConversation struct {
	ID             string
	Subject        string
	Senders        []*mail.Address
	Recipients     []*mail.Address
	NumMessages    int
	NumUnread      int
	NumAttachments int
	Time           int64
	Size           int
	Labels         []map[string]any
}

func (b *MailBackend) conversation(id string) (*fakeConversation, []*fakeMessage) {
	var msgs []*fakeMessage

	for _, m := range b.messages {
		if m.ConversationID == id {
			msgs = append(msgs, m)
		}
	}

	if len(msgs) == 0 {
		return nil, nil
	}

	slices.SortStableFunc(msgs, func(a, c *fakeMessage) int { return cmp.Compare(a.Time, c.Time) })

	c := &fakeConversation{ID: id, Subject: msgs[0].Subject}
	labels := map[string]int{}

	var labelOrder []string

	for _, m := range msgs {
		if !slices.ContainsFunc(c.Senders, func(a *mail.Address) bool { return a.Address == m.Sender.Address }) {
			c.Senders = append(c.Senders, m.Sender)
		}

		for _, r := range m.ToList {
			if !slices.ContainsFunc(c.Recipients, func(a *mail.Address) bool { return a.Address == r.Address }) {
				c.Recipients = append(c.Recipients, r)
			}
		}

		c.NumMessages++
		c.NumAttachments += m.NumAttachments
		c.Size += m.Size
		c.Time = max(c.Time, m.Time)

		if m.Unread {
			c.NumUnread++
		}

		for _, l := range m.LabelIDs {
			if _, ok := labels[l]; !ok {
				labelOrder = append(labelOrder, l)
			}

			labels[l]++
		}
	}

	for _, l := range labelOrder {
		c.Labels = append(c.Labels, map[string]any{"ID": l, "ContextNumMessages": labels[l]})
	}

	return c, msgs
}

func (b *MailBackend) listConversations(w http.ResponseWriter, q url.Values) {
	seen := map[string]bool{}

	var all []*fakeConversation

	for _, m := range b.sorted(q) {
		if !seen[m.ConversationID] {
			seen[m.ConversationID] = true
			c, _ := b.conversation(m.ConversationID)
			all = append(all, c)
		}
	}

	writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Conversations": pageOf(all, q), "Total": len(all)})
}

// getConversation answers with message metadata only, as Proton is
// understood to, so readers fetch each body on its own.
func (b *MailBackend) getConversation(w http.ResponseWriter, id string) {
	c, msgs := b.conversation(id)
	if c == nil {
		writeNotFound(w)
		return
	}

	list := make([]*fakeMessage, 0, len(msgs))
	for _, m := range msgs {
		list = append(list, m.metadata())
	}

	writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Conversation": c, "Messages": list})
}

// checkAuth asks the fake server whether the request's access token is
// valid, so an expired token gets a 401 and the client's refresh path runs.
func checkAuth(r *http.Request, hc *http.Client, authURL string) (bool, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, authURL+"/core/v4/users", nil)
	if err != nil {
		return false, err
	}

	for _, h := range []string{"Authorization", "x-pm-uid", "x-pm-appversion"} {
		req.Header.Set(h, r.Header.Get(h))
	}

	res, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()

	return res.StatusCode == http.StatusOK, nil
}
