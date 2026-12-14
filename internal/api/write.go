package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/emersion/go-ical"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

// maxWriteBody caps a write request's body.
const maxWriteBody = 4 << 20

// syncTimeout bounds the event loop tick that follows a write.
const syncTimeout = 30 * time.Second

// writeRoutes are the only routes that change the account: saving drafts
// and creating calendar events. They answer 403 unless the service runs
// with --allow-writes, and 423 while sealed.
func (s *Server) writeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/calendars/{id}/events", s.writeGate(s.createEvent))

	if s.mail != nil {
		mux.HandleFunc("POST /v1/mail/drafts", s.writeGate(s.createDraft))
		mux.HandleFunc("PUT /v1/mail/drafts/{id}", s.writeGate(s.updateDraft))
	}
}

func (s *Server) writeGate(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.sess.WritesEnabled() {
			s.failWrite(w, session.ErrWritesDisabled)
			return
		}

		if _, _, err := s.sess.Unsealed(); err != nil {
			s.fail(w, err)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxWriteBody)
		h(w, r)
	}
}

func (s *Server) createEvent(w http.ResponseWriter, r *http.Request) {
	var (
		vevent *ical.Component
		err    error
	)

	switch mediaType(r) {
	case "text/calendar":
		var body []byte
		if body, err = io.ReadAll(r.Body); err == nil {
			vevent, err = calendar.ParseICS(body)
		}
	case "application/json", "":
		var in calendar.NewEvent
		if err = decodeJSON(r, &in); err == nil {
			vevent, err = in.VEvent()
		}
	default:
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "send application/json or text/calendar")
		return
	}

	if err != nil {
		s.failWrite(w, err)
		return
	}

	created, err := s.cal.CreateEvent(r.Context(), r.PathValue("id"), vevent)
	if err != nil {
		s.failWrite(w, err)
		return
	}

	s.afterWrite(r.Context())
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) createDraft(w http.ResponseWriter, r *http.Request) {
	var in mail.Draft
	if err := decodeJSON(r, &in); err != nil {
		s.failWrite(w, err)
		return
	}

	msg, err := s.mail.CreateDraft(r.Context(), in)
	if err != nil {
		s.failWrite(w, err)
		return
	}

	s.afterWrite(r.Context())
	w.Header().Set("Location", "/v1/mail/messages/"+msg.ID)
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) updateDraft(w http.ResponseWriter, r *http.Request) {
	var in mail.Draft
	if err := decodeJSON(r, &in); err != nil {
		s.failWrite(w, err)
		return
	}

	msg, err := s.mail.UpdateDraft(r.Context(), r.PathValue("id"), in)
	if err != nil {
		s.failWrite(w, err)
		return
	}

	s.afterWrite(r.Context())
	writeJSON(w, http.StatusOK, msg)
}

// afterWrite runs one event loop tick, so what was written reaches the
// index and /v1/events through the normal event path before the answer, as
// the web client calls its event manager after a save.
func (s *Server) afterWrite(ctx context.Context) {
	if s.loop == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
	defer cancel()

	if err := s.loop.Sync(ctx); err != nil && !errors.Is(err, eventloop.ErrNotRunning) {
		s.log.Warn("sync after write failed; the next tick catches up", "err", err)
	}
}

func mediaType(r *http.Request) string {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return ""
	}

	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "invalid"
	}

	return mt
}

// errBadBody wraps a request body that is not the JSON expected.
var errBadBody = errors.New("bad request body")

func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}

		return fmt.Errorf("%w: %w", errBadBody, err)
	}

	if dec.More() {
		return fmt.Errorf("%w: one JSON object expected", errBadBody)
	}

	return nil
}

func (s *Server) failWrite(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError

	switch {
	case errors.Is(err, session.ErrWritesDisabled):
		writeError(w, http.StatusForbidden, "writes_disabled", err.Error())
	case errors.Is(err, calendar.ErrAttendees):
		writeError(w, http.StatusBadRequest, "attendees_not_supported", err.Error())
	case errors.Is(err, calendar.ErrReadOnly):
		writeError(w, http.StatusForbidden, "read_only", err.Error())
	case errors.Is(err, mail.ErrNotDraft):
		writeError(w, http.StatusConflict, "not_a_draft", err.Error())
	case errors.Is(err, errBadBody), errors.Is(err, calendar.ErrInvalidEvent), errors.Is(err, mail.ErrInvalidDraft):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("request body is over %d bytes", tooBig.Limit))
	default:
		s.fail(w, err)
	}
}
