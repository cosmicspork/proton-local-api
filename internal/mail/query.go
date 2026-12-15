package mail

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/go-proton-api"
)

const (
	// DefaultPageSize is the page size when a query names none.
	DefaultPageSize = 50
	// MaxPageSize caps one page: readers page through results, they do not
	// export the mailbox.
	MaxPageSize = 100
)

// Query selects messages or conversations. Empty fields do not filter.
type Query struct {
	// Text is free text. Proton matches it against metadata (subject,
	// sender, recipients); a local index can match bodies too.
	Text    string
	LabelID string
	From    string
	To      string
	Subject string
	After   time.Time
	Before  time.Time
	Unread  *bool

	Page     int
	PageSize int
}

// Normalize applies defaults and limits, and maps system folder names
// (inbox, sent, ...) to their label IDs.
func (q Query) Normalize() Query {
	if q.PageSize <= 0 {
		q.PageSize = DefaultPageSize
	}

	q.PageSize = min(q.PageSize, MaxPageSize)
	q.Page = max(q.Page, 0)

	if id, ok := systemLabels[strings.ToLower(q.LabelID)]; ok {
		q.LabelID = id
	}

	return q
}

// MessagePage is one page of a message query.
type MessagePage struct {
	Messages []MessageMeta `json:"messages"`
	Total    int           `json:"total"`
	Page     int           `json:"page"`
	PageSize int           `json:"page_size"`
	// Source names what answered: "proton" for Proton's metadata filters.
	Source string `json:"source"`
}

// Searcher answers message queries. ProtonSearcher uses Proton's own
// filters; the local index can stand in for it to search bodies.
type Searcher interface {
	SearchMessages(ctx context.Context, q Query) (*MessagePage, error)
}

// ProtonSearcher queries Proton's message list with its metadata filters.
type ProtonSearcher struct {
	src Source
}

// SearchMessages asks Proton for one page of matching messages, newest first.
func (p ProtonSearcher) SearchMessages(ctx context.Context, q Query) (*MessagePage, error) {
	q = q.Normalize()

	var res struct {
		Messages []proton.MessageMetadata
		Total    int
	}

	if err := p.src.Get(ctx, "/mail/v4/messages", q.values(), &res); err != nil {
		return nil, err
	}

	page := &MessagePage{Messages: make([]MessageMeta, 0, len(res.Messages)), Total: res.Total, Page: q.Page, PageSize: q.PageSize, Source: "proton"}
	for _, m := range res.Messages {
		page.Messages = append(page.Messages, messageMeta(m))
	}

	return page, nil
}

// values renders q as the query parameters the web client sends for message
// and conversation lists.
func (q Query) values() url.Values {
	v := url.Values{
		"Page":     {strconv.Itoa(q.Page)},
		"PageSize": {strconv.Itoa(q.PageSize)},
		"Sort":     {"Time"},
		"Desc":     {"1"},
	}

	set := func(k, val string) {
		if val != "" {
			v.Set(k, val)
		}
	}

	set("LabelID", q.LabelID)
	set("Keyword", q.Text)
	set("From", q.From)
	set("Recipients", q.To)
	set("Subject", q.Subject)

	if !q.After.IsZero() {
		v.Set("Begin", strconv.FormatInt(q.After.Unix(), 10))
	}

	if !q.Before.IsZero() {
		v.Set("End", strconv.FormatInt(q.Before.Unix(), 10))
	}

	if q.Unread != nil {
		v.Set("Unread", map[bool]string{true: "1", false: "0"}[*q.Unread])
	}

	return v
}
