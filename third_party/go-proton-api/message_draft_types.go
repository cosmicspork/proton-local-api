package proton

import (
	"encoding/json"
	"net/mail"

	"github.com/ProtonMail/gluon/rfc822"
)

type DraftTemplate struct {
	// AddressID is the address the draft is sent from. Without it Proton
	// picks one from Sender.
	AddressID string `json:",omitempty"`

	Subject  string
	Sender   *mail.Address
	ToList   []*mail.Address
	CCList   []*mail.Address
	BCCList  []*mail.Address
	Body     string
	MIMEType rfc822.MIMEType
	Unread   Bool

	ExternalID string `json:",omitempty"`
}

type CreateDraftAction int

const (
	ReplyAction CreateDraftAction = iota
	ReplyAllAction
	ForwardAction
	AutoResponseAction
	ReadReceiptAction
)

type CreateDraftReq struct {
	Message              DraftTemplate
	AttachmentKeyPackets []string `json:",omitempty"`

	// ParentID makes the draft a reply to or forward of that message, and
	// Action says which. Action is sent only with a ParentID: Proton reads
	// it (ReplyAction is zero) whenever it is present.
	ParentID string `json:",omitempty"`
	Action   CreateDraftAction
}

func (req CreateDraftReq) MarshalJSON() ([]byte, error) {
	type plain CreateDraftReq

	if req.ParentID != "" {
		return json.Marshal(plain(req))
	}

	return json.Marshal(struct {
		plain

		Action *CreateDraftAction `json:",omitempty"`
	}{plain: plain(req)})
}

type UpdateDraftReq struct {
	Message              DraftTemplate
	AttachmentKeyPackets []string `json:",omitempty"`
}
