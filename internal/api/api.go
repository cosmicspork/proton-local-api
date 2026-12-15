// Package api serves the local JSON API that readers use.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

// MaxRange caps one events or free/busy query. Readers ask for what they
// show, not for the whole history.
const MaxRange = 366 * 24 * time.Hour

// Server holds the API's dependencies.
type Server struct {
	sess *session.Manager
	cal  *calendar.Service
	mail *mail.Service
	log  *slog.Logger
	loop *eventloop.Loop
}

// WithSync reports the event loop in /v1/status and serves its changes at
// GET /v1/events.
func (s *Server) WithSync(l *eventloop.Loop) *Server {
	s.loop = l
	return s
}

// New builds the API server.
func New(sess *session.Manager, cal *calendar.Service, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}

	return &Server{sess: sess, cal: cal, log: log}
}

// Handler returns the API routes, with no transport guard.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HealthPath, s.health)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("GET /v1/calendars", s.calendars)
	mux.HandleFunc("GET /v1/calendars/{id}/events", s.events)
	mux.HandleFunc("GET /v1/freebusy", s.freeBusy)
	mux.HandleFunc("GET /v1/events", s.stream)
	s.mailRoutes(mux)
	s.writeRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
	})

	return mux
}

// HealthPath is the liveness route, the one route served without a token.
// Guard matches it exactly, so no other path can borrow its exemption.
const HealthPath = "/healthz"

// health says only that the process answers and which state the session is
// in. It is 200 in every state: a sealed service is alive and waiting for its
// mailbox password, and a restart would only seal it again.
func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"state": s.sess.State()})
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	st := s.sess.Status()

	mailSync := "not implemented"
	if s.mail != nil {
		mailSync = "live: fetched from Proton on request"
	}

	var sync any = map[string]any{
		"calendar": "live: ranges are fetched from Proton on request",
		"mail":     mailSync,
	}

	if s.loop != nil {
		st := s.loop.Status()
		if ms, ok := st.Components["mail"].(interface{ Summary() string }); ok {
			mailSync = ms.Summary()
		}

		sync = struct {
			eventloop.Status
			Mail string `json:"mail"`
		}{st, mailSync}
	}

	writeJSON(w, http.StatusOK, map[string]any{"session": st, "sync": sync})
}

// keepAlive is how often an idle event stream gets a comment line, so
// readers and proxies can tell a quiet stream from a dead one.
const keepAlive = 25 * time.Second

// stream serves changes as server-sent events until the reader leaves or
// the session seals. Each event names what changed (IDs only); readers fetch
// the data through the other endpoints.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	if s.loop == nil {
		writeError(w, http.StatusNotFound, "not_found", "the event stream is not enabled")
		return
	}

	if _, _, err := s.sess.Unsealed(); err != nil {
		s.fail(w, err)
		return
	}

	rc := http.NewResponseController(w)

	changes, cancel := s.loop.Subscribe()
	defer cancel()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprint(w, ": proton-local-api changes\n\n")
	if rc.Flush() != nil {
		return
	}

	tick := time.NewTicker(keepAlive)
	defer tick.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			_, _ = fmt.Fprint(w, ": keep-alive\n\n")
		case c, ok := <-changes:
			if !ok {
				return
			}

			data, err := json.Marshal(c)
			if err != nil {
				return
			}

			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", c.Kind, data)

			if c.Kind == eventloop.KindSession {
				_ = rc.Flush()
				return
			}
		}

		if rc.Flush() != nil {
			return
		}
	}
}

