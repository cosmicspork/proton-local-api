package mail

import (
	"context"
	"encoding/base64"
	"fmt"
)

// MaxAttachmentSize caps one attachment download. Proton limits a message's
// attachments to 25 MB.
const MaxAttachmentSize = 32 << 20

// AttachmentData is a decrypted attachment.
type AttachmentData struct {
	Attachment

	Data         []byte
	Verification Verification
}

// Attachment downloads and decrypts one attachment of a message. Its key
// packets come from the message, so the message is fetched first.
func (s *Service) Attachment(ctx context.Context, messageID, attachmentID string) (*AttachmentData, error) {
	client, keys, err := s.unsealed()
	if err != nil {
		return nil, err
	}

	raw, err := s.fetchMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}

	idx := -1

	for i, a := range raw.Attachments {
		if a.ID == attachmentID {
			idx = i
			break
		}
	}

	if attachmentID == "" || idx < 0 {
		return nil, fmt.Errorf("attachment %s: %w", attachmentID, ErrNotFound)
	}

	att := raw.Attachments[idx]
	if att.Size > MaxAttachmentSize {
		return nil, fmt.Errorf("%w (%d bytes, limit %d)", ErrTooLarge, att.Size, MaxAttachmentSize)
	}

	addrKR := keys.AddrKRs[raw.AddressID]
	if addrKR == nil {
		return nil, fmt.Errorf("no unlocked key for address %s", raw.AddressID)
	}

	kp, err := base64.StdEncoding.DecodeString(att.KeyPackets)
	if err != nil {
		return nil, fmt.Errorf("attachment key packets: %w", err)
	}

	sk, err := addrKR.DecryptSessionKey(kp)
	if err != nil {
		return nil, fmt.Errorf("decrypt attachment key: %w", err)
	}

	enc, err := client.GetAttachment(ctx, att.ID)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("attachment %s: %w", attachmentID, ErrNotFound)
		}

		return nil, err
	}

	plain, err := sk.Decrypt(enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt attachment: %w", err)
	}

	out := &AttachmentData{Attachment: attachmentMeta(att), Data: plain.GetBinary(), Verification: Unsigned}

	if att.Signature != "" {
		sender := ""
		if raw.Sender != nil {
			sender = raw.Sender.Address
		}

		verifier := ownKeyRing(keys, sender)
		if verifier == nil {
			if verifier, err = s.senderKeyRing(ctx, client, sender); err != nil {
				return nil, err
			}
		}

		out.Verification = verifyDetached(out.Data, att.Signature, verifier)
	}

	return out, nil
}
