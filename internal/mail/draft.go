package mail

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	"github.com/ProtonMail/gluon/rfc822"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// Saving drafts is the only mail write. A draft is created with
// POST /mail/v4/messages and updated with PUT /mail/v4/messages/{id}, as the
// web client does, through go-proton-api's CreateDraft and UpdateDraft (the
// library copy signs the body, sends AddressID, and sends Action only with
// a parent); nothing here sends.
//
// Proton's draft API takes no headers, so a new draft is given its
// Message-ID through ExternalID, the field Proton Bridge fills from the
// Message-ID of a draft it saves. Proton stores it without angle brackets,
// as it reports received mail's, and an update carries it forward.

var (
	// ErrInvalidDraft is returned for a draft that cannot be saved as given.
	ErrInvalidDraft = errors.New("invalid draft")
	// ErrNotDraft is returned when updating a message that is not a draft.
	ErrNotDraft = errors.New("not a draft: only drafts can be updated")
)

// Writer saves drafts through the session's write gate (session.Manager).
type Writer interface {
	CreateDraft(ctx context.Context, addrKR *crypto.KeyRing, req proton.CreateDraftReq) (proton.Message, error)
	UpdateDraft(ctx context.Context, draftID string, addrKR *crypto.KeyRing, req proton.UpdateDraftReq) (proton.Message, error)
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

// CreateDraft saves a new draft and returns it as the reader reads it back.
func (s *Service) CreateDraft(ctx context.Context, d Draft) (*Message, error) {
	keys, err := s.writable()
	if err != nil {
		return nil, err
	}

	req := proton.CreateDraftReq{}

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

		req.ParentID, req.Action = d.ParentID, action
	} else if d.Action != "" {
		return nil, fmt.Errorf("%w: action needs parent_id", ErrInvalidDraft)
	}

	var kr *crypto.KeyRing

	if req.Message, kr, err = buildDraft(keys, d); err != nil {
		return nil, err
	}

	req.Message.ExternalID = newMessageID(req.Message.Sender.Address)

	res, err := s.w.CreateDraft(ctx, kr, req)
	if err != nil {
		return nil, err
	}

	return s.readBack(ctx, res.ID, cmp.Or(res.ExternalID, req.Message.ExternalID)), nil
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

	if !session.WriteAllowed(http.MethodPut, "/mail/v4/messages/"+url.PathEscape(id)) {
		return nil, fmt.Errorf("message %s: %w", id, ErrNotFound)
	}

	msg, kr, err := buildDraft(keys, d)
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

	// Sent rather than left out, so the draft keeps its Message-ID whether
	// or not Proton clears a field an update omits. A draft saved without
	// one (before this service set it, or elsewhere) is not given one.
	msg.ExternalID = old.ExternalID

	res, err := s.w.UpdateDraft(ctx, id, kr, proton.UpdateDraftReq{Message: msg})
	if err != nil {
		return nil, err
	}

	return s.readBack(ctx, id, cmp.Or(res.ExternalID, old.ExternalID)), nil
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
func (s *Service) readBack(ctx context.Context, id, messageID string) *Message {
	msg, err := s.Message(ctx, id)
	if err != nil {
		return &Message{MessageMeta: MessageMeta{ID: id, MessageID: messageID, Draft: true}, Error: "saved, but reading it back failed: " + err.Error()}
	}

	return msg
}

// messageIDDomain is the right side of a draft's Message-ID when the sending
// address has no usable domain.
const messageIDDomain = "proton-local-api"

// newMessageID returns a new RFC 5322 msg-id without its angle brackets:
// 21 random bytes at the sending address's domain.
func newMessageID(email string) string {
	b := make([]byte, 21)
	_, _ = rand.Read(b)

	domain := messageIDDomain
	if i := strings.LastIndexByte(email, '@'); i >= 0 && isDomain(email[i+1:]) {
		domain = strings.ToLower(email[i+1:])
	}

	return base64.RawURLEncoding.EncodeToString(b) + "@" + domain
}

// isDomain reports whether s is a host name usable as a msg-id's id-right:
// letters, digits and hyphens in dot-separated labels.
func isDomain(s string) bool {
	if s == "" {
		return false
	}

	for label := range strings.SplitSeq(s, ".") {
		if label == "" {
			return false
		}

		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}

	return true
}

// buildDraft checks d and returns it as Proton's draft, with the keyring of
// the sending address's primary key, which the body is encrypted to and
// signed with.
func buildDraft(keys *session.Keys, d Draft) (proton.DraftTemplate, *crypto.KeyRing, error) {
	invalid := func(format string, args ...any) (proton.DraftTemplate, *crypto.KeyRing, error) {
		return proton.DraftTemplate{}, nil, fmt.Errorf("%w: "+format, append([]any{ErrInvalidDraft}, args...)...)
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

	msg := proton.DraftTemplate{
		AddressID: addr.ID,
		Sender:    &mail.Address{Name: addr.DisplayName, Address: addr.Email},
		Subject:   d.Subject,
		// The web client strips trailing spaces before encrypting a body.
		Body:     stripTrailingSpaces(body),
		MIMEType: rfc822.MIMEType(mimeType),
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
		return proton.DraftTemplate{}, nil, err
	}

	return msg, kr, nil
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
