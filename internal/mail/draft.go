package mail

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// Saving drafts is the only mail write. A draft is created with
// POST /mail/v4/messages and updated with PUT /mail/v4/messages/{id}, as the
// web client does; nothing here sends. go-proton-api's CreateDraft and
// UpdateDraft are not used: they encrypt the body without signing it, and
// their request has no AddressID and always sends an Action, which Proton
// reads as "reply" when a parent is set.

var (
	// ErrInvalidDraft is returned for a draft that cannot be saved as given.
	ErrInvalidDraft = errors.New("invalid draft")
	// ErrNotDraft is returned when updating a message that is not a draft.
	ErrNotDraft = errors.New("not a draft: only drafts can be updated")
)

// Writer sends the writes the session allows (session.Manager.Write).
type Writer interface {
	Write(ctx context.Context, method, path string, body, out any) error
}

// WithWriter lets the service save drafts through w.
func (s *Service) WithWriter(w Writer) *Service {
	s.w = w
	return s
}

// Draft is a draft as a reader writes it.
type Draft struct {
	// From is the sending address: one of the account's own, enabled for
	// sending.
	From    string    `json:"from"`
	To      []Address `json:"to"`
	CC      []Address `json:"cc"`
	BCC     []Address `json:"bcc"`
	Subject string    `json:"subject"`
	// Text or HTML is the body; at most one may be set.
	Text string `json:"text"`
	HTML string `json:"html"`
	// ParentID makes the draft a reply to (or forward of) that message, and
	// Action says which: "reply" (default), "reply_all" or "forward".
	// Proton derives In-Reply-To and References from the parent; its draft
	// API takes no headers of its own. Only on create.
	ParentID string `json:"parent_id,omitempty"`
	Action   string `json:"action,omitempty"`
}

var draftActions = map[string]proton.CreateDraftAction{
	"reply":     proton.ReplyAction,
	"reply_all": proton.ReplyAllAction,
	"forward":   proton.ForwardAction,
}

// draftMessage is the Message of a draft request, with Proton's field names.
type draftMessage struct {
	AddressID string
	Sender    *mail.Address
	ToList    []*mail.Address
	CCList    []*mail.Address
	BCCList   []*mail.Address
	Subject   string
	Body      string
	MIMEType  string
	Unread    proton.Bool
}

type createDraftReq struct {
	Message  draftMessage
	ParentID string                    `json:",omitempty"`
	Action   *proton.CreateDraftAction `json:",omitempty"`
}

type updateDraftReq struct {
	Message draftMessage
}

type draftRes struct {
	Message struct{ ID string }
}

// CreateDraft saves a new draft and returns it as the reader reads it back.
func (s *Service) CreateDraft(ctx context.Context, d Draft) (*Message, error) {
	keys, err := s.writable()
	if err != nil {
		return nil, err
	}

	req := createDraftReq{}

	if d.ParentID != "" {
		action, ok := draftActions[strings.ToLower(cmp.Or(d.Action, "reply"))]
		if !ok {
			return nil, fmt.Errorf("%w: action must be reply, reply_all or forward", ErrInvalidDraft)
		}

		if _, err := s.fetchMessage(ctx, d.ParentID); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("%w: parent message %s not found", ErrInvalidDraft, d.ParentID)
			}

			return nil, err
		}

		req.ParentID, req.Action = d.ParentID, &action
	} else if d.Action != "" {
		return nil, fmt.Errorf("%w: action needs parent_id", ErrInvalidDraft)
	}

	if req.Message, err = buildDraft(keys, d); err != nil {
		return nil, err
	}

	var res draftRes
	if err := s.w.Write(ctx, http.MethodPost, "/mail/v4/messages", req, &res); err != nil {
		return nil, err
	}

	return s.readBack(ctx, res.Message.ID), nil
}

