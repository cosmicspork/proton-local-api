package calendar

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// Verification is the outcome of checking a part's or an event's signatures.
type Verification string

const (
	// Verified: every signed part verified against a key we hold.
	Verified Verification = "verified"
	// Unverified: some signer's key is not one of the account's addresses
	// (an outside organizer, for one), so it could not be checked.
	Unverified Verification = "unverified"
	// Failed: a signature did not match. The data is still returned.
	Failed Verification = "failed"
	// Unsigned: the part carried no signature.
	Unsigned Verification = "unsigned"
)

// VerifierFunc returns the keyring that should have signed a part by author,
// or nil when the author is not one of the account's addresses.
type VerifierFunc func(author string) *crypto.KeyRing

type decryptedPart struct {
	data         string
	verification Verification
}

// addressSeal is an event's shared session key sealed to one of the
// account's address keys instead of the calendar key. Proton stores an
// invitation it added to the invitee's calendar this way: the organizer knew
// the invitee's address key, not their calendar key.
type addressSeal struct {
	AddressKeyPacket string
	AddressID        string
}

// sealOf returns an event's address seal, if it has one.
func sealOf(ev proton.CalendarEvent) addressSeal {
	if ev.AddressKeyPacket == "" || ev.AddressID == "" {
		return addressSeal{}
	}

	return addressSeal{AddressKeyPacket: ev.AddressKeyPacket, AddressID: ev.AddressID}
}

// decryptParts decrypts and checks every part of a raw event that this
// service reads. Shared and attendee parts use the shared session key,
// calendar parts the calendar session key; both key packets are encrypted to
// the calendar key, or for an address-sealed event to that address's key.
func decryptParts(ev proton.CalendarEvent, seal addressSeal, calKR *crypto.KeyRing, addrKRs map[string]*crypto.KeyRing, verifier VerifierFunc) ([]decryptedPart, error) {
	kr, sharedPacket := calKR, ev.SharedKeyPacket

	if seal.AddressKeyPacket != "" {
		// Proton's web client opens every key packet of such an event,
		// the calendar one included, with the address's keys.
		if kr = addrKRs[seal.AddressID]; kr == nil {
			return nil, fmt.Errorf("event is sealed to address %s, which is not an unlocked address of this account", seal.AddressID)
		}

		sharedPacket = seal.AddressKeyPacket
	}

	sharedKP, err := decodeKeyPacket(sharedPacket)
	if err != nil {
		return nil, fmt.Errorf("shared key packet: %w", err)
	}

	calKP, err := decodeKeyPacket(ev.CalendarKeyPacket)
	if err != nil {
		return nil, fmt.Errorf("calendar key packet: %w", err)
	}

	type group struct {
		name  string
		parts []proton.CalendarEventPart
		kp    []byte
	}

	groups := []group{
		{"shared", ev.SharedEvents, sharedKP},
		{"calendar", ev.CalendarEvents, calKP},
		{"attendees", ev.AttendeesEvents, sharedKP},
	}

	var out []decryptedPart

	for _, g := range groups {
		for i, part := range g.parts {
			dp, err := decryptPart(part, kr, g.kp, verifier)
			if err != nil {
				return nil, fmt.Errorf("%s part %d: %w", g.name, i, err)
			}

			out = append(out, dp)
		}
	}

	if len(out) == 0 {
		return nil, errors.New("event has no readable parts")
	}

	return out, nil
}

func decryptPart(part proton.CalendarEventPart, kr *crypto.KeyRing, kp []byte, verifier VerifierFunc) (decryptedPart, error) {
	encrypted := part.Type&proton.CalendarEventTypeEncrypted != 0
	signed := part.Type&proton.CalendarEventTypeSigned != 0

	if encrypted && kp == nil && !strings.HasPrefix(strings.TrimSpace(part.Data), "-----BEGIN PGP MESSAGE") {
		return decryptedPart{}, errors.New("encrypted part has no key packet")
	}

	// Decode verifies signed parts against one keyring and fails hard when the
	// check fails. Decrypt with it, and check signatures here instead, so a
	// part signed by someone outside the account still reads.
	dec := part
	dec.Type &^= proton.CalendarEventTypeSigned

	if err := dec.Decode(kr, nil, kp); err != nil {
		return decryptedPart{}, fmt.Errorf("decrypt: %w", err)
	}

	dp := decryptedPart{data: dec.Data, verification: Unsigned}

	if signed {
		dp.verification = verifyPart(dec.Data, part.Signature, verifier(part.Author))
	}

	return dp, nil
}

func verifyPart(data, armoredSig string, kr *crypto.KeyRing) Verification {
	if kr == nil {
		return Unverified
	}

	sig, err := crypto.NewPGPSignatureFromArmored(armoredSig)
	if err != nil {
		return Failed
	}

	// verifyTime 0 skips expiry checks: an old event signed by a key that has
	// since expired is still authentic.
	if kr.VerifyDetached(crypto.NewPlainMessage([]byte(data)), sig, 0) == nil {
		return Verified
	}

	if kr.VerifyDetached(crypto.NewPlainMessageFromString(data), sig, 0) == nil {
		return Verified
	}

	// Some older clients signed the text with trailing spaces stripped.
	if stripped := stripTrailingSpaces(data); stripped != data {
		if kr.VerifyDetached(crypto.NewPlainMessageFromString(stripped), sig, 0) == nil {
			return Verified
		}
	}

	return Failed
}

func stripTrailingSpaces(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		cr := strings.HasSuffix(l, "\r")
		l = strings.TrimRight(strings.TrimSuffix(l, "\r"), " \t")

		if cr {
			l += "\r"
		}

		lines[i] = l
	}

	return strings.Join(lines, "\n")
}

func decodeKeyPacket(kp string) ([]byte, error) {
	if kp == "" {
		return nil, nil
	}

	return base64.StdEncoding.DecodeString(kp)
}

func combineVerification(parts []decryptedPart) Verification {
	result := Unsigned

	for _, p := range parts {
		switch p.verification {
		case Failed:
			return Failed
		case Unverified:
			result = Unverified
		case Verified:
			if result == Unsigned {
				result = Verified
			}
		}
	}

	return result
}
