package mail

import (
	"cmp"
	"context"
	"net/mail"
	"slices"
	"strings"
)

// SearchMessages answers from the index once the backfill is complete, and
// from Proton's own filters until then. The local answer follows Proton's:
// the same filters over the same metadata, newest first, paged the same way.
func (s *Sync) SearchMessages(ctx context.Context, q Query) (*MessagePage, error) {
	q = q.Normalize()

	if page := s.searchIndex(q); page != nil {
		return page, nil
	}

	return s.live.SearchMessages(ctx, q)
}

func (s *Sync) searchIndex(q Query) *MessagePage {
	r, _ := s.current()
	if r == nil {
		return nil
	}

	select {
	case <-r.loaded:
	default:
		return nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.state == nil || !r.state.Complete {
		return nil
	}

	f := newFilter(q)

	var hits []*indexedMessage

	for _, m := range r.msgs {
		if f.matches(m) {
			hits = append(hits, m)
		}
	}

	slices.SortFunc(hits, func(a, b *indexedMessage) int {
		return cmp.Or(cmp.Compare(b.Time, a.Time), cmp.Compare(b.ID, a.ID))
	})

	page := &MessagePage{Total: len(hits), Page: q.Page, PageSize: q.PageSize, Source: "index"}

	start := min(q.Page*q.PageSize, len(hits))
	hits = hits[start:min(start+q.PageSize, len(hits))]

	page.Messages = make([]MessageMeta, 0, len(hits))
	for _, m := range hits {
		page.Messages = append(page.Messages, m.meta())
	}

	return page
}

// filter is a Query prepared for matching: free text is split into words,
// each of which must appear in the subject or an address.
type filter struct {
	q     Query
	words []string
	from  string
	to    string
	subj  string
	after int64
	until int64
}

func newFilter(q Query) *filter {
	f := &filter{
		q:     q,
		words: strings.Fields(strings.ToLower(q.Text)),
		from:  strings.ToLower(q.From),
		to:    strings.ToLower(q.To),
		subj:  strings.ToLower(q.Subject),
	}

	if !q.After.IsZero() {
		f.after = q.After.Unix()
	}

	if !q.Before.IsZero() {
		f.until = q.Before.Unix()
	}

	return f
}

func (f *filter) matches(m *indexedMessage) bool {
	if f.q.LabelID != "" && !slices.Contains(m.LabelIDs, f.q.LabelID) {
		return false
	}

	if f.q.Unread != nil && bool(m.Unread) != *f.q.Unread {
		return false
	}

	if f.after != 0 && m.Time < f.after {
		return false
	}

	if f.until != 0 && m.Time > f.until {
		return false
	}

	if f.subj != "" && !containsLower(m.Subject, f.subj) {
		return false
	}

	sender := []*mail.Address{m.Sender}
	recipients := slices.Concat(m.ToList, m.CCList, m.BCCList)

	if f.from != "" && !anyAddress(sender, f.from) {
		return false
	}

	if f.to != "" && !anyAddress(recipients, f.to) {
		return false
	}

	for _, w := range f.words {
		if !containsLower(m.Subject, w) && !anyAddress(sender, w) && !anyAddress(recipients, w) {
			return false
		}
	}

	return true
}

func anyAddress(list []*mail.Address, needle string) bool {
	return slices.ContainsFunc(list, func(a *mail.Address) bool {
		return a != nil && (containsLower(a.Address, needle) || containsLower(a.Name, needle))
	})
}

// containsLower reports whether s contains needle, which is lower case.
func containsLower(s, needle string) bool {
	return strings.Contains(strings.ToLower(s), needle)
}
