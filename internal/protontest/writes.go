package protontest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-ical"
)

// WriteLog records the bodies of the writes the fake accepts: draft
// creates and updates, calendar event syncs and message label actions.
type WriteLog struct {
	mu     sync.Mutex
	drafts []string
	syncs  []string
	labels []string
	defs   []string
}

// LabelDefs returns "METHOD URI BODY" for every label create, update and
// delete seen. go-proton-api's fake, which serves them, keeps no colour.
func (l *WriteLog) LabelDefs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.defs)
}

// labelDefs records label creates, updates and deletes, then passes them on.
func (e *Env) labelDefs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))

			e.Writes.mu.Lock()
			e.Writes.defs = append(e.Writes.defs, r.Method+" "+r.URL.RequestURI()+" "+string(body))
			e.Writes.mu.Unlock()
		}

		next.ServeHTTP(w, r)
	})
}

// Drafts returns "METHOD URI BODY" for every draft write seen.
func (l *WriteLog) Drafts() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.drafts)
}

// EventSyncs returns the body of every calendar event sync seen.
func (l *WriteLog) EventSyncs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.syncs)
}

// sendRoute matches Proton's send call, POST /mail/v4/messages/{id}, and any
// route with "send" in it.
var sendRoute = regexp.MustCompile(`^POST /mail/v4/messages/[^/?]+|(?i)send`)

// SendRequests returns every request to the mail fake that would send mail.
// The service must never make one.
func (e *Env) SendRequests() []string {
	var out []string

	for _, r := range e.Mail.Requests() {
		if sendRoute.MatchString(r) {
			out = append(out, r)
		}
	}

	return out
}

// draftWrites serves draft creates (POST /mail/v4/messages) and updates
// (PUT /mail/v4/messages/{id}) the way Proton is understood to: the sender
// must be one of the user's addresses and the body an armored PGP message.
// ExternalID becomes the Message-Id header; an update that leaves it out
// keeps the draft's, as go-proton-api's fake does. A reply's In-Reply-To and
// References come from its parent's ExternalID.
// Every other request goes on to the read-only mail fake, which refuses
// anything but GET, a send included.
func (e *Env) draftWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, isUpdate := strings.CutPrefix(r.URL.Path, "/mail/v4/messages/")
		isUpdate = isUpdate && r.Method == http.MethodPut && len(id) >= 16 && !strings.Contains(id, "/")
		isCreate := r.Method == http.MethodPost && r.URL.Path == "/mail/v4/messages"

		if !isCreate && !isUpdate {
			next.ServeHTTP(w, r)
			return
		}

		b := e.Mail
		body, _ := io.ReadAll(r.Body)

		b.mu.Lock()
		b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
		b.mu.Unlock()

		e.Writes.mu.Lock()
		e.Writes.drafts = append(e.Writes.drafts, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		e.Writes.mu.Unlock()

		addrs, ok := e.addresses(w, r)
		if !ok {
			return
		}

		var req struct {
			Message struct {
				AddressID  string
				Sender     *mail.Address
				ToList     []*mail.Address
				CCList     []*mail.Address
				BCCList    []*mail.Address
				Subject    string
				Body       string
				MIMEType   string
				Unread     proton.Bool
				ExternalID string
			}
			ParentID string
			Action   *proton.CreateDraftAction
		}

		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()

		if err := dec.Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad draft: "+err.Error())
			return
		}

		m := req.Message

		i := slices.IndexFunc(addrs, func(a proton.Address) bool { return a.ID == m.AddressID })
		if i < 0 || m.Sender == nil || !strings.EqualFold(m.Sender.Address, addrs[i].Email) {
			writeErr(w, http.StatusUnprocessableEntity, "sender is not one of the user's addresses")
			return
		}

		if !strings.HasPrefix(m.Body, "-----BEGIN PGP MESSAGE-----") || (m.MIMEType != "text/plain" && m.MIMEType != "text/html") ||
			m.ToList == nil || m.CCList == nil || m.BCCList == nil {
			writeErr(w, http.StatusUnprocessableEntity, "malformed draft")
			return
		}

		if isUpdate && (req.ParentID != "" || req.Action != nil) {
			writeErr(w, http.StatusBadRequest, "an update takes no parent")
			return
		}

		b.mu.Lock()
		defer b.mu.Unlock()

		parent := b.message(req.ParentID)
		if req.ParentID != "" && (parent == nil || req.Action == nil || *req.Action > proton.ForwardAction) {
			writeErr(w, http.StatusUnprocessableEntity, "bad parent or action")
			return
		}

		msg := &fakeMessage{ID: randID(), ConversationID: randID()}

		if isUpdate {
			if msg = b.message(id); msg == nil {
				writeNotFound(w)
				return
			}

			if msg.Flags&(proton.MessageFlagSent|proton.MessageFlagReceived) != 0 {
				writeErr(w, http.StatusUnprocessableEntity, "message is not a draft")
				return
			}
		} else {
			b.messages = append(b.messages, msg)
		}

		msg.AddressID = m.AddressID
		msg.LabelIDs = []string{proton.AllDraftsLabel, proton.AllMailLabel, proton.DraftsLabel}
		msg.Subject = m.Subject
		msg.Sender = m.Sender
		msg.ToList, msg.CCList, msg.BCCList = m.ToList, m.CCList, m.BCCList
		msg.Time = time.Now().Unix()
		msg.Size = len(m.Body)
		msg.Body = m.Body
		msg.MIMEType = m.MIMEType
		if m.ExternalID != "" {
			msg.ExternalID = m.ExternalID
		}

		headers := map[string]string{"From": m.Sender.String(), "Subject": m.Subject}

		if parent != nil && parent.ExternalID != "" {
			headers["In-Reply-To"] = "<" + parent.ExternalID + ">"
			headers["References"] = "<" + parent.ExternalID + ">"
		}

		for _, h := range []string{"In-Reply-To", "References"} {
			if v, ok := msg.ParsedHeaders[h]; ok && isUpdate {
				headers[h] = v
			}
		}

		if msg.ExternalID != "" {
			headers["Message-Id"] = "<" + msg.ExternalID + ">"
		}

		msg.Header = ""
		for _, h := range []string{"From", "Subject", "Message-Id", "In-Reply-To", "References"} {
			if v, ok := headers[h]; ok {
				msg.Header += h + ": " + v + "\r\n"
			}
		}

		msg.ParsedHeaders = headers

		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Message": msg})
	})
}

