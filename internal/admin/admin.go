// Package admin serves the admin page: login, 2FA, unseal, seal, revoke and
// wipe cache.
package admin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/api"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

//go:embed page.html
var pageFS embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"scramble":  scramble,
	"vault":     vaultFor,
	"brandMark": func() template.HTML { return brandMark },
}).ParseFS(pageFS, "page.html"))

// opTimeout bounds one admin action (SRP login plus key unlock can be slow).
const opTimeout = 90 * time.Second

// Server is the admin page.
type Server struct {
	sess    *session.Manager
	log     *slog.Logger
	csrf    string
	version string
	listen  string
	loop    *eventloop.Loop
	// noAuthAPI is the address of a data API listener that answers
	// without a token, warned about on the page.
	noAuthAPI string
	// hosts are Host names accepted besides loopback names.
	hosts []string
	// token, when set, is the HTTP Basic password every request needs.
	token string

	// attempts throttles failed logins, 2FA codes and unseals; attemptMu
	// runs one such attempt at a time, so parallel requests cannot all pass
	// the throttle before the first failure is counted.
	attempts  *throttle
	attemptMu sync.Mutex

	mu    sync.Mutex
	flash *flash
}

// WithSync shows the event loop's state on the page.
func (s *Server) WithSync(l *eventloop.Loop) *Server {
	s.loop = l
	return s
}

// WithHosts accepts Host headers naming hosts (lowercase, without ports)
// besides loopback names, for a port forward or a local alias.
func (s *Server) WithHosts(hosts []string) *Server {
	s.hosts = hosts
	return s
}

// WithToken asks every request for token as its HTTP Basic password, with
// any user name. Empty asks for none.
func (s *Server) WithToken(token string) *Server {
	s.token = token
	return s
}

// WithNoAuthAPI warns on the page that the data API on addr answers without
// a token. Empty shows no warning.
func (s *Server) WithNoAuthAPI(addr string) *Server {
	s.noAuthAPI = addr
	return s
}

type flash struct {
	Error bool
	Text  string
}

// New builds the admin server with a fresh CSRF token. listen is the address
// the page is served on, shown in its header; empty shows none.
func New(sess *session.Manager, version, listen string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}

	return &Server{
		sess:     sess,
		log:      log,
		csrf:     hex.EncodeToString(raw),
		version:  version,
		listen:   listen,
		attempts: newThrottle(),
	}
}

// Handler returns the admin routes behind the Host, token and CSRF checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /login", s.attempt(s.login))
	mux.HandleFunc("POST /login/continue", s.action(s.continueLogin))
	mux.HandleFunc("POST /login/cancel", s.action(s.cancelLogin))
	mux.HandleFunc("POST /2fa", s.attempt(s.totp))
	mux.HandleFunc("POST /unseal", s.attempt(s.unseal))
	mux.HandleFunc("POST /seal", s.action(s.seal))
	mux.HandleFunc("POST /revoke", s.action(s.revoke))
	mux.HandleFunc("POST /wipe-cache", s.action(s.wipe))

	return s.guard(mux)
}

func (s *Server) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		hdr.Set("Cache-Control", "no-store")
		// Not no-referrer: under that policy browsers send "Origin: null" on form
		// POSTs, which the origin check below would refuse.
		hdr.Set("Referrer-Policy", "same-origin")
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("X-Frame-Options", "DENY")

		// Against DNS rebinding: a page on another name that resolves to
		// loopback reaches this listener with its own name as the Host.
		if !api.IsLoopbackHost(r.Host) && !api.HostIn(r.Host, s.hosts) {
			http.Error(w, "this page answers only to a loopback Host or one named in --admin-hosts", http.StatusForbidden)
			return
		}

		if s.token != "" && !s.authorized(r) {
			if r.Header.Get("Authorization") != "" {
				s.log.Info("admin request with a wrong token refused", "remote", r.RemoteAddr)
			}

			// Basic rather than a bearer token: the page has no scripts, and
			// a browser attaches Basic credentials to its own form posts.
			hdr.Set("WWW-Authenticate", `Basic realm="proton-local-api admin"`)
			http.Error(w, "the admin token is required", http.StatusUnauthorized)

			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if msg := crossSite(r); msg != "" {
				http.Error(w, msg, http.StatusForbidden)
				return
			}

			if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(s.csrf)) != 1 {
				http.Error(w, "stale or missing form token; reload the page", http.StatusForbidden)
				return
			}
		}

		h.ServeHTTP(w, r)
	})
}

