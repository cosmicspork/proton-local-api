// Package session owns the Proton session: login, 2FA, refresh-token
// persistence, unseal, seal and revoke. Keys live only in memory, and only
// while the session is unsealed.
package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/go-resty/resty/v2"
	"golang.org/x/time/rate"

	"github.com/cosmicspork/proton-local-api/internal/store"
)

// State is where the session is in its lifecycle.
type State string

const (
	StateLoggedOut   State = "logged_out"
	StateAwaiting2FA State = "awaiting_2fa"
	StateSealed      State = "sealed"
	StateUnsealed    State = "unsealed"
)

var (
	// ErrSealed is returned by data access while no keys are loaded.
	ErrSealed = errors.New("sealed: unseal with the mailbox password on the admin page")
	// ErrLoggedOut is returned when there is no session at all.
	ErrLoggedOut = errors.New("logged out: log in on the admin page")
	// ErrWrongState is returned when an operation does not fit the current state.
	ErrWrongState = errors.New("operation not valid in the current state")
	// ErrBadMailboxPassword is returned when unseal cannot unlock the keys.
	ErrBadMailboxPassword = errors.New("mailbox password did not unlock the keys")
	// ErrUnsupported2FA is returned for accounts whose only second factor is a security key.
	ErrUnsupported2FA = errors.New("this account's second factor is a security key only; TOTP is required")
	// ErrSaltsNeedLogin is returned by Unseal when no key salts are saved and
	// Proton serves them only to a fresh login.
	ErrSaltsNeedLogin = errors.New("key salts are only served right after a login: revoke the session and log in again (needed once; the salts are kept after that)")

	// ErrHumanVerification is returned when Proton asks for human
	// verification before login. HumanVerificationURL gives the page to
	// complete it on; ContinueLogin then finishes the login.
	ErrHumanVerification = errors.New("human verification requested by Proton: complete it at the link shown, then continue")
)

// Config controls how the service talks to Proton.
type Config struct {
	// AppVersion is sent as x-pm-appversion. Required: the operator chooses it.
	AppVersion string
	// UserAgent is sent on every request.
	UserAgent string
	// HostURL overrides the API origin (tests). Empty means Proton's default.
	HostURL string
	// Transport overrides the HTTP transport (tests).
	Transport http.RoundTripper
	// RequestsPerSecond and Burst pace outgoing requests.
	RequestsPerSecond float64
	Burst             int
	Logger            *slog.Logger
	// AllowWrites lets Write save drafts and create calendar events.
	AllowWrites bool
}

// Keys are the unlocked keyrings of an unsealed session.
type Keys struct {
	User      proton.User
	Addresses []proton.Address
	UserKR    *crypto.KeyRing
	AddrKRs   map[string]*crypto.KeyRing
}

// AddressByEmail finds one of the user's addresses.
func (k *Keys) AddressByEmail(email string) (proton.Address, bool) {
	for _, a := range k.Addresses {
		if equalFoldEmail(a.Email, email) {
			return a, true
		}
	}

	return proton.Address{}, false
}

// PrimaryKeyRing returns the user's primary key from UserKR, for wrapping
// data to. The keyring shares the key with UserKR and is cleared with it.
func (k *Keys) PrimaryKeyRing() (*crypto.KeyRing, error) {
	locked, err := crypto.NewKey(k.User.Keys.Primary().PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("read primary user key: %w", err)
	}

	want := locked.GetFingerprint()

	for _, key := range k.UserKR.GetKeys() {
		if key.GetFingerprint() == want {
			return crypto.NewKeyRing(key)
		}
	}

	return nil, errors.New("the primary user key is not unlocked")
}

func (k *Keys) clear() {
	if k == nil {
		return
	}

	if k.UserKR != nil {
		k.UserKR.ClearPrivateParams()
	}

	for _, kr := range k.AddrKRs {
		kr.ClearPrivateParams()
	}
}

// Status is a snapshot for the admin page and /v1/status.
type Status struct {
	State     State     `json:"state"`
	Username  string    `json:"username,omitempty"`
	Email     string    `json:"email,omitempty"`
	Online    bool      `json:"online"`
	LastError string    `json:"last_error,omitempty"`
	Since     time.Time `json:"since"`
	// WritesEnabled says whether drafts and calendar events can be written.
	WritesEnabled bool `json:"writes_enabled"`
}

