package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/go-resty/resty/v2"
)

// ErrWritesDisabled is returned by Write unless the service was started
// with --allow-writes.
var ErrWritesDisabled = errors.New("writes are disabled: start the service with --allow-writes")

// errRouteNotAllowed is a programming error: a write to a route outside
// writeRoutes.
var errRouteNotAllowed = errors.New("write route not allowed")

// writeRoutes are the only requests Write sends: saving a draft and
// creating calendar events. Sending mail is POST /mail/v4/messages/{id},
// which none of these match, so there is no way to send through Write. A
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

// WriteAllowed reports whether method and path are a route Write sends.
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

type rawWriteKey struct{}

type rawWrite struct {
	method string
	path   string
	body   any
	out    any
}

// Write sends one of the allowed write requests (see writeRoutes) with body
// as JSON, and decodes the answer into out. Like Get, it borrows a client
// GET so the request keeps the client's auth, refresh, pacing and error
// handling; the pre-request hook turns it into the write. It refuses unless
// writes are enabled and the session is unsealed.
func (m *Manager) Write(ctx context.Context, method, path string, body, out any) error {
	if !m.cfg.AllowWrites {
		return ErrWritesDisabled
	}

	if !WriteAllowed(method, path) {
		return fmt.Errorf("%w: %s %s", errRouteNotAllowed, method, path)
	}

	client, _, err := m.Unsealed()
	if err != nil {
		return err
	}

	ctx = context.WithValue(ctx, rawWriteKey{}, &rawWrite{method: method, path: path, body: body, out: out})

	_, err = client.GetCalendar(ctx, "")

	return err
}

// redirectWrite turns the borrowed GET into the write Write asked for. The
// token refresh a 401 triggers carries the same context, so only the
// borrowed request is changed. A retry reuses the changed request.
func redirectWrite(r *resty.Request) {
	w, ok := r.Context().Value(rawWriteKey{}).(*rawWrite)
	if !ok || r.Method != http.MethodGet || r.URL != borrowedPath {
		return
	}

	r.Method = w.method
	r.URL = w.path
	r.SetBody(w.body)
	r.SetResult(w.out)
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