// authorized reports whether r carries the admin token as its Basic
// password. The user name is not checked.
func (s *Server) authorized(r *http.Request) bool {
	_, password, ok := r.BasicAuth()
	return ok && subtle.ConstantTimeCompare([]byte(password), []byte(s.token)) == 1
}

// crossSite says why a state-changing request looks sent by a page on
// another site, or returns "".
//
// Sec-Fetch-Site is the browser's own verdict; browsers send it to loopback
// and HTTPS origins, and it must be same-origin. Without it (an older
// browser, or an --admin-hosts name over plain HTTP) the Origin header must
// name this page's origin, and whenever Origin is sent it must match. A
// request with neither header is accepted: browsers send Origin on every
// cross-origin POST, so only clients that are not browsers (curl, scripts the
// operator runs) send neither, and a web page gains nothing from it. Such a
// request still needs the form token.
func crossSite(r *http.Request) string {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return "cross-site request refused (Sec-Fetch-Site: " + site + ")"
	}

	if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r) {
		return "cross-origin request refused"
	}

	return ""
}

// sameOrigin reports whether an Origin header names the scheme, host and
// port the request was sent to. "null", sent for opaque origins, never does.
func sameOrigin(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Path != "" || u.User != nil {
		return false
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}

	if !strings.EqualFold(u.Scheme, scheme) {
		return false
	}

	oh, op := splitHostPort(u.Host, scheme)
	rh, rp := splitHostPort(r.Host, scheme)

	return oh == rh && op == rp
}

// splitHostPort splits a host[:port], lowercased, with the scheme's default
// port when none is given.
func splitHostPort(hostport, scheme string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(h), p
	}

	port = "80"
	if scheme == "https" {
		port = "443"
	}

	return strings.ToLower(strings.Trim(hostport, "[]")), port
}

type view struct {
	Status  session.Status
	CSRF    string
	Flash   *flash
	Version string
	// Listen is the admin page's own address.
	Listen string
	// HVURL is Proton's human verification page for a pending login.
	HVURL string
	// Sync is the event loop's state, when there is one.
	Sync *eventloop.Status
	// NoAuthAPI is the address of a data API listener that answers without
	// a token.
	NoAuthAPI string
}

// View names what the page shows: the session state, or "verify" while a
// logged-out session waits on human verification.
func (v view) View() string {
	if v.Status.State == session.StateLoggedOut && v.HVURL != "" {
		return "verify"
	}

	return string(v.Status.State)
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	f := s.flash
	s.flash = nil
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	v := view{
		Status:    s.sess.Status(),
		CSRF:      s.csrf,
		Flash:     f,
		Version:   s.version,
		Listen:    s.listen,
		HVURL:     s.sess.HumanVerificationURL(),
		NoAuthAPI: s.noAuthAPI,
	}

	if s.loop != nil {
		st := s.loop.Status()
		v.Sync = &st
	}

	if err := page.Execute(w, v); err != nil {
		s.log.Error("render admin page", "err", err)
	}
}

// action runs fn, stores its message for the next page view, and redirects
// back to the page (POST, redirect, GET).
func (s *Server) action(fn func(context.Context, *http.Request) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A login or unseal half done at Proton must not be dropped because
		// the browser gave up on the page (a reload, a second click).
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), opTimeout)
		defer cancel()

		msg, err := fn(ctx, r)

		s.mu.Lock()
		if err != nil {
			s.log.Info("admin action failed", "path", r.URL.Path, "err", err)
			s.flash = &flash{Error: true, Text: err.Error()}
		} else {
			s.flash = &flash{Text: msg}
		}
		s.mu.Unlock()

		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// attempt is action for a step that tests a secret: it answers 429 without
