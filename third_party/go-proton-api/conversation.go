package proton

import (
	"context"
	"net/url"

	"github.com/go-resty/resty/v2"
)

// ListConversations returns one page of conversations matching query, with
// the parameters the web client sends (Page, PageSize, Sort, Desc, LabelID,
// Keyword, From, Recipients, Subject, Begin, End, Unread).
func (c *Client) ListConversations(ctx context.Context, query url.Values) (ConversationPage, error) {
	var res ConversationPage

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetQueryParamsFromValues(query).SetResult(&res).Get("/mail/v4/conversations")
	}); err != nil {
		return ConversationPage{}, err
	}

	return res, nil
}

// GetConversation returns a conversation and its messages. Proton may leave
// out a message's body; GetMessage fetches it.
func (c *Client) GetConversation(ctx context.Context, conversationID string) (Conversation, []Message, error) {
	var res struct {
		Conversation Conversation
		Messages     []Message
	}

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetResult(&res).Get("/mail/v4/conversations/" + url.PathEscape(conversationID))
	}); err != nil {
		return Conversation{}, nil, err
	}

	return res.Conversation, res.Messages, nil
}
