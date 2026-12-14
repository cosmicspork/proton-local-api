package api

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/mail"
)

// WithMail serves the read-only mail endpoints from m.
func (s *Server) WithMail(m *mail.Service) *Server {
	s.mail = m
	return s
}

func (s *Server) mailRoutes(mux *http.ServeMux) {
	if s.mail == nil {
		return
	}

	mux.HandleFunc("GET /v1/mail/labels", s.mailLabels)
	mux.HandleFunc("GET /v1/mail/messages", s.mailMessages)
	mux.HandleFunc("GET /v1/mail/messages/{id}", s.mailMessage)
	mux.HandleFunc("GET /v1/mail/messages/{id}/attachments/{att}", s.mailAttachment)
	mux.HandleFunc("GET /v1/mail/conversations", s.mailConversations)
	mux.HandleFunc("GET /v1/mail/conversations/{id}", s.mailConversation)
}

func (s *Server) mailLabels(w http.ResponseWriter, r *http.Request) {
	labels, err := s.mail.Labels(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"labels": labels})
}

func (s *Server) mailMessages(w http.ResponseWriter, r *http.Request) {
	q, err := parseMailQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	page, err := s.mail.Messages(r.Context(), q)
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, page)
}

func (s *Server) mailMessage(w http.ResponseWriter, r *http.Request) {
	msg, err := s.mail.Message(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, msg)
}

func (s *Server) mailAttachment(w http.ResponseWriter, r *http.Request) {
	att, err := s.mail.Attachment(r.Context(), r.PathValue("id"), r.PathValue("att"))
	if err != nil {
		s.fail(w, err)
		return
	}

	typ := "application/octet-stream"
	if mt, params, err := mime.ParseMediaType(att.MIMEType); err == nil {
		typ = mime.FormatMediaType(mt, params)
	}

	disp := mime.FormatMediaType("attachment", map[string]string{"filename": att.Name})
	if disp == "" {
		disp = "attachment"
	}

	h := w.Header()
	h.Set("Content-Type", typ)
	h.Set("Content-Disposition", disp)
	h.Set("Content-Length", strconv.Itoa(len(att.Data)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Signature-Verification", string(att.Verification))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(att.Data) //nolint:gosec // served as a download with nosniff, never rendered by this service
}

func (s *Server) mailConversations(w http.ResponseWriter, r *http.Request) {
	q, err := parseMailQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	page, err := s.mail.Conversations(r.Context(), q)
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, page)
}

func (s *Server) mailConversation(w http.ResponseWriter, r *http.Request) {
	bodies := false

	if v := r.URL.Query().Get("bodies"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "bodies must be true or false")
			return
		}

		bodies = b
	}

	th, err := s.mail.Conversation(r.Context(), r.PathValue("id"), bodies)
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, http.StatusOK, th)
}

// parseMailQuery reads the filters shared by message and conversation lists:
// q, label, from, to, subject, after and before (RFC 3339, or YYYY-MM-DD in
// tz), unread, page and page_size.
func parseMailQuery(r *http.Request) (mail.Query, error) {
	v := r.URL.Query()

	q := mail.Query{
		Text:    v.Get("q"),
		LabelID: v.Get("label"),
		From:    v.Get("from"),
		To:      v.Get("to"),
		Subject: v.Get("subject"),
	}

	tz := v.Get("tz")
	if tz == "" {
		tz = "UTC"
	}

	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "Local" {
		return mail.Query{}, fmt.Errorf("unknown tz %q", tz)
	}

	for name, dst := range map[string]*time.Time{"after": &q.After, "before": &q.Before} {
		s := v.Get(name)
		if s == "" {
			continue
		}

		if t, err := time.Parse(time.RFC3339, s); err == nil {
			*dst = t
		} else if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
			*dst = t
		} else {
			return mail.Query{}, fmt.Errorf("%s must be RFC 3339 or YYYY-MM-DD", name)
		}
	}

	if !q.After.IsZero() && !q.Before.IsZero() && !q.Before.After(q.After) {
		return mail.Query{}, errors.New("before must be later than after")
	}

	if s := v.Get("unread"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return mail.Query{}, errors.New("unread must be true or false")
		}

		q.Unread = &b
	}

	if s := v.Get("page"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return mail.Query{}, errors.New("page must be a whole number from 0")
		}

		q.Page = n
	}

	if s := v.Get("page_size"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > mail.MaxPageSize {
			return mail.Query{}, fmt.Errorf("page_size must be from 1 to %d", mail.MaxPageSize)
		}

		q.PageSize = n
	}

	return q, nil
}