// addresses returns the addresses of the user the request is authorized
// as, or answers the request with an error.
func (e *Env) addresses(w http.ResponseWriter, r *http.Request) ([]proton.Address, bool) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, e.Server.GetHostURL()+"/core/v4/addresses", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return nil, false
	}

	for _, h := range []string{"Authorization", "x-pm-uid", "x-pm-appversion"} {
		req.Header.Set(h, r.Header.Get(h))
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return nil, false
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		writeErr(w, http.StatusUnauthorized, "invalid access token")
		return nil, false
	}

	var out struct{ Addresses []proton.Address }
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return nil, false
	}

	return out.Addresses, true
}

// syncPart is an event part as the sync endpoint takes it.
type syncPart struct {
	Type      proton.CalendarEventType
	Data      string
	Signature string
}

type syncEvent struct {
	Permissions           int
	IsPersonalSingleEdit  bool
	Notifications         json.RawMessage
	Color                 *string
	VideoConferencingData json.RawMessage
	SharedKeyPacket       string
	SharedEventContent    []syncPart
	CalendarKeyPacket     string
	CalendarEventContent  []syncPart
	AttendeesEventContent []syncPart
	Attendees             []json.RawMessage
}

// calendarWrites serves PUT /calendar/v1/{id}/events/sync for creates, and
// passes everything else on to the read-only calendar fake. It checks what
// Proton is understood to: the member, that the key packets open with the
// calendar key, the part types, and every part's signature by the member's
// address key. Each event gets its own answer, as Proton's are.
func (e *Env) calendarWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calID, ok := strings.CutPrefix(r.URL.Path, "/calendar/v1/")
		calID, ok2 := strings.CutSuffix(calID, "/events/sync")

		if r.Method != http.MethodPut || !ok || !ok2 || strings.Contains(calID, "/") {
			next.ServeHTTP(w, r)
			return
		}

		b := e.Calendars
		body, _ := io.ReadAll(r.Body)

		b.mu.Lock()
		b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
		b.mu.Unlock()

		e.Writes.mu.Lock()
		e.Writes.syncs = append(e.Writes.syncs, string(body))
		e.Writes.mu.Unlock()

		if ok, err := checkAuth(r, b.hc, b.authURL); err != nil || !ok {
			writeErr(w, http.StatusUnauthorized, "invalid access token")
			return
		}

		var req struct {
			MemberID string
			Events   []struct {
				Overwrite int
				Event     syncEvent
			}
		}

		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()

		if err := dec.Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad sync: "+err.Error())
			return
		}

		b.mu.Lock()
		defer b.mu.Unlock()

		cal, ok := b.calendars[calID]
		if !ok {
			writeErr(w, http.StatusNotFound, "no such calendar")
			return
		}

		if req.MemberID != cal.Members[0].ID {
			writeErr(w, http.StatusUnprocessableEntity, "not a member of this calendar")
			return
		}

		var responses []map[string]any

		for i, item := range req.Events {
			res := map[string]any{"Code": proton.SuccessCode}

			if ev, err := cal.create(item.Event); err != nil {
				res = map[string]any{"Code": 2001, "Error": err.Error()}
			} else {
				res["Event"] = ev
			}

			responses = append(responses, map[string]any{"Index": i, "Response": res})
		}

		writeJSON(w, map[string]any{"Code": 1001, "Responses": responses})
	})
}

