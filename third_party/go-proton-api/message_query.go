package proton

import (
	"context"
	"net/url"

	"github.com/go-resty/resty/v2"
)

// MessageMetadataPage is one page of a message list.
type MessageMetadataPage struct {
	Messages []MessageMetadata
	Total    int

	// Stale says Proton's index is behind; the page may miss messages.
	Stale Bool
}

// ListMessageMetadata returns one page of message metadata matching query,
// with the parameters the web client sends (Page, PageSize, Sort, Desc,
// LabelID, Keyword, From, Recipients, Subject, Begin, End, EndID, Unread).
// Unlike GetMessageMetadataPage it filters on more than MessageFilter has,
// sends a plain GET, and returns a stale page instead of retrying it.
func (c *Client) ListMessageMetadata(ctx context.Context, query url.Values) (MessageMetadataPage, error) {
	var res MessageMetadataPage

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetQueryParamsFromValues(query).SetResult(&res).Get("/mail/v4/messages")
	}); err != nil {
		return MessageMetadataPage{}, err
	}

	return res, nil
}