// Manager is the session state machine. All network calls happen outside
// mu: go-proton-api calls auth and deauth handlers from inside requests, and
// those handlers take mu.
type Manager struct {
	cfg   Config
	store *store.Store
	pm    *proton.Manager
	log   *slog.Logger

	// opMu serializes operator actions (login, unseal, revoke, ...).
	opMu sync.Mutex

	mu        sync.RWMutex
	state     State
	since     time.Time
	sess      *store.Session
	client    *proton.Client
	keys      *Keys
	pending   *pendingLogin
	hv        *pendingHV
	lastErr   string
	sealHooks []func()
	respHooks []func(path string, body []byte)
	// unsealHooks and wipeHooks run under opMu, outside mu.
	unsealHooks []func()
	wipeHooks   []func()
}

type pendingLogin struct {
	client   *proton.Client
	auth     proton.Auth
	username string
	// password is kept only between login and the TOTP code, and only for
	// one-password accounts, so the TOTP step can unseal without asking again.
	password []byte
	// hv is the verified human verification token the login used, if any.
	hv *proton.APIHVDetails
}

// pendingHV is a human verification Proton asked for at login. After the
// user completes it in a browser, ContinueLogin retries with the token. The
// password is held in memory only for that retry, and at most hvTTL.
type pendingHV struct {
	username string
	password []byte
	details  *proton.APIHVDetails
	expires  time.Time
}

const hvTTL = 10 * time.Minute

func (p *pendingHV) clear() {
	if p != nil {
		zero(p.password)
	}
}

// New builds a Manager. It does not touch the network.
func New(cfg Config, st *store.Store) (*Manager, error) {
	if cfg.AppVersion == "" {
		return nil, errors.New("app version is required (x-pm-appversion); set --app-version")
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	if cfg.RequestsPerSecond <= 0 {
		cfg.RequestsPerSecond = 2
	}

	if cfg.Burst <= 0 {
		cfg.Burst = 10
	}

	opts := []proton.Option{
		proton.WithAppVersion(cfg.AppVersion),
		proton.WithLogger(restyLogger{cfg.Logger}),
	}
	if cfg.HostURL != "" {
		opts = append(opts, proton.WithHostURL(cfg.HostURL))
	}

	if cfg.Transport != nil {
		opts = append(opts, proton.WithTransport(cfg.Transport))
	}

	pm := proton.New(opts...)

	limiter := rate.NewLimiter(rate.Limit(cfg.RequestsPerSecond), cfg.Burst)
	userAgent := cfg.UserAgent

	pm.AddPreRequestHook(func(_ *resty.Client, r *resty.Request) error {
		if userAgent != "" {
			r.SetHeader("User-Agent", userAgent)
		}

		// The context also reaches requests the client makes on the way,
		// such as the token refresh after a 401, so only the borrowed GET
		// (or a retry of it) is redirected.
		if raw, ok := r.Context().Value(rawGetKey{}).(*rawGet); ok && r.Method == http.MethodGet && (r.URL == borrowedPath || r.URL == raw.path) {
			r.URL = raw.path
			r.SetQueryParamsFromValues(raw.query)
			r.SetResult(raw.out)
		}

		redirectWrite(r)

		if err := limiter.Wait(r.Context()); err != nil {
			// A hook error leaves resty with no response, which
			// go-proton-api's retry condition dereferences. Wait out the
			// context instead, so the request fails as cancelled.
			<-r.Context().Done()
		}

		return nil
	})

	return &Manager{
		cfg:   cfg,
		store: st,
		pm:    pm,
		log:   cfg.Logger,
		state: StateLoggedOut,
		since: time.Now(),
	}, nil
}

// OnResponse registers fn to see the path and raw body of every successful
// response from Proton, for fields go-proton-api does not decode. fn runs
// inside the request: it must be quick, must not call the Manager, and must
// copy anything it keeps.
func (m *Manager) OnResponse(fn func(path string, body []byte)) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.respHooks = append(m.respHooks, fn)
}

// OnSeal registers fn to run whenever keys are dropped (seal, revoke, deauth).
// It can run inside a request (deauth), so it must not wait on one.
func (m *Manager) OnSeal(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sealHooks = append(m.sealHooks, fn)
}