// create checks and stores one event from a sync. Called with the backend
// lock held.
func (c *Calendar) create(in syncEvent) (*fakeEvent, error) {
	author := c.Members[0].Email

	open := func(kp string) (*crypto.SessionKey, error) {
		raw, err := base64.StdEncoding.DecodeString(kp)
		if err != nil || len(raw) == 0 {
			return nil, fmt.Errorf("bad key packet")
		}

		return c.calKR.DecryptSessionKey(raw)
	}

	check := func(parts []syncPart, kp string) ([]proton.CalendarEventPart, string, error) {
		var (
			out    []proton.CalendarEventPart
			signed string
		)

		for _, p := range parts {
			plain := p.Data

			switch p.Type {
			case proton.CalendarEventTypeSigned:
				signed = p.Data
			case proton.CalendarEventTypeSigned | proton.CalendarEventTypeEncrypted:
				sk, err := open(kp)
				if err != nil {
					return nil, "", fmt.Errorf("session key: %w", err)
				}

				data, err := base64.StdEncoding.DecodeString(p.Data)
				if err != nil {
					return nil, "", err
				}

				dec, err := sk.Decrypt(data)
				if err != nil {
					return nil, "", fmt.Errorf("decrypt part: %w", err)
				}

				plain = string(dec.GetBinary())
			default:
				return nil, "", fmt.Errorf("part type %d not accepted", p.Type)
			}

			sig, err := crypto.NewPGPSignatureFromArmored(p.Signature)
			if err != nil {
				return nil, "", fmt.Errorf("signature: %w", err)
			}

			if err := c.addrKR.VerifyDetached(crypto.NewPlainMessage([]byte(plain)), sig, crypto.GetUnixTime()); err != nil {
				return nil, "", fmt.Errorf("signature does not verify: %w", err)
			}

			out = append(out, proton.CalendarEventPart{Type: p.Type, Data: p.Data, Signature: p.Signature, Author: author})
		}

		return out, signed, nil
	}

	shared, signed, err := check(in.SharedEventContent, in.SharedKeyPacket)
	if err != nil {
		return nil, fmt.Errorf("shared: %w", err)
	}

	if len(shared) != 2 || signed == "" {
		return nil, fmt.Errorf("shared content needs a signed and an encrypted part")
	}

	calParts, _, err := check(in.CalendarEventContent, in.CalendarKeyPacket)
	if err != nil {
		return nil, fmt.Errorf("calendar: %w", err)
	}

	attParts, _, err := check(in.AttendeesEventContent, in.SharedKeyPacket)
	if err != nil {
		return nil, fmt.Errorf("attendees: %w", err)
	}

	vcal, err := ical.NewDecoder(strings.NewReader(signed)).Decode()
	if err != nil {
		return nil, fmt.Errorf("signed part: %w", err)
	}

	events := vcal.Events()
	if len(events) != 1 {
		return nil, fmt.Errorf("signed part has %d VEVENTs", len(events))
	}

	vev := events[0]

	start, err := vev.DateTimeStart(time.UTC)
	if err != nil {
		return nil, err
	}

	end, err := vev.DateTimeEnd(time.UTC)
	if err != nil {
		return nil, err
	}

	dtstart := vev.Props.Get(ical.PropDateTimeStart)
	now := time.Now().Unix()

	ev := &fakeEvent{CalendarEvent: proton.CalendarEvent{
		ID:                randID(),
		CalendarID:        c.ID,
		SharedEventID:     randID(),
		CreateTime:        now,
		LastEditTime:      now,
		Author:            author,
		Permissions:       proton.CalendarPermissions(in.Permissions),
		SharedKeyPacket:   in.SharedKeyPacket,
		CalendarKeyPacket: in.CalendarKeyPacket,
		SharedEvents:      shared,
		CalendarEvents:    calParts,
		AttendeesEvents:   attParts,
		StartTime:         start.Unix(),
		EndTime:           end.Unix(),
		FullDay:           proton.Bool(dtstart.ValueType() == ical.ValueDate || len(dtstart.Value) == 8),
		StartTimezone:     dtstart.Params.Get(ical.PropTimezoneID),
	}}

	if uid := vev.Props.Get(ical.PropUID); uid != nil {
		ev.UID = uid.Value
	}

	ev.recurring = vev.Props.Get(ical.PropRecurrenceRule) != nil

	c.events = append(c.events, ev)
	c.b.logChange(c.ID, proton.EventCreate, ev, ev.ID)

	return ev, nil
}

