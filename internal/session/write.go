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

// writeRoutes are the only writes the session makes: saving a draft and
// creating calendar events. Sending mail is POST /mail/v4/messages/{id},
// which none of these match, and the session has no send method. A
// draft ID must look like a Proton ID, so PUT .../messages/read and the
// other mailbox actions cannot match either.
var writeRoutes = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/mail/v4/messages$`)},
	{http.MethodPut, regexp.MustCompile(`^/mail/v4/messages/[A-Za-z0-9_-]{16,}={0,2}$`)},
	{http.MethodPut, regexp.MustCompile(`^/calendar/v1/[A-Za-z0-9_-]{16,}={0,2}/events/sync$`)},
}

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