func (s *Server) calendars(w http.ResponseWriter, r *http.Request) {
	cals, err := s.cal.Calendars(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"calendars": cals})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	start, end, loc, err := parseRange(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	res, err := s.cal.Events(r.Context(), r.PathValue("id"), start, end, loc)
	if err != nil {
		s.fail(w, err)
		return
	}

	if wantsICS(r) {
		out, err := calendar.ICS(res.Events)
		if err != nil {
			s.fail(w, err)
			return
		}

		w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
		_, _ = w.Write(out) //nolint:gosec // text/calendar, not HTML

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) freeBusy(w http.ResponseWriter, r *http.Request) {
	start, end, loc, err := parseRange(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	var ids []string

	for _, id := range strings.Split(r.URL.Query().Get("calendars"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}

	busy, errs, err := s.cal.FreeBusy(r.Context(), ids, start, end, loc)
	if err != nil {
		s.fail(w, err)
		return
	}

	body := map[string]any{"start": start, "end": end, "timezone": loc.String(), "busy": busy}
	if len(errs) > 0 {
		body["errors"] = errs
	}

	writeJSON(w, http.StatusOK, body)
}

func wantsICS(r *http.Request) bool {
	if f := r.URL.Query().Get("format"); f != "" {
		return f == "ics"
	}

	return strings.Contains(r.Header.Get("Accept"), "text/calendar")
}

// parseRange reads start, end (RFC 3339, or YYYY-MM-DD in tz) and tz (IANA
// name, default UTC).
func parseRange(r *http.Request) (time.Time, time.Time, *time.Location, error) {
	q := r.URL.Query()

	tz := q.Get("tz")
	if tz == "" {
		tz = "UTC"
	}

	if tz == "Local" {
		return time.Time{}, time.Time{}, nil, errors.New("tz must be an IANA name such as Europe/Paris")
	}

	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("unknown tz %q", tz)
	}

	parse := func(name string) (time.Time, error) {
		v := q.Get(name)
		if v == "" {
			return time.Time{}, fmt.Errorf("%s is required", name)
		}

		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t, nil
		}

		if t, err := time.ParseInLocation(time.DateOnly, v, loc); err == nil {
			return t, nil
		}

		return time.Time{}, fmt.Errorf("%s must be RFC 3339 or YYYY-MM-DD", name)
	}

	start, err := parse("start")
	if err != nil {
		return time.Time{}, time.Time{}, nil, err
	}

	end, err := parse("end")
	if err != nil {
		return time.Time{}, time.Time{}, nil, err
	}

	if !end.After(start) {
		return time.Time{}, time.Time{}, nil, errors.New("end must be after start")
	}

	if end.Sub(start) > MaxRange {
		return time.Time{}, time.Time{}, nil, errors.New("range is longer than 366 days")
	}

	return start, end, loc, nil
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var apiErr *proton.APIError

	switch {
	case errors.Is(err, session.ErrSealed):
		writeError(w, http.StatusLocked, "sealed", err.Error())
	case errors.Is(err, session.ErrLoggedOut):
		writeError(w, http.StatusLocked, "logged_out", err.Error())
	case errors.Is(err, calendar.ErrNotFound), errors.Is(err, mail.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, mail.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.As(err, &apiErr):
		writeError(w, http.StatusBadGateway, "proton_error", err.Error())
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// Auth is what Guard asks of requests on one transport.
type Auth struct {
	// Token is the bearer token every request needs. Empty refuses every
	// request unless NoAuth is set.
	Token string
	// NoAuth serves requests without Token: the Unix socket, whose directory
	// is the gate, or a TCP listener started with --insecure-no-auth.
	NoAuth bool
	// WriteToken, when set, is the only token write requests are accepted
	// with, and it is accepted for nothing else.
	WriteToken string
	// LoopbackHost accepts a Host header that names a loopback address,
	// against DNS rebinding.
	LoopbackHost bool
	// Hosts are further Host names accepted, lowercase and without ports.
	// When neither LoopbackHost nor Hosts is set, any Host is accepted.
	Hosts []string
}

// Guard wraps the API for one transport.
//
// Every request with an Origin header is refused, since browsers send one and
// readers do not. The Host must be one auth accepts, then the request needs
// the bearer token in its Authorization header (never in the query string).
// Write routes are the only routes with a method other than GET or HEAD, so
// such a request needs auth.WriteToken when one is set. Every token failure
// gets the same 401 answer.
//
// A GET or HEAD of exactly HealthPath needs no token, so a liveness check
// needs no secret, but it still passes the Origin and Host checks: those
// keep a web page from reading even the session state through DNS rebinding.
func Guard(h http.Handler, auth Auth) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			writeError(w, http.StatusForbidden, "forbidden", "browser requests are not accepted")
			return
		}

		if !auth.hostOK(r.Host) {
			writeError(w, http.StatusForbidden, "forbidden", "this API does not answer to that Host")
			return
		}

		read := r.Method == http.MethodGet || r.Method == http.MethodHead

		want, open := auth.Token, auth.NoAuth
		if auth.WriteToken != "" && !read {
			want, open = auth.WriteToken, false
		}

		// Only the literal path qualifies: Path is not cleaned before this
		// point, and an empty RawPath means it was not percent-encoded, so
		// neither /healthz/../v1/status nor an encoded spelling gets through.
		if read && r.URL.Path == HealthPath && r.URL.RawPath == "" {
			open = true
		}

		if !open {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")

				return
			}
		}

		h.ServeHTTP(w, r)
	})
}

func (a Auth) hostOK(hostport string) bool {
	if !a.LoopbackHost && len(a.Hosts) == 0 {
		return true
	}

	if a.LoopbackHost && IsLoopbackHost(hostport) {
		return true
	}

	return HostIn(hostport, a.Hosts)
}

// HostIn reports whether a Host header (with or without port) names one of
// hosts, which are lowercase and without ports. The port is ignored and the
// name compared without case.
func HostIn(hostport string, hosts []string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}

	host = strings.ToLower(strings.Trim(host, "[]"))

	return host != "" && slices.Contains(hosts, host)
}

// IsLoopbackHost reports whether a Host header (with or without port) names
// a loopback address.
func IsLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}

	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}
