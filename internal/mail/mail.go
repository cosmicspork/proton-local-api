// Package mail reads Proton Mail: labels and folders, message metadata
// queries, decrypted messages with their signature status, conversations and
// attachments. Reading never changes the account: no endpoint it calls marks
// a message read, moves it or labels it. Its one write is saving drafts
// (draft.go); nothing in it sends mail.
package mail

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

var (
	// ErrNotFound is returned for an unknown message, conversation or attachment.
	ErrNotFound = errors.New("not found")
	// ErrTooLarge is returned for an attachment larger than MaxAttachmentSize.
	ErrTooLarge = errors.New("attachment is larger than the download limit")
)

// Source is the unsealed session the service reads through.
type Source interface {
	Unsealed() (*proton.Client, *session.Keys, error)
	Get(ctx context.Context, path string, query url.Values, out any) error
	OnSeal(func())
}

// Address is a mailbox name and address.
type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// Label is a system folder, a user folder or a label.
type Label struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Path     string `json:"path,omitempty"`
	ParentID string `json:"parent_id,omitempty"`
	Color    string `json:"color,omitempty"`
	Type     string `json:"type"`
	Total    int    `json:"total"`
	Unread   int    `json:"unread"`
}

// MessageMeta is what a message list shows: no body.
type MessageMeta struct {
	ID             string    `json:"id"`
	ConversationID string    `json:"conversation_id,omitempty"`
	AddressID      string    `json:"address_id"`
	MessageID      string    `json:"message_id,omitempty"`
	Subject        string    `json:"subject"`
	From           *Address  `json:"from,omitempty"`
	To             []Address `json:"to"`
	CC             []Address `json:"cc,omitempty"`
	BCC            []Address `json:"bcc,omitempty"`
	ReplyTo        []Address `json:"reply_to,omitempty"`
	Time           time.Time `json:"time"`
	Size           int       `json:"size"`
	Unread         bool      `json:"unread"`
	Draft          bool      `json:"draft,omitempty"`
	Sent           bool      `json:"sent,omitempty"`
	Replied        bool      `json:"replied,omitempty"`
	RepliedAll     bool      `json:"replied_all,omitempty"`
	Forwarded      bool      `json:"forwarded,omitempty"`
	LabelIDs       []string  `json:"label_ids"`
	NumAttachments int       `json:"num_attachments"`
}

// Service reads mail for the current unseal. It caches senders' public keys
// for signature checks and drops them when the session seals.
type Service struct {
	src    Source
	search Searcher
	w      Writer
	sync   *Sync

	mu     sync.Mutex
	keys   *session.Keys
	senKRs map[string]*crypto.KeyRing // by lower-case email; nil means Proton has none
}

// New builds a Service. Message queries go to Proton's own filters until
// UseSearcher replaces them.
func New(src Source) *Service {
	s := &Service{src: src, senKRs: map[string]*crypto.KeyRing{}}
	s.search = ProtonSearcher{src: src}
	src.OnSeal(s.clear)

	return s
}

// UseSearcher routes message queries through se, such as a local index.
// Call it before serving requests.
func (s *Service) UseSearcher(se Searcher) { s.search = se }

// UseSync answers message queries from sy's index once it is complete, and
// keeps labels and counts as the event stream reports them. Call it before
// serving requests.
func (s *Service) UseSync(sy *Sync) {
	s.search, s.sync = sy, sy
}

func (s *Service) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.keys = nil
	s.senKRs = map[string]*crypto.KeyRing{}
}

// unsealed returns the client and keys, resetting the cache when the keys
// belong to a different unseal.
func (s *Service) unsealed() (*proton.Client, *session.Keys, error) {
	client, keys, err := s.src.Unsealed()
	if err != nil {
		return nil, nil, err
	}

	s.mu.Lock()
	if keys != s.keys {
		s.keys = keys
		s.senKRs = map[string]*crypto.KeyRing{}
	}
	s.mu.Unlock()

	return client, keys, nil
}