// UpdateDraft replaces a draft's sender, recipients, subject and body.
// Attachments it has are kept; its sender cannot change while it has any,
// since their keys are sealed to the old address.
func (s *Service) UpdateDraft(ctx context.Context, id string, d Draft) (*Message, error) {
	keys, err := s.writable()
	if err != nil {
		return nil, err
	}

	if d.ParentID != "" || d.Action != "" {
		return nil, fmt.Errorf("%w: parent_id and action are set when a draft is created", ErrInvalidDraft)
	}

	path := "/mail/v4/messages/" + url.PathEscape(id)
	if !session.WriteAllowed(http.MethodPut, path) {
		return nil, fmt.Errorf("message %s: %w", id, ErrNotFound)
	}

	msg, err := buildDraft(keys, d)
	if err != nil {
		return nil, err
	}

	old, err := s.fetchMessage(ctx, id)
	if err != nil {
		return nil, err
	}

	if !old.IsDraft() {
		return nil, ErrNotDraft
	}

	if old.AddressID != msg.AddressID && old.NumAttachments > 0 {
		return nil, fmt.Errorf("%w: the draft has attachments, so from cannot change", ErrInvalidDraft)
	}

	var res draftRes
	if err := s.w.Write(ctx, http.MethodPut, path, updateDraftReq{Message: msg}, &res); err != nil {
		return nil, err
	}

	return s.readBack(ctx, id), nil
}

func (s *Service) writable() (*session.Keys, error) {
	if s.w == nil {
		return nil, session.ErrWritesDisabled
	}

	_, keys, err := s.unsealed()

	return keys, err
}

// readBack reads a saved draft through the normal read path, so the answer
// shows what Proton stored and whether its signature verifies. The draft is
// saved even if this read fails.
func (s *Service) readBack(ctx context.Context, id string) *Message {
	msg, err := s.Message(ctx, id)
	if err != nil {
		return &Message{MessageMeta: MessageMeta{ID: id, Draft: true}, Error: "saved, but reading it back failed: " + err.Error()}
	}

	return msg
}

// buildDraft checks d and encrypts its body to the sending address's
// primary key, signed by the same key, as Proton's clients store drafts.
func buildDraft(keys *session.Keys, d Draft) (draftMessage, error) {
	invalid := func(format string, args ...any) (draftMessage, error) {
		return draftMessage{}, fmt.Errorf("%w: "+format, append([]any{ErrInvalidDraft}, args...)...)
	}

	addr, ok := keys.AddressByEmail(strings.TrimSpace(d.From))
	if d.From == "" {
		return invalid("from is required")
	} else if !ok {
		return invalid("from %q is not one of this account's addresses", d.From)
	} else if addr.Status != proton.AddressStatusEnabled || !bool(addr.Send) {
		return invalid("address %s cannot send", addr.Email)
	}

	if strings.ContainsAny(d.Subject, "\r\n") {
		return invalid("subject must be one line")
	}

	if d.Text != "" && d.HTML != "" {
		return invalid("set text or html, not both")
	}

	body, mimeType := d.Text, "text/plain"
	if d.HTML != "" {
		body, mimeType = d.HTML, "text/html"
	}

	msg := draftMessage{
		AddressID: addr.ID,
		Sender:    &mail.Address{Name: addr.DisplayName, Address: addr.Email},
		Subject:   d.Subject,
		MIMEType:  mimeType,
	}

	for _, list := range []struct {
		name string
		in   []Address
		out  *[]*mail.Address
	}{{"to", d.To, &msg.ToList}, {"cc", d.CC, &msg.CCList}, {"bcc", d.BCC, &msg.BCCList}} {
		*list.out = []*mail.Address{}

		for _, a := range list.in {
			parsed, err := mail.ParseAddress(a.Address)
			if err != nil || parsed.Name != "" || strings.ContainsAny(a.Name, "\r\n") {
				return invalid("%s: %q is not an email address", list.name, a.Address)
			}

			*list.out = append(*list.out, &mail.Address{Name: a.Name, Address: parsed.Address})
		}
	}

	kr, err := keys.AddressKeyRing(addr.ID)
	if err != nil {
		return draftMessage{}, err
	}

	// The web client strips trailing spaces before encrypting a body.
	enc, err := kr.Encrypt(crypto.NewPlainMessageFromString(stripTrailingSpaces(body)), kr)
	if err != nil {
		return draftMessage{}, fmt.Errorf("encrypt draft: %w", err)
	}

	if msg.Body, err = enc.GetArmored(); err != nil {
		return draftMessage{}, fmt.Errorf("armor draft: %w", err)
	}

	return msg, nil
}

func stripTrailingSpaces(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		cr := strings.HasSuffix(l, "\r")
		lines[i] = strings.TrimRight(strings.TrimSuffix(l, "\r"), " \t")

		if cr {
			lines[i] += "\r"
		}
	}

	return strings.Join(lines, "\n")
}