// OnUnseal registers fn to run after the keys are unlocked, and again after
// a cache wipe while unsealed. It runs with operator actions held off, so
// it must be quick and must not call the Manager's operator actions.
func (m *Manager) OnUnseal(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.unsealHooks = append(m.unsealHooks, fn)
}

// OnWipe registers fn to run before the cache directory is deleted, so
// whatever has files open there can close them.
func (m *Manager) OnWipe(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.wipeHooks = append(m.wipeHooks, fn)
}

func (m *Manager) runHooks(which *[]func()) {
	m.mu.RLock()
	hooks := append([]func(){}, *which...)
	m.mu.RUnlock()

	for _, h := range hooks {
		h()
	}
}

type rawGetKey struct{}

// borrowedPath is the URL of the client GET that Get redirects.
const borrowedPath = "/calendar/v1/"

type rawGet struct {
	path  string
	query url.Values
	out   any
}

// Get sends a GET for a route go-proton-api has no call for (calendar
// model events, mail conversations and filtered message lists) and decodes
// the JSON answer into out. It borrows a client GET so the request gets the
// client's auth, refresh, retry, pacing and error handling, and passes
// through the OnResponse hooks; the pre-request hook points it at path. It
// only ever reads, and only while unsealed.
func (m *Manager) Get(ctx context.Context, path string, query url.Values, out any) error {
	client, _, err := m.Unsealed()
	if err != nil {
		return err
	}

	ctx = context.WithValue(ctx, rawGetKey{}, &rawGet{path: path, query: query, out: out})

	_, err = client.GetCalendar(ctx, "")

	return err
}

// Start loads a saved session and refreshes it. With no saved session the
// state is logged_out. A network failure leaves the session sealed and offline;
// the refresh is retried on unseal.
func (m *Manager) Start(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	sess, err := m.store.LoadSession()
	if err != nil {
		return err
	}

	if sess == nil {
		m.setState(StateLoggedOut)
		return nil
	}

	m.mu.Lock()
	m.sess = sess
	m.mu.Unlock()

	m.setState(StateSealed)

	if _, err := m.ensureClient(ctx); err != nil && !errors.Is(err, ErrLoggedOut) {
		m.log.Warn("could not refresh saved session; staying sealed", "err", err)
	}

	return nil
}

// ensureClient returns a live client, refreshing the saved session if there
// is none yet. Call with opMu held.
func (m *Manager) ensureClient(ctx context.Context) (*proton.Client, error) {
	m.mu.RLock()
	client, sess := m.client, m.sess
	m.mu.RUnlock()

	if client != nil {
		return client, nil
	}

	if sess == nil {
		return nil, ErrLoggedOut
	}

	client, auth, err := m.pm.NewClientWithRefresh(ctx, sess.UID, sess.RefreshToken)
	if err != nil {
		if isInvalidSession(err) {
			m.log.Warn("saved session was rejected by Proton; logging out", "err", err)
			m.dropSession("Proton rejected the saved session; log in again")

			return nil, ErrLoggedOut
		}

		m.setLastErr(fmt.Sprintf("refresh failed: %v", err))

		return nil, fmt.Errorf("refresh session: %w", err)
	}

	updated := *sess
	updated.UID = auth.UID
	updated.RefreshToken = auth.RefreshToken

	if err := m.store.SaveSession(updated); err != nil {
		return nil, fmt.Errorf("persist refreshed session: %w", err)
	}

	m.attach(client)

	m.mu.Lock()
	m.sess = &updated
	m.client = client
	m.lastErr = ""
	m.mu.Unlock()

	return client, nil
}

// attach installs the handlers that keep session.json in step with Proton.
func (m *Manager) attach(client *proton.Client) {
	client.AddAuthHandler(func(auth proton.Auth) {
		m.mu.Lock()
		defer m.mu.Unlock()

		if m.client != client || m.sess == nil {
			return
		}

		updated := *m.sess
		updated.UID = auth.UID
		updated.RefreshToken = auth.RefreshToken

		if err := m.store.SaveSession(updated); err != nil {
			m.log.Error("could not persist rotated refresh token", "err", err)
			m.lastErr = "could not save rotated refresh token: " + err.Error()

			return
		}

		m.sess = &updated
	})

	client.AddPostRequestHook(func(_ *resty.Client, r *resty.Response) error {
		if !r.IsSuccess() || r.Request == nil || r.Request.RawRequest == nil {
			return nil
		}

		m.mu.RLock()
		hooks := m.respHooks
		m.mu.RUnlock()

		for _, h := range hooks {
			h(r.Request.RawRequest.URL.Path, r.Body())
		}

		return nil
	})

	client.AddDeauthHandler(func() {
		m.mu.RLock()
		current := m.client == client
		m.mu.RUnlock()

		if !current {
			return
		}

		m.log.Warn("Proton ended the session")
		m.dropSession("Proton ended the session; log in again")
	})
}