// running fn while the throttle asks for a wait, and counts fn's failures.
func (s *Server) attempt(fn func(context.Context, *http.Request) (string, error)) http.HandlerFunc {
	act := s.action(func(ctx context.Context, r *http.Request) (string, error) {
		msg, err := fn(ctx, r)
		if err != nil {
			// Any failure counts: the page cannot always tell a wrong
			// secret from another error, and the free budget covers
			// honest retries.
			s.attempts.failed()
		} else if s.sess.State() != session.StateAwaiting2FA {
			// A password still waiting on its 2FA code is half a login:
			// clearing the count there would let the codes be guessed a
			// few at a time between fresh logins.
			s.attempts.succeeded()
		}

		return msg, err
	})

	return func(w http.ResponseWriter, r *http.Request) {
		s.attemptMu.Lock()
		defer s.attemptMu.Unlock()

		if wait := s.attempts.wait(); wait > 0 {
			text, secs := waitText(wait)
			s.log.Info("admin attempt throttled", "path", r.URL.Path, "wait", text)
			w.Header().Set("Retry-After", secs)
			http.Error(w, "Too many failed attempts. Wait "+text+" before trying again, then go back to the admin page.", http.StatusTooManyRequests)

			return
		}

		act(w, r)
	}
}

func (s *Server) login(ctx context.Context, r *http.Request) (string, error) {
	password := []byte(r.PostFormValue("password"))
	defer clear(password)

	state, err := s.sess.Login(ctx, strings.TrimSpace(r.PostFormValue("username")), password, strings.TrimSpace(r.PostFormValue("totp")))
	if err != nil {
		return "", err
	}

	return loginResult(state), nil
}

func (s *Server) continueLogin(ctx context.Context, _ *http.Request) (string, error) {
	state, err := s.sess.ContinueLogin(ctx)
	if err != nil {
		return "", err
	}

	return loginResult(state), nil
}

func (s *Server) cancelLogin(context.Context, *http.Request) (string, error) {
	s.sess.CancelLogin()
	return "Login cancelled.", nil
}

func loginResult(state session.State) string {
	switch state {
	case session.StateAwaiting2FA:
		return "Password accepted. Enter your 2FA code."
	case session.StateSealed:
		return "Logged in. Enter the mailbox password to unseal."
	default:
		return "Logged in and unsealed."
	}
}

func (s *Server) totp(ctx context.Context, r *http.Request) (string, error) {
	state, err := s.sess.SubmitTOTP(ctx, strings.TrimSpace(r.PostFormValue("totp")))
	if err != nil {
		return "", err
	}

	if state == session.StateUnsealed {
		return "Logged in and unsealed.", nil
	}

	return "Logged in. Enter the mailbox password to unseal.", nil
}

func (s *Server) unseal(ctx context.Context, r *http.Request) (string, error) {
	password := []byte(r.PostFormValue("password"))
	defer clear(password)

	if err := s.sess.Unseal(ctx, password); err != nil {
		return "", err
	}

	return "Unsealed.", nil
}

func (s *Server) seal(context.Context, *http.Request) (string, error) {
	s.sess.Seal()
	return "Sealed. Keys were dropped from memory.", nil
}

func (s *Server) revoke(ctx context.Context, r *http.Request) (string, error) {
	if r.PostFormValue("confirm") != "yes" {
		return "", errConfirm
	}

	if err := s.sess.Revoke(ctx); err != nil {
		return "", err
	}

	return "Session revoked at Proton and removed here, with the cache.", nil
}

func (s *Server) wipe(context.Context, *http.Request) (string, error) {
	if err := s.sess.WipeCache(); err != nil {
		return "", err
	}

	return "Local cache wiped.", nil
}

type confirmError struct{}

func (confirmError) Error() string { return "tick the box to confirm" }

var errConfirm error = confirmError{}
