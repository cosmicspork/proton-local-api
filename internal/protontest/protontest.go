// Package protontest runs go-proton-api's fake server with calendar routes
// added in front, for tests that exercise login, refresh, unseal and calendar
// reads without the network.
package protontest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/go-proton-api/server"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// AppVersion is the app version tests present to the fake server.
const AppVersion = "test-proton-local-api@0.0.0"

// Env is a running fake Proton.
type Env struct {
	Server *server.Server
	Front  *httptest.Server

	Username string
	Password []byte
	UserID   string
	AddrID   string
	Email    string

	Calendars *CalendarBackend
	Mail      *MailBackend
	Writes    *WriteLog

	hvMu     sync.Mutex
	hvToken  string
	hvSolved bool

	refuseSalts atomic.Bool

	coreReqs atomic.Int64
	allReqs  atomic.Int64
}

// New starts the fake server with one one-password user, Username "user" and
// Password "fixture-Pass-7Qe", whose address is user@<domain>.
func New(t testing.TB) *Env {
	t.Helper()

	srv := server.New(server.WithTLS(false))
	t.Cleanup(srv.Close)

	env := &Env{Server: srv, Username: "user", Password: []byte("fixture-Pass-7Qe")}

	userID, addrID, err := srv.CreateUser(env.Username, env.Password)
	if err != nil {
		t.Fatalf("create fake user: %v", err)
	}

	env.UserID, env.AddrID = userID, addrID
	env.Email = env.Username + "@" + srv.GetDomain()

	backend, err := url.Parse(srv.GetHostURL())
	if err != nil {
		t.Fatal(err)
	}

	env.Calendars = newCalendarBackend(srv.GetHostURL())
	env.Mail = newMailBackend(srv.GetHostURL())
	env.Writes = &WriteLog{}

	proxy := httputil.NewSingleHostReverseProxy(backend)
	mux := http.NewServeMux()
	mux.Handle("/calendar/v1/", env.calendarWrites(env.Calendars))
	mux.Handle("/core/v4/events/", env.coreEvents(proxy))
	mux.Handle("/core/v4/labels", env.labelDefs(proxy))
	mux.Handle("/core/v4/labels/", env.labelDefs(proxy))
	mux.Handle("/mail/v4/", env.labelWrites(env.draftWrites(env.Mail)))
	mux.Handle("/", env.humanVerification(env.keySaltScope(proxy)))

	env.Front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.allReqs.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(env.Front.Close)

	return env
}

// RequireHumanVerification makes every login fail with Proton's code 9001
// until SolveHumanVerification is called and the login carries token as a
// captcha token, as Proton does after a CAPTCHA is completed in a browser.
func (e *Env) RequireHumanVerification(token string) {
	e.hvMu.Lock()
	defer e.hvMu.Unlock()

	e.hvToken, e.hvSolved = token, false
}

// RefuseKeySalts makes /core/v4/keys/salts answer 403 with code 9101, as
// Proton does for a session that was refreshed rather than freshly logged in.
func (e *Env) RefuseKeySalts(refuse bool) { e.refuseSalts.Store(refuse) }

func (e *Env) keySaltScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.refuseSalts.Load() && r.URL.Path == "/core/v4/keys/salts" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"Code": 9101, "Error": "Access token does not have sufficient scope"})

			return
		}

		next.ServeHTTP(w, r)
	})
}

// SolveHumanVerification marks the pending challenge as completed.
func (e *Env) SolveHumanVerification() {
	e.hvMu.Lock()
	defer e.hvMu.Unlock()

	e.hvSolved = true
}

func (e *Env) humanVerification(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/auth/v4" {
			e.hvMu.Lock()
			token, solved := e.hvToken, e.hvSolved
			e.hvMu.Unlock()

			passed := solved &&
				r.Header.Get("x-pm-human-verification-token") == token &&
				r.Header.Get("x-pm-human-verification-token-type") == "captcha"

			if token != "" && !passed {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Code":  9001,
					"Error": "Human verification required",
					"Details": map[string]any{
						"HumanVerificationMethods": []string{"captcha"},
						"HumanVerificationToken":   token,
					},
				})

				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// Requests is how many requests the fake has answered.
func (e *Env) Requests() int64 { return e.allReqs.Load() }

// URL is the API origin clients should use.
func (e *Env) URL() string { return e.Front.URL }

