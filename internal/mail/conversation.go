package mail

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/ProtonMail/go-proton-api"
)

// MaxThreadBodies caps how many messages of one conversation are decrypted
// in one request; each one not already in the conversation answer costs a
// request to Proton.
const MaxThreadBodies = 50

// Conversation is a thread as a conversation list shows it.
type Conversation struct {
	ID             string    `json:"id"`
	Subject        string    `json:"subject"`
	Senders        []Address `json:"senders"`
	Recipients     []Address `json:"recipients"`
	NumMessages    int       `json:"num_messages"`
	NumUnread      int       `json:"num_unread"`
	NumAttachments int       `json:"num_attachments"`
	Time           time.Time `json:"time"`
	Size           int       `json:"size"`
	LabelIDs       []string  `json:"label_ids"`
}

// ConversationPage is one page of a conversation query.
type ConversationPage struct {
	Conversations []Conversation `json:"conversations"`
	Total         int            `json:"total"`
	Page          int            `json:"page"`
	PageSize      int            `json:"page_size"`
}

// Thread is a conversation with its messages, oldest first. Messages carry
// headers, bodies and attachments only when bodies were asked for.
type Thread struct {
	Conversation

	Messages []*Message `json:"messages"`
	// Truncated is set when bodies were asked for but only the newest
	// MaxThreadBodies messages got them.
	Truncated bool `json:"truncated,omitempty"`
}

type rawConversation struct {
	ID             string
	Subject        string
	Senders        []Address
	Recipients     []Address
	NumMessages    int
	NumUnread      int
	NumAttachments int
	Time           int64
	Size           int
	Labels         []struct{ ID string }
}

func (c rawConversation) conversation() Conversation {
	out := Conversation{
		ID:             c.ID,
		Subject:        c.Subject,
		Senders:        c.Senders,
		Recipients:     c.Recipients,
		NumMessages:    c.NumMessages,
		NumUnread:      c.NumUnread,
		NumAttachments: c.NumAttachments,
		Time:           time.Unix(c.Time, 0).UTC(),
		Size:           c.Size,
		LabelIDs:       []string{},
	}

	for _, l := range c.Labels {
		out.LabelIDs = append(out.LabelIDs, l.ID)
	}

	if out.Senders == nil {
		out.Senders = []Address{}
	}

	if out.Recipients == nil {
		out.Recipients = []Address{}
	}

	return out
}

// Conversations lists threads matching q, newest first. Proton matches q
// against the threads' messages' metadata.
func (s *Service) Conversations(ctx context.Context, q Query) (*ConversationPage, error) {
	if _, _, err := s.unsealed(); err != nil {
		return nil, err
	}

	q = q.Normalize()

	var res struct {
		Conversations []rawConversation
		Total         int
	}

	if err := s.src.Get(ctx, "/mail/v4/conversations", q.values(), &res); err != nil {
		return nil, err
	}

	page := &ConversationPage{Conversations: make([]Conversation, 0, len(res.Conversations)), Total: res.Total, Page: q.Page, PageSize: q.PageSize}
	for _, c := range res.Conversations {
		page.Conversations = append(page.Conversations, c.conversation())
	}

	return page, nil
}

// Conversation reads one thread. With bodies, the newest MaxThreadBodies
// messages are decrypted; a message whose body the conversation answer
// leaves out is fetched on its own.
func (s *Service) Conversation(ctx context.Context, id string, bodies bool) (*Thread, error) {
	client, keys, err := s.unsealed()
	if err != nil {
		return nil, err
	}

	if id == "" {
		return nil, ErrNotFound
	}

	var res struct {
		Conversation rawConversation
		Messages     []proton.Message
	}

	if err := s.src.Get(ctx, "/mail/v4/conversations/"+url.PathEscape(id), nil, &res); err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("conversation %s: %w", id, ErrNotFound)
		}

		return nil, err
	}

	if res.Conversation.ID == "" {
		return nil, fmt.Errorf("conversation %s: %w", id, ErrNotFound)
	}

	msgs := res.Messages
	slices.SortStableFunc(msgs, func(a, b proton.Message) int { return cmp.Compare(a.Time, b.Time) })

	th := &Thread{Conversation: res.Conversation.conversation(), Messages: make([]*Message, 0, len(msgs))}

	first := 0
	if bodies && len(msgs) > MaxThreadBodies {
		first, th.Truncated = len(msgs)-MaxThreadBodies, true
	}

	for i, m := range msgs {
		if !bodies || i < first {
			th.Messages = append(th.Messages, &Message{MessageMeta: messageMeta(m.MessageMetadata)})
			continue
		}

		full := m
		if full.Body == "" {
			if full, err = s.fetchMessage(ctx, m.ID); err != nil {
				return nil, err
			}
		}

		th.Messages = append(th.Messages, s.decryptMessage(ctx, client, keys, full))
	}

	return th, nil
}
