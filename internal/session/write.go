package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// ErrWritesDisabled is returned by every write unless the service was started
// with --allow-writes.
var ErrWritesDisabled = errors.New("writes are disabled: start the service with --allow-writes")

// errRouteNotAllowed is a programming error: a write to a route outside
// writeRoutes.
var errRouteNotAllowed = errors.New("write route not allowed")

// writeRoutes are the only writes the session makes: saving a draft,
// creating calendar events, managing user labels, and applying or removing
// a label on messages (which is also how a message moves to Archive).
// Sending mail is POST /mail/v4/messages/{id}, which none of these match,
// and the session has no send method. A draft or label ID must look like a
// Proton ID, so PUT .../messages/read and the other mailbox actions cannot
// match either. PUT .../messages/label carries its label in the body, so
// LabelMessages and UnlabelMessages check it themselves: Trash and Spam are
// labels too.
var writeRoutes = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/mail/v4/messages$`)},
	{http.MethodPut, regexp.MustCompile(`^/mail/v4/messages/` + protonID + `$`)},
	{http.MethodPut, regexp.MustCompile(`^/calendar/v1/` + protonID + `/events/sync$`)},
	{http.MethodPost, regexp.MustCompile(`^/core/v4/labels$`)},
	{http.MethodPut, regexp.MustCompile(`^/core/v4/labels/` + protonID + `$`)},
	{http.MethodDelete, regexp.MustCompile(`^/core/v4/labels/` + protonID + `$`)},
	{http.MethodPut, regexp.MustCompile(`^/mail/v4/messages/(label|unlabel)$`)},
}

// protonID matches a Proton object ID. System labels ("0" Inbox, "3" Trash,
// "4" Spam and the rest) are short numbers and do not match.
const protonID = `[A-Za-z0-9_-]{16,}={0,2}`

var protonIDPattern = regexp.MustCompile(`^` + protonID + `$`)

// ErrSystemLabel is returned for a label write naming a system label, other
// than moving to Archive.
var ErrSystemLabel = errors.New("system labels cannot be changed, applied or removed; only moving to Archive is allowed")

// ErrInvalidID is returned for a message or label ID that is not shaped like
// a Proton ID.
var ErrInvalidID = errors.New("not a Proton ID")

// WriteAllowed reports whether method and path are a route the session writes.
func WriteAllowed(method, path string) bool {
	for _, r := range writeRoutes {
		if r.method == method && r.path.MatchString(path) {
			return true
		}
	}

	return false
}

// WritesEnabled reports whether the service was started with --allow-writes.
func (m *Manager) WritesEnabled() bool { return m.cfg.AllowWrites }

// writeClient returns the client for one write: only when writes are
// enabled, the route is one of writeRoutes, and the session is unsealed.
func (m *Manager) writeClient(method, path string) (*proton.Client, error) {
	if !m.cfg.AllowWrites {
		return nil, ErrWritesDisabled
	}

	if !WriteAllowed(method, path) {
		return nil, fmt.Errorf("%w: %s %s", errRouteNotAllowed, method, path)
	}

	client, _, err := m.Unsealed()

	return client, err
}

// CreateDraft saves a new draft (POST /mail/v4/messages), its body
// encrypted to and signed by addrKR.
func (m *Manager) CreateDraft(ctx context.Context, addrKR *crypto.KeyRing, req proton.CreateDraftReq) (proton.Message, error) {
	client, err := m.writeClient(http.MethodPost, "/mail/v4/messages")
	if err != nil {
		return proton.Message{}, err
	}

	return client.CreateDraft(ctx, addrKR, req)
}

// UpdateDraft replaces a draft (PUT /mail/v4/messages/{id}). The route
// check refuses an ID that is not a Proton ID, such as "read".
func (m *Manager) UpdateDraft(ctx context.Context, draftID string, addrKR *crypto.KeyRing, req proton.UpdateDraftReq) (proton.Message, error) {
	id := url.PathEscape(draftID)

	client, err := m.writeClient(http.MethodPut, "/mail/v4/messages/"+id)
	if err != nil {
		return proton.Message{}, err
	}

	return client.UpdateDraft(ctx, id, addrKR, req)
}

// CreateCalendarEvent creates an event (PUT
// /calendar/v1/{id}/events/sync).
func (m *Manager) CreateCalendarEvent(ctx context.Context, calendarID, memberID string, req proton.CreateCalendarEventReq) (proton.CalendarEvent, error) {
	client, err := m.writeClient(http.MethodPut, "/calendar/v1/"+url.PathEscape(calendarID)+"/events/sync")
	if err != nil {
		return proton.CalendarEvent{}, err
	}

	return client.CreateCalendarEvent(ctx, calendarID, memberID, req)
}

// CreateLabel creates a user label (POST /core/v4/labels). Folders are not
// created here.
func (m *Manager) CreateLabel(ctx context.Context, req proton.CreateLabelReq) (proton.Label, error) {
	if req.Type != proton.LabelTypeLabel || req.ParentID != "" {
		return proton.Label{}, fmt.Errorf("%w: only top-level labels are created", errRouteNotAllowed)
	}

	client, err := m.writeClient(http.MethodPost, "/core/v4/labels")
	if err != nil {
		return proton.Label{}, err
	}

	return client.CreateLabel(ctx, req)
}

// UpdateLabel renames or recolours a label (PUT /core/v4/labels/{id}).
func (m *Manager) UpdateLabel(ctx context.Context, labelID string, req proton.UpdateLabelReq) (proton.Label, error) {
	client, err := m.labelClient(http.MethodPut, labelID)
	if err != nil {
		return proton.Label{}, err
	}

	return client.UpdateLabel(ctx, labelID, req)
}

// DeleteLabel deletes a label (DELETE /core/v4/labels/{id}). Proton takes
// it off every message; no message is deleted.
func (m *Manager) DeleteLabel(ctx context.Context, labelID string) error {
	client, err := m.labelClient(http.MethodDelete, labelID)
	if err != nil {
		return err
	}

	return client.DeleteLabel(ctx, labelID)
}

func (m *Manager) labelClient(method, labelID string) (*proton.Client, error) {
	if !protonIDPattern.MatchString(labelID) {
		return nil, fmt.Errorf("%w: label %q", ErrSystemLabel, labelID)
	}

	return m.writeClient(method, "/core/v4/labels/"+labelID)
}

// LabelMessages applies a label to messages (PUT /mail/v4/messages/label).
// The label must be a user label or folder, or Archive (proton.ArchiveLabel),
// which moves the messages there; no other system label is accepted, so
// nothing here moves mail to Trash or Spam.
func (m *Manager) LabelMessages(ctx context.Context, messageIDs []string, labelID string) error {
	if labelID != proton.ArchiveLabel && !protonIDPattern.MatchString(labelID) {
		return fmt.Errorf("%w: label %q", ErrSystemLabel, labelID)
	}

	client, err := m.messagesClient("/mail/v4/messages/label", messageIDs)
	if err != nil {
		return err
	}

	return client.LabelMessages(ctx, messageIDs, labelID)
}

// UnlabelMessages removes a user label from messages
// (PUT /mail/v4/messages/unlabel). System labels are refused: taking a
// message out of a folder is a move, which this is not.
func (m *Manager) UnlabelMessages(ctx context.Context, messageIDs []string, labelID string) error {
	if !protonIDPattern.MatchString(labelID) {
		return fmt.Errorf("%w: label %q", ErrSystemLabel, labelID)
	}

	client, err := m.messagesClient("/mail/v4/messages/unlabel", messageIDs)
	if err != nil {
		return err
	}

	return client.UnlabelMessages(ctx, messageIDs, labelID)
}

func (m *Manager) messagesClient(path string, messageIDs []string) (*proton.Client, error) {
	if len(messageIDs) == 0 {
		return nil, fmt.Errorf("%w: no messages", ErrInvalidID)
	}

	for _, id := range messageIDs {
		if !protonIDPattern.MatchString(id) {
			return nil, fmt.Errorf("%w: message %q", ErrInvalidID, id)
		}
	}

	return m.writeClient(http.MethodPut, path)
}

// AddressKeyRing returns the primary key of one of the user's addresses,
// for signing what is written from it. The keyring shares the key with
// AddrKRs and is cleared with it.
func (k *Keys) AddressKeyRing(addressID string) (*crypto.KeyRing, error) {
	kr := k.AddrKRs[addressID]
	if kr == nil {
		return nil, fmt.Errorf("address %s is not unlocked", addressID)
	}

	for _, a := range k.Addresses {
		if a.ID != addressID {
			continue
		}

		locked, err := crypto.NewKey(a.Keys.Primary().PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("read primary address key: %w", err)
		}

		want := locked.GetFingerprint()

		for _, key := range kr.GetKeys() {
			if key.GetFingerprint() == want {
				return crypto.NewKeyRing(key)
			}
		}

		return nil, fmt.Errorf("the primary key of address %s is not unlocked", addressID)
	}

	return nil, fmt.Errorf("address %s is not one of the account's addresses", addressID)
}