// dropSession forgets the session locally: keys, client and session.json.
func (m *Manager) dropSession(reason string) {
	m.mu.Lock()
	client := m.client
	keys := m.keys
	hooks := append([]func(){}, m.sealHooks...)
	m.client = nil
	m.keys = nil
	m.sess = nil
	m.pending = nil
	m.state = StateLoggedOut
	m.since = time.Now()
	m.lastErr = reason
	m.mu.Unlock()

	keys.clear()

	for _, h := range hooks {
		h()
	}

	if err := m.store.DeleteSession(); err != nil {
		m.log.Error("could not delete session file", "err", err)
	}

	if client != nil {
		// Close takes the client's hook lock, which a deauth handler's caller
		// still holds, so close it later.
		go client.Close()
	}
}

// Login authenticates with SRP. With TOTP enabled and no code given, the
// session waits in awaiting_2fa for SubmitTOTP. One-password accounts are
// unsealed straight away with the same password. If Proton asks for human
// verification, Login returns ErrHumanVerification and ContinueLogin
// finishes once the user has completed it.
func (m *Manager) Login(ctx context.Context, username string, password []byte, totp string) (State, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if st := m.State(); st != StateLoggedOut && st != StateAwaiting2FA {
		return st, fmt.Errorf("%w: already logged in; revoke the session first", ErrWrongState)
	}

	m.takeHV().clear()

	return m.login(ctx, username, password, totp, nil)
}

// ContinueLogin retries the login that Proton held for human verification,
// with the token the user has now verified. A TOTP code is asked for
// afterwards, since one given with the first attempt has likely expired.
func (m *Manager) ContinueLogin(ctx context.Context) (State, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	hv := m.takeHV()
	defer hv.clear()

	if hv == nil || time.Now().After(hv.expires) {
		return m.State(), fmt.Errorf("%w: no verified login is waiting; log in again", ErrWrongState)
	}

	if st := m.State(); st != StateLoggedOut {
		return st, fmt.Errorf("%w: already logged in", ErrWrongState)
	}

	return m.login(ctx, hv.username, hv.password, "", hv.details)
}

// CancelLogin forgets a login held for human verification.
func (m *Manager) CancelLogin() {
	m.takeHV().clear()
}

func (m *Manager) takeHV() *pendingHV {
	m.mu.Lock()
	defer m.mu.Unlock()

	hv := m.hv
	m.hv = nil

	return hv
}

func (m *Manager) login(ctx context.Context, username string, password []byte, totp string, hv *proton.APIHVDetails) (State, error) {
	m.clearPending()

	client, auth, err := m.pm.NewClientWithLoginWithHVToken(ctx, username, password, hv)
	if err != nil {
		return StateLoggedOut, m.loginError(username, password, err)
	}

	pending := &pendingLogin{client: client, auth: auth, username: username, hv: hv}

	switch auth.TwoFA.Enabled {
	case 0:
		return m.finishLogin(ctx, pending, password)

	case proton.HasFIDO2:
		_ = client.AuthDelete(ctx)
		client.Close()

		return StateLoggedOut, ErrUnsupported2FA
	}

	if totp != "" {
		if err := client.Auth2FA(ctx, proton.Auth2FAReq{TwoFactorCode: totp}); err != nil {
			_ = client.AuthDelete(ctx)
			client.Close()

			return StateLoggedOut, fmt.Errorf("2FA code rejected: %w", err)
		}

		return m.finishLogin(ctx, pending, password)
	}

	if auth.PasswordMode == proton.OnePasswordMode {
		pending.password = append([]byte(nil), password...)
	}

	m.mu.Lock()
	m.pending = pending
	m.mu.Unlock()

	m.setState(StateAwaiting2FA)

	return StateAwaiting2FA, nil
}

