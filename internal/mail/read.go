package mail

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/constants"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// Verification is the outcome of checking a message's or an attachment's
// signature.
type Verification string

const (
	// Verified: the signature matched a key of the sender's.
	Verified Verification = "verified"
	// Unverified: signed, but by no key we could find for the sender (an
	// outside sender, or a key Proton no longer lists).
	Unverified Verification = "unverified"
	// Failed: the signature did not match. The content is still returned.
	Failed Verification = "failed"
	// Unsigned: there was no signature.
	Unsigned Verification = "unsigned"
)

// Attachment describes one attachment. Embedded ones were found inside a
// PGP/MIME body and have no ID of their own to download by.
type Attachment struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	MIMEType    string `json:"mime_type"`
	Disposition string `json:"disposition,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
	Embedded    bool   `json:"embedded,omitempty"`
}

// Message is a decrypted message.
type Message struct {
	MessageMeta

	Headers  map[string][]string `json:"headers,omitempty"`
	MIMEType string              `json:"mime_type,omitempty"`
	Text     string              `json:"text,omitempty"`
	HTML     string              `json:"html,omitempty"`
	// TextFromHTML says Text was derived from the HTML body.
	TextFromHTML bool         `json:"text_from_html,omitempty"`
	Verification Verification `json:"verification,omitempty"`
	Attachments  []Attachment `json:"attachments,omitempty"`
	// Error is set when the body could not be decrypted; the metadata and
	// headers are still returned.
	Error string `json:"error,omitempty"`
}

// Messages runs a message query through the service's Searcher.
func (s *Service) Messages(ctx context.Context, q Query) (*MessagePage, error) {
	if _, _, err := s.unsealed(); err != nil {
		return nil, err
	}

	return s.search.SearchMessages(ctx, q.Normalize())
}

// Message fetches and decrypts one message. Fetching it does not mark it
// read: Proton only changes read state through its explicit read and unread
// calls, which this package never makes.
func (s *Service) Message(ctx context.Context, id string) (*Message, error) {
	client, keys, err := s.unsealed()
	if err != nil {
		return nil, err
	}

	raw, err := s.fetchMessage(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.decryptMessage(ctx, client, keys, raw), nil
}

func (s *Service) fetchMessage(ctx context.Context, id string) (proton.Message, error) {
	if id == "" {
		return proton.Message{}, ErrNotFound
	}

	client, _, err := s.src.Unsealed()
	if err != nil {
		return proton.Message{}, err
	}

	msg, err := client.GetMessage(ctx, url.PathEscape(id))
	if err != nil {
		if isNotFound(err) {
			return proton.Message{}, fmt.Errorf("message %s: %w", id, ErrNotFound)
		}

		return proton.Message{}, err
	}

	if msg.ID == "" {
		return proton.Message{}, fmt.Errorf("message %s: %w", id, ErrNotFound)
	}

	return msg, nil
}

func (s *Service) decryptMessage(ctx context.Context, client *proton.Client, keys *session.Keys, raw proton.Message) *Message {
	msg := &Message{
		MessageMeta:  messageMeta(raw.MessageMetadata),
		Headers:      raw.ParsedHeaders.Values,
		MIMEType:     string(raw.MIMEType),
		Verification: Unsigned,
		Attachments:  []Attachment{},
	}

	if msg.Headers == nil {
		msg.Headers = map[string][]string{}
	}

	for _, a := range raw.Attachments {
		msg.Attachments = append(msg.Attachments, attachmentMeta(a))
	}

	plain, verification, err := s.decryptBody(ctx, client, keys, raw)
	if err != nil {
		msg.Error = err.Error()
		return msg
	}

	msg.Verification = verification

	body, err := parseBody(string(raw.MIMEType), plain)
	if err != nil {
		msg.Error = "parse body: " + err.Error()
		msg.Text = string(plain)

		return msg
	}

	msg.Text, msg.HTML, msg.TextFromHTML = body.text, body.html, body.textFromHTML
	msg.Attachments = append(msg.Attachments, body.attachments...)

	if body.signedMIME && msg.Verification == Unsigned {
		// A PGP/MIME multipart/signed part is not checked here.
		msg.Verification = Unverified
	}

	return msg
}

func attachmentMeta(a proton.Attachment) Attachment {
	out := Attachment{
		ID:          a.ID,
		Name:        a.Name,
		Size:        a.Size,
		MIMEType:    string(a.MIMEType),
		Disposition: string(a.Disposition),
	}

	for k, v := range a.Headers.Values {
		if strings.EqualFold(k, "content-id") && len(v) > 0 {
			out.ContentID = strings.Trim(v[0], "<>")
		}
	}

	return out
}

// decryptBody decrypts the body with the receiving address's key. It checks
// the signature against the sender's keys, which are only looked up when the
// body turns out to be signed by someone outside the account.
func (s *Service) decryptBody(ctx context.Context, client *proton.Client, keys *session.Keys, raw proton.Message) ([]byte, Verification, error) {
	addrKR := keys.AddrKRs[raw.AddressID]
	if addrKR == nil {
		return nil, "", fmt.Errorf("no unlocked key for address %s", raw.AddressID)
	}

	enc, err := crypto.NewPGPMessageFromArmored(raw.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read body: %w", err)
	}

	sender := ""
	if raw.Sender != nil {
		sender = raw.Sender.Address
	}

	verifier := ownKeyRing(keys, sender)

	plain, v, err := decryptVerify(enc, addrKR, verifier)
	if err != nil || v != Unverified || verifier != nil {
		return plain, v, err
	}

	verifier, err = s.senderKeyRing(ctx, client, sender)
	if err != nil || verifier == nil {
		return plain, v, nil //nolint:nilerr // without the sender's keys the body still reads, unverified
	}

	return decryptVerify(enc, addrKR, verifier)
}

// decryptVerify decrypts enc and reports its embedded signature's status.
// Verification is checked with expiry ignored: an old message signed by a
// key that has since expired is still authentic.
func decryptVerify(enc *crypto.PGPMessage, kr, verifier *crypto.KeyRing) ([]byte, Verification, error) {
	if verifier == nil {
		verifier = emptyKeyRing()
	}

	plain, err := kr.Decrypt(enc, verifier, 0)
	if plain == nil {
		return nil, "", fmt.Errorf("decrypt body: %w", err)
	}

	return plain.GetBinary(), verificationOf(err), nil
}

func verificationOf(err error) Verification {
	if err == nil {
		return Verified
	}

	var sigErr crypto.SignatureVerificationError
	if !errors.As(err, &sigErr) {
		return Failed
	}

	switch sigErr.Status {
	case constants.SIGNATURE_NOT_SIGNED:
		return Unsigned
	case constants.SIGNATURE_NO_VERIFIER:
		return Unverified
	default:
		return Failed
	}
}

func emptyKeyRing() *crypto.KeyRing {
	kr, _ := crypto.NewKeyRing(nil)
	return kr
}

// ownKeyRing is the keyring of one of the account's own addresses, for mail
// it sent.
func ownKeyRing(keys *session.Keys, email string) *crypto.KeyRing {
	if email == "" {
		return nil
	}

	if addr, ok := keys.AddressByEmail(email); ok {
		return keys.AddrKRs[addr.ID]
	}

	return nil
}

// senderKeyRing returns the public keys Proton publishes for an address, or
// nil when it has none (an outside sender). Answers are cached per unseal.
func (s *Service) senderKeyRing(ctx context.Context, client *proton.Client, email string) (*crypto.KeyRing, error) {
	if email == "" {
		return nil, nil
	}

	key := strings.ToLower(strings.TrimSpace(email))

	s.mu.Lock()
	kr, ok := s.senKRs[key]
	s.mu.Unlock()

	if ok {
		return kr, nil
	}

	pub, _, err := client.GetPublicKeys(ctx, email)
	if err != nil {
		var apiErr *proton.APIError
		if !errors.As(err, &apiErr) {
			return nil, err
		}

		pub = nil
	}

	if len(pub) > 0 {
		if kr, err = pub.GetKeyRing(); err != nil {
			kr = nil
		}
	}

	s.mu.Lock()
	s.senKRs[key] = kr
	s.mu.Unlock()

	return kr, nil
}

// verifyDetached checks an armored detached signature over data.
func verifyDetached(data []byte, armored string, verifier *crypto.KeyRing) Verification {
	if armored == "" {
		return Unsigned
	}

	if verifier == nil {
		return Unverified
	}

	sig, err := crypto.NewPGPSignatureFromArmored(armored)
	if err != nil {
		return Failed
	}

	if verifier.VerifyDetached(crypto.NewPlainMessage(data), sig, 0) == nil {
		return Verified
	}

	// gopenpgp reports a signer it does not know as a failed check; tell the
	// two apart by the signature's issuer.
	if !hasSigner(verifier, sig) {
		return Unverified
	}

	return Failed
}

func hasSigner(kr *crypto.KeyRing, sig *crypto.PGPSignature) bool {
	ids, ok := sig.GetSignatureKeyIDs()
	if !ok {
		return false
	}

	var list openpgp.EntityList
	for _, k := range kr.GetKeys() {
		list = append(list, k.GetEntity())
	}

	for _, id := range ids {
		if len(list.KeysById(id)) > 0 {
			return true
		}
	}

	return false
}