// Labels returns "METHOD URI BODY" for every message label action seen.
func (l *WriteLog) Labels() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.labels)
}

// exclusiveLabels are the system folders a message is in one of at a time:
// labelling it with one moves it out of the others.
var exclusiveLabels = []string{proton.InboxLabel, proton.TrashLabel, proton.SpamLabel, proton.ArchiveLabel}

// labelWrites serves PUT /mail/v4/messages/label and /unlabel the way Proton
// is understood to: one answer per message ID, with code 1000 for done and an
// error code for an unknown message, and the change announced on the core
// event stream. Labelling with a system folder moves the message there.
func (e *Env) labelWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action, ok := strings.CutPrefix(r.URL.Path, "/mail/v4/messages/")
		if r.Method != http.MethodPut || !ok || (action != "label" && action != "unlabel") {
			next.ServeHTTP(w, r)
			return
		}

		b := e.Mail
		body, _ := io.ReadAll(r.Body)

		b.mu.Lock()
		b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
		b.times = append(b.times, time.Now())
		b.mu.Unlock()

		e.Writes.mu.Lock()
		e.Writes.labels = append(e.Writes.labels, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		e.Writes.mu.Unlock()

		if ok, err := checkAuth(r, b.hc, b.authURL); err != nil || !ok {
			writeErr(w, http.StatusUnauthorized, "invalid access token")
			return
		}

		var req proton.LabelMessagesReq
		if err := json.Unmarshal(body, &req); err != nil || req.LabelID == "" || len(req.IDs) == 0 {
			writeErr(w, http.StatusBadRequest, "bad label request")
			return
		}

		b.mu.Lock()
		defer b.mu.Unlock()

		responses := make([]map[string]any, 0, len(req.IDs))

		for _, id := range req.IDs {
			m := b.message(id)
			if m == nil {
				responses = append(responses, map[string]any{"ID": id, "Response": map[string]any{"Code": 2501, "Error": "Message does not exist"}})
				continue
			}

			labels := slices.DeleteFunc(slices.Clone(m.LabelIDs), func(l string) bool { return l == req.LabelID })

			if action == "label" {
				if slices.Contains(exclusiveLabels, req.LabelID) {
					labels = slices.DeleteFunc(labels, func(l string) bool { return slices.Contains(exclusiveLabels, l) })
				}

				labels = append(labels, req.LabelID)
			}

			m.LabelIDs = labels
			b.announce(proton.EventUpdate, m.metadata())
			responses = append(responses, map[string]any{"ID": id, "Response": map[string]any{"Code": proton.SuccessCode}})
		}

		writeJSON(w, map[string]any{"Code": proton.MultiCode, "Responses": responses, "UndoToken": map[string]any{"Token": "undo", "ValidUntil": 0}})
	})
}