// SubmitTOTP completes a login that is waiting for its second factor.
func (m *Manager) SubmitTOTP(ctx context.Context, code string) (State, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.RLock()
	pending := m.pending
	m.mu.RUnlock()

	if pending == nil {
		return m.State(), fmt.Errorf("%w: no login is waiting for a 2FA code", ErrWrongState)
	}

	if err := pending.client.Auth2FA(ctx, proton.Auth2FAReq{TwoFactorCode: code}); err != nil {
		return StateAwaiting2FA, fmt.Errorf("2FA code rejected: %w", err)
	}

	m.mu.Lock()
	m.pending = nil
	m.mu.Unlock()

	password := pending.password
	defer zero(password)

	return m.finishLogin(ctx, pending, password)
}

func (m *Manager) finishLogin(ctx context.Context, p *pendingLogin, password []byte) (State, error) {
	sess := store.Session{
		UserID:       p.auth.UserID,
		UID:          p.auth.UID,
		RefreshToken: p.auth.RefreshToken,
		Username:     p.username,
		PasswordMode: int(p.auth.PasswordMode),
	}

	if err := m.store.SaveSession(sess); err != nil {
		_ = p.client.AuthDelete(ctx)
		p.client.Close()

		return StateLoggedOut, fmt.Errorf("persist session: %w", err)
	}

	m.attach(p.client)

	m.mu.Lock()
	m.sess = &sess
	m.client = p.client
	m.mu.Unlock()

	m.setState(StateSealed)

	if p.auth.PasswordMode == proton.OnePasswordMode && len(password) > 0 {
		if err := m.unseal(ctx, p.client, password, p.hv); err != nil {
			return StateSealed, fmt.Errorf("logged in, but unseal failed: %w", err)
		}

		return StateUnsealed, nil
	}

	return StateSealed, nil
}

// Unseal unlocks the user and address keys with the mailbox password (the
// login password on one-password accounts).
func (m *Manager) Unseal(ctx context.Context, mailboxPassword []byte) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	switch m.State() {
	case StateUnsealed:
		return nil
	case StateSealed:
	default:
		return ErrLoggedOut
	}

	client, err := m.ensureClient(ctx)
	if err != nil {
		return err
	}

	return m.unseal(ctx, client, mailboxPassword, nil)
}

// unseal unlocks the keys. hv is the token from a login that needed human
// verification; Proton can ask again on the first user fetch.
func (m *Manager) unseal(ctx context.Context, client *proton.Client, password []byte, hv *proton.APIHVDetails) error {
	user, err := client.GetUserWithHV(ctx, hv)
	if err != nil {
		return fmt.Errorf("get user: %w", err)
	}

	addrs, err := client.GetAddresses(ctx)
	if err != nil {
		return fmt.Errorf("get addresses: %w", err)
	}

	primaryID := user.Keys.Primary().ID

	salts, stored := m.storedSalts(primaryID)
	if !stored {
		if salts, err = m.fetchSalts(ctx, client); err != nil {
			return err
		}
	}

	userKR, addrKRs, err := unlockWith(user, addrs, salts, password)
	if err != nil && stored {
		// A stored salt goes stale when keys change. Proton may still serve
		// fresh ones if the login is recent; otherwise the password is wrong
		// or a new login is needed.
		if fresh, ferr := client.GetSalts(ctx); ferr == nil && !slices.Equal(fresh, salts) {
			salts, stored = fresh, false
			userKR, addrKRs, err = unlockWith(user, addrs, salts, password)
		}
	}

	if err != nil {
		m.log.Info("unseal failed", "err", err)
		return ErrBadMailboxPassword
	}

	if !stored {
		m.saveSalts(client, salts)
	}

	keys := &Keys{User: user, Addresses: addrs, UserKR: userKR, AddrKRs: addrKRs}

	m.mu.Lock()
	if m.client != client {
		m.mu.Unlock()
		keys.clear()

		return fmt.Errorf("%w: session changed during unseal", ErrWrongState)
	}

	m.keys = keys
	m.state = StateUnsealed
	m.since = time.Now()
	m.lastErr = ""
	m.mu.Unlock()

	m.runHooks(&m.unsealHooks)

	return nil
}

