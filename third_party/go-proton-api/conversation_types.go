package proton

import "net/mail"

type Conversation struct {
	ID         string
	Subject    string
	Senders    []*mail.Address
	Recipients []*mail.Address

	NumMessages    int
	NumUnread      int
	NumAttachments int
	Time           int64
	Size           int

	Labels []ConversationLabel
}

// ConversationLabel is a label on some of a conversation's messages, with
// the counts for those messages.
type ConversationLabel struct {
	ID                    string
	ContextNumMessages    int
	ContextNumUnread      int
	ContextNumAttachments int
	ContextTime           int64
	ContextSize           int
}

type ConversationPage struct {
	Conversations []Conversation
	Total         int
}