// AddressKeyRing logs in on a separate fixture session and returns the
// user's unlocked address keyring, used to build calendar fixtures.
func (e *Env) AddressKeyRing(t testing.TB) *crypto.KeyRing {
	t.Helper()

	return e.addressKeyRing(t, e.Username, e.Password, e.AddrID)
}

func (e *Env) addressKeyRing(t testing.TB, username string, password []byte, addrID string) *crypto.KeyRing {
	t.Helper()

	ctx := context.Background()
	m := proton.New(proton.WithHostURL(e.Server.GetHostURL()), proton.WithAppVersion(AppVersion))
	t.Cleanup(m.Close)

	c, _, err := m.NewClientWithLogin(ctx, username, password)
	if err != nil {
		t.Fatalf("fixture login: %v", err)
	}
	t.Cleanup(c.Close)

	user, err := c.GetUser(ctx)
	if err != nil {
		t.Fatal(err)
	}

	addrs, err := c.GetAddresses(ctx)
	if err != nil {
		t.Fatal(err)
	}

	salts, err := c.GetSalts(ctx)
	if err != nil {
		t.Fatal(err)
	}

	pass, err := salts.SaltForKey(password, user.Keys.Primary().ID)
	if err != nil {
		t.Fatal(err)
	}

	_, addrKRs, err := proton.Unlock(user, addrs, pass, nil)
	if err != nil {
		t.Fatal(err)
	}

	kr, ok := addrKRs[addrID]
	if !ok {
		t.Fatal("fixture address keyring missing")
	}

	return kr
}

// CalendarBackend serves /calendar/v1 from in-memory fixtures. It checks each
// request's access token against the fake server so expired tokens get a 401
// and the client's refresh path runs.
type CalendarBackend struct {
	authURL string
	hc      *http.Client

	mu        sync.Mutex
	calendars map[string]*Calendar
	order     []string
	requests  []string

	model     map[string]*modelLog
	modelPage int
	core      []map[string]any // calendar changes for the next core events answer
}

func newCalendarBackend(authURL string) *CalendarBackend {
	return &CalendarBackend{authURL: authURL, hc: &http.Client{}, calendars: map[string]*Calendar{}, model: map[string]*modelLog{}}
}

// Requests returns the calendar request URIs seen so far.
func (b *CalendarBackend) Requests() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]string(nil), b.requests...)
}

// ResetRequests clears the request log.
func (b *CalendarBackend) ResetRequests() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.requests = nil
}

func (b *CalendarBackend) authorized(r *http.Request) (bool, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, b.authURL+"/core/v4/users", nil)
	if err != nil {
		return false, err
	}

	for _, h := range []string{"Authorization", "x-pm-uid", "x-pm-appversion"} {
		req.Header.Set(h, r.Header.Get(h))
	}

	res, err := b.hc.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()

	return res.StatusCode == http.StatusOK, nil
}

func (b *CalendarBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.requests = append(b.requests, r.URL.RequestURI())
	b.mu.Unlock()

	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "calendar fake is read-only")
		return
	}

	ok, err := b.authorized(r)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	} else if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid access token")
		return
	}

	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/calendar/v1"), "/"), "/")

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(parts) == 1 && parts[0] == "" {
		cals := make([]proton.Calendar, 0, len(b.order))
		for _, id := range b.order {
			cals = append(cals, b.calendars[id].Calendar)
		}

		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Calendars": cals})

		return
	}

	cal, ok := b.calendars[parts[0]]
	if !ok {
		writeErr(w, http.StatusNotFound, "no such calendar")
		return
	}

	switch {
	case len(parts) == 1:
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Calendar": cal.Calendar})
	case len(parts) == 2 && parts[1] == "keys":
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Keys": cal.Keys})
	case len(parts) == 2 && parts[1] == "members":
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Members": cal.Members})
	case len(parts) == 2 && parts[1] == "passphrase":
		writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Passphrase": cal.Passphrase})
	case len(parts) == 2 && parts[1] == "events":
		cal.serveEvents(w, r.URL.Query())
	case len(parts) == 3 && parts[1] == "modelevents":
		b.serveModelEvents(w, cal.ID, parts[2])
	case len(parts) == 3 && parts[1] == "events":
		for _, ev := range cal.events {
			if ev.ID == parts[2] {
				writeJSON(w, map[string]any{"Code": proton.SuccessCode, "Event": ev})
				return
			}
		}

		writeErr(w, http.StatusNotFound, "no such event")
	default:
		writeErr(w, http.StatusNotFound, "not implemented in fake")
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"Code": 2000 + status, "Error": msg})
}