// codeInsufficientScope is Proton's answer when the session lacks a scope,
// such as the one key salts need, which only a fresh login carries.
const codeInsufficientScope = 9101

func unlockWith(user proton.User, addrs []proton.Address, salts proton.Salts, password []byte) (*crypto.KeyRing, map[string]*crypto.KeyRing, error) {
	saltedKeyPass, err := salts.SaltForKey(password, user.Keys.Primary().ID)
	if err != nil {
		return nil, nil, fmt.Errorf("derive key passphrase: %w", err)
	}
	defer zero(saltedKeyPass)

	return proton.Unlock(user, addrs, saltedKeyPass, nil)
}

// storedSalts returns the salts saved in session.json, if they cover the
// primary key.
func (m *Manager) storedSalts(primaryID string) (proton.Salts, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.sess == nil {
		return nil, false
	}

	salts := make(proton.Salts, 0, len(m.sess.KeySalts))
	found := false

	for _, s := range m.sess.KeySalts {
		salts = append(salts, proton.Salt{ID: s.KeyID, KeySalt: s.Salt})
		found = found || s.KeyID == primaryID
	}

	return salts, found
}

func (m *Manager) fetchSalts(ctx context.Context, client *proton.Client) (proton.Salts, error) {
	salts, err := client.GetSalts(ctx)

	var apiErr *proton.APIError
	if errors.As(err, &apiErr) && apiErr.Code == codeInsufficientScope {
		return nil, ErrSaltsNeedLogin
	}

	if err != nil {
		return nil, fmt.Errorf("get key salts: %w", err)
	}

	return salts, nil
}

// saveSalts keeps the salts that unlocked the keys in session.json.
func (m *Manager) saveSalts(client *proton.Client, salts proton.Salts) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.client != client || m.sess == nil {
		return
	}

	updated := *m.sess
	updated.KeySalts = make([]store.KeySalt, 0, len(salts))

	for _, s := range salts {
		updated.KeySalts = append(updated.KeySalts, store.KeySalt{KeyID: s.ID, Salt: s.KeySalt})
	}

	if err := m.store.SaveSession(updated); err != nil {
		m.log.Error("could not save key salts", "err", err)
		return
	}

	m.sess = &updated
}

// Seal drops the keys and anything decrypted with them. The session stays.
func (m *Manager) Seal() {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.state != StateUnsealed {
		m.mu.Unlock()
		return
	}

	keys := m.keys
	hooks := append([]func(){}, m.sealHooks...)
	m.keys = nil
	m.state = StateSealed
	m.since = time.Now()
	m.mu.Unlock()

	keys.clear()

	for _, h := range hooks {
		h()
	}
}

// Revoke ends the session at Proton and forgets it locally, including the
// cache. The local cleanup happens even if Proton cannot be reached; that
// error is returned so the operator knows the server side may still be live.
func (m *Manager) Revoke(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.RLock()
	client := m.client
	m.mu.RUnlock()

	m.takeHV().clear()
	m.clearPending()

	var remoteErr error
	if client != nil {
		remoteErr = client.AuthDelete(ctx)
	} else if m.sessionSaved() {
		remoteErr = errors.New("session was not refreshed in this run, so it could not be revoked at Proton; it expires on its own or can be ended in Proton's security settings")
	}

	m.dropSession("")

	if err := m.store.WipeCache(); err != nil {
		return fmt.Errorf("wipe cache: %w", err)
	}

	if remoteErr != nil {
		m.setLastErr("revoked locally; Proton: " + remoteErr.Error())
		return fmt.Errorf("revoked locally, but not at Proton: %w", remoteErr)
	}

	return nil
}

// WipeCache deletes the local index. The session and keys are kept; while
// unsealed, a fresh index starts straight away.
func (m *Manager) WipeCache() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.runHooks(&m.wipeHooks)

	if err := m.store.WipeCache(); err != nil {
		return err
	}

	if m.State() == StateUnsealed {
		m.runHooks(&m.unsealHooks)
	}

	return nil
}

// Unsealed returns the live client and keys, or ErrSealed or ErrLoggedOut.
// Callers use them for one request and do not keep them.
func (m *Manager) Unsealed() (*proton.Client, *Keys, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	switch m.state {
	case StateUnsealed:
		return m.client, m.keys, nil
	case StateSealed:
		return nil, nil, ErrSealed
	default:
		return nil, nil, ErrLoggedOut
	}
}