// Labels lists system folders, user folders and labels with their message
// counts. With a Sync, what was read once is kept current by the event
// stream and not asked for again.
func (s *Service) Labels(ctx context.Context) ([]Label, error) {
	client, _, err := s.unsealed()
	if err != nil {
		return nil, err
	}

	var cache *labelCache
	if s.sync != nil {
		_, cache = s.sync.current()
	}

	raw, byID, gen := cache.get()

	if raw == nil {
		if raw, err = client.GetLabels(ctx, proton.LabelTypeSystem, proton.LabelTypeFolder, proton.LabelTypeLabel); err != nil {
			return nil, err
		}
	}

	if byID == nil {
		counts, err := client.GetGroupedMessageCount(ctx)
		if err != nil {
			return nil, err
		}

		byID = make(map[string]proton.MessageGroupCount, len(counts))
		for _, c := range counts {
			byID[c.LabelID] = c
		}
	}

	cache.keep(gen, raw, byID)

	out := make([]Label, 0, len(raw))

	for _, l := range raw {
		lb := Label{
			ID:       l.ID,
			Name:     l.Name,
			ParentID: l.ParentID,
			Color:    l.Color,
			Type:     labelType(l.Type),
			Total:    byID[l.ID].Total,
			Unread:   byID[l.ID].Unread,
		}

		if len(l.Path) > 1 {
			lb.Path = strings.Join(l.Path, "/")
		}

		// Proton names both 5 and 15 "All Mail"; 15 leaves out spam and trash.
		if l.ID == almostAllMailLabel {
			lb.Name = "Almost All Mail"
		}

		out = append(out, lb)
	}

	return out, nil
}

func labelType(t proton.LabelType) string {
	switch t {
	case proton.LabelTypeSystem:
		return "system"
	case proton.LabelTypeFolder:
		return "folder"
	case proton.LabelTypeLabel:
		return "label"
	default:
		return "other"
	}
}

// almostAllMailLabel is Proton's All Mail without spam and trash.
const almostAllMailLabel = "15"

// systemLabels are the fixed IDs of Proton's system folders, by the names a
// reader may use instead.
var systemLabels = map[string]string{
	"inbox":     proton.InboxLabel,
	"drafts":    proton.AllDraftsLabel,
	"sent":      proton.AllSentLabel,
	"trash":     proton.TrashLabel,
	"spam":      proton.SpamLabel,
	"all":       proton.AllMailLabel,
	"archive":   proton.ArchiveLabel,
	"starred":   proton.StarredLabel,
	"scheduled": proton.AllScheduledLabel,
	"outbox":    proton.OutboxLabel,
}

// rawMessage is a message as Proton sends it. go-proton-api's types lack
// ConversationID, so its fields are added here.
type rawMessage struct {
	proton.MessageMetadata

	ConversationID string

	Header        string
	ParsedHeaders proton.Headers
	Body          string
	MIMEType      string
	Attachments   []proton.Attachment
}

func (m rawMessage) meta() MessageMeta {
	out := MessageMeta{
		ID:             m.ID,
		ConversationID: m.ConversationID,
		AddressID:      m.AddressID,
		MessageID:      m.ExternalID,
		Subject:        m.Subject,
		From:           address(m.Sender),
		To:             addresses(m.ToList),
		CC:             addresses(m.CCList),
		BCC:            addresses(m.BCCList),
		ReplyTo:        addresses(m.ReplyTos),
		Time:           time.Unix(m.Time, 0).UTC(),
		Size:           m.Size,
		Unread:         bool(m.Unread),
		Draft:          m.IsDraft(),
		Sent:           m.Flags.Has(proton.MessageFlagSent),
		Replied:        bool(m.IsReplied),
		RepliedAll:     bool(m.IsRepliedAll),
		Forwarded:      bool(m.IsForwarded),
		LabelIDs:       m.LabelIDs,
		NumAttachments: m.NumAttachments,
	}

	if out.LabelIDs == nil {
		out.LabelIDs = []string{}
	}

	if out.To == nil {
		out.To = []Address{}
	}

	return out
}

func address(a *mail.Address) *Address {
	if a == nil {
		return nil
	}

	return &Address{Name: a.Name, Address: a.Address}
}

func addresses(list []*mail.Address) []Address {
	var out []Address

	for _, a := range list {
		if a != nil {
			out = append(out, Address{Name: a.Name, Address: a.Address})
		}
	}

	return out
}

// isNotFound reports whether Proton said an item does not exist. It answers
// an unknown message or conversation ID with 422 and code 2501 (or 2001 for
// a malformed one) rather than always 404.
func isNotFound(err error) bool {
	var apiErr *proton.APIError
	if !errors.As(err, &apiErr) {
		return false
	}

	return apiErr.Status == http.StatusNotFound || apiErr.Code == 2501 || apiErr.Code == proton.InvalidValue
}
