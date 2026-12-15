package proton

import (
	"context"
	"fmt"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/go-resty/resty/v2"
)

func (c *Client) CreateDraft(ctx context.Context, addrKR *crypto.KeyRing, req CreateDraftReq) (Message, error) {
	var res struct {
		Message Message
	}

	arm, err := encryptDraftBody(addrKR, req.Message.Body)
	if err != nil {
		return Message{}, err
	}

	req.Message.Body = arm

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetBody(req).SetResult(&res).Post("/mail/v4/messages")
	}); err != nil {
		return Message{}, err
	}

	return res.Message, nil
}

func (c *Client) UpdateDraft(ctx context.Context, draftID string, addrKR *crypto.KeyRing, req UpdateDraftReq) (Message, error) {
	var res struct {
		Message Message
	}

	if req.Message.Body != "" {
		arm, err := encryptDraftBody(addrKR, req.Message.Body)
		if err != nil {
			return Message{}, err
		}

		req.Message.Body = arm
	}

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetBody(req).SetResult(&res).Put("/mail/v4/messages/" + draftID)
	}); err != nil {
		return Message{}, err
	}

	return res.Message, nil
}

func (c *Client) SendDraft(ctx context.Context, draftID string, req SendDraftReq) (Message, error) {
	var res struct {
		Sent Message
	}

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetBody(req).SetResult(&res).Post("/mail/v4/messages/" + draftID)
	}); err != nil {
		return Message{}, err
	}

	return res.Sent, nil
}

// encryptDraftBody encrypts a draft body to the first key of addrKR and
// signs it with the same key, as Proton's clients store drafts.
func encryptDraftBody(addrKR *crypto.KeyRing, body string) (string, error) {
	kr, err := addrKR.FirstKey()
	if err != nil {
		return "", fmt.Errorf("failed to get first key: %w", err)
	}

	enc, err := kr.Encrypt(crypto.NewPlainMessageFromString(body), kr)
	if err != nil {
		return "", fmt.Errorf("failed to encrypt draft: %w", err)
	}

	arm, err := enc.GetArmored()
	if err != nil {
		return "", fmt.Errorf("failed to armor draft: %w", err)
	}

	return arm, nil
}