// State is the current state.
func (m *Manager) State() State {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.state
}

// Status reports state for display. It never includes secrets.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()

	st := Status{State: m.state, Online: m.client != nil, LastError: m.lastErr, Since: m.since, WritesEnabled: m.cfg.AllowWrites}

	if m.sess != nil {
		st.Username = m.sess.Username
	} else if m.pending != nil {
		st.Username = m.pending.username
	}

	if m.keys != nil {
		st.Email = m.keys.User.Email
		if st.Email == "" && len(m.keys.Addresses) > 0 {
			st.Email = m.keys.Addresses[0].Email
		}
	}

	return st
}

// Close releases network resources. Keys are cleared.
func (m *Manager) Close() {
	m.takeHV().clear()

	m.mu.Lock()
	keys := m.keys
	client := m.client
	m.keys = nil
	m.mu.Unlock()

	keys.clear()

	if client != nil {
		client.Close()
	}

	m.pm.Close()
}

// setState moves to s and clears the last error.
func (m *Manager) setState(s State) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.state = s
	m.since = time.Now()
	m.lastErr = ""
}

func (m *Manager) setLastErr(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastErr = msg
}

func (m *Manager) sessionSaved() bool {
	sess, err := m.store.LoadSession()
	return err == nil && sess != nil
}

func (m *Manager) clearPending() {
	m.mu.Lock()
	pending := m.pending
	m.pending = nil

	if m.state == StateAwaiting2FA {
		m.state = StateLoggedOut
		m.since = time.Now()
	}
	m.mu.Unlock()

	if pending != nil {
		zero(pending.password)
		pending.client.Close()
	}
}

// HumanVerificationURL is the page on which to complete the human
// verification Proton asked for at the last login, or "" if none is pending.
func (m *Manager) HumanVerificationURL() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.hv == nil || time.Now().After(m.hv.expires) {
		return ""
	}

	q := url.Values{}
	q.Set("methods", strings.Join(m.hv.details.Methods, ","))
	q.Set("token", m.hv.details.Token)

	return humanVerificationBase + "?" + q.Encode()
}

const humanVerificationBase = "https://verify.proton.me/"

func (m *Manager) loginError(username string, password []byte, err error) error {
	var apiErr *proton.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case proton.HumanVerificationRequired:
			details, derr := apiErr.GetHVDetails()
			if derr != nil || details.Token == "" {
				return fmt.Errorf("human verification requested, but its details are unreadable: %w", err)
			}

			hv := &pendingHV{
				username: username,
				password: append([]byte(nil), password...),
				details:  details,
				expires:  time.Now().Add(hvTTL),
			}

			m.mu.Lock()
			old := m.hv
			m.hv = hv
			m.mu.Unlock()
			old.clear()

			return ErrHumanVerification
		case proton.PasswordWrong:
			return errors.New("username or password is wrong")
		}
	}

	return fmt.Errorf("login: %w", err)
}

func isInvalidSession(err error) bool {
	// Only Proton saying the refresh token itself is bad ends the session.
	// Any other refusal (a rejected app version, code 5002 or 5003, is a 400)
	// leaves the token on disk so a corrected service can resume with it.
	var apiErr *proton.APIError
	if errors.As(err, &apiErr) && apiErr.Code != 0 {
		return apiErr.Code == proton.AuthRefreshTokenInvalid
	}

	var respErr *resty.ResponseError
	if errors.As(err, &respErr) && respErr.Response != nil {
		switch respErr.Response.StatusCode() {
		case http.StatusUnauthorized, http.StatusUnprocessableEntity:
			return true
		}
	}

	return false
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// restyLogger sends go-proton-api's request logs to slog at debug level;
// errors also reach callers as returned errors.
type restyLogger struct{ l *slog.Logger }

func (r restyLogger) Errorf(format string, v ...any) {
	r.l.Debug(fmt.Sprintf(format, v...), "source", "proton")
}
func (r restyLogger) Warnf(format string, v ...any) {
	r.l.Debug(fmt.Sprintf(format, v...), "source", "proton")
}
func (r restyLogger) Debugf(format string, v ...any) {
	r.l.Debug(fmt.Sprintf(format, v...), "source", "proton")
}
