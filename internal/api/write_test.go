package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cosmicspork/proton-local-api/internal/calendar"
	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
)

func (h *harness) send(t *testing.T, method, path, contentType, body string) (int, string, http.Header) {
	t.Helper()

	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)

	return res.StatusCode, string(b), res.Header
}

func errorCode(t *testing.T, body string) string {
	t.Helper()

	var e struct{ Error struct{ Code string } }
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("not an error body: %s", body)
	}

	return e.Error.Code
}

func TestWritesOffByDefault(t *testing.T) {
	h := setup(t, open)

	draft := `{"from":"` + h.env.Email + `","subject":"x"}`
	event := `{"summary":"x","start":"2026-12-15T10:00","end":"2026-12-15T11:00"}`

	check := func(when string) {
		for _, w := range []struct{ method, path, body string }{
			{http.MethodPost, "/v1/mail/drafts", draft},
			{http.MethodPut, "/v1/mail/drafts/Zm9vYmFyYmF6cXV4cXV1eA==", draft},
			{http.MethodPost, "/v1/calendars/" + h.cal.ID + "/events", event},
			{http.MethodPost, "/v1/mail/labels", `{"name":"x"}`},
			{http.MethodPut, "/v1/mail/labels/Zm9vYmFyYmF6cXV4cXV1eA==", `{"name":"x"}`},
			{http.MethodDelete, "/v1/mail/labels/Zm9vYmFyYmF6cXV4cXV1eA==", ""},
			{http.MethodPut, "/v1/mail/messages/Zm9vYmFyYmF6cXV4cXV1eA==/labels/Zm9vYmFyYmF6cXV4cXV1eA==", ""},
			{http.MethodDelete, "/v1/mail/messages/Zm9vYmFyYmF6cXV4cXV1eA==/labels/Zm9vYmFyYmF6cXV4cXV1eA==", ""},
			{http.MethodPost, "/v1/mail/messages/Zm9vYmFyYmF6cXV4cXV1eA==/archive", ""},
		} {
			code, body, _ := h.send(t, w.method, w.path, "application/json", w.body)
			if code != http.StatusForbidden || errorCode(t, body) != "writes_disabled" || !strings.Contains(body, "--allow-writes") {
				t.Errorf("%s %s %s: %d %s", when, w.method, w.path, code, body)
			}
		}
	}

	check("logged out")

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	check("unsealed")

	if _, body, _ := h.get(t, "/v1/status", nil); !strings.Contains(body, `"writes_enabled": false`) {
		t.Errorf("status: %s", body)
	}

	if n := len(h.env.Writes.Drafts()) + len(h.env.Writes.EventSyncs()) + len(h.env.Writes.Labels()); n != 0 {
		t.Fatalf("%d writes reached Proton", n)
	}
}

func TestWriteEndpoints(t *testing.T) {
	h := setupWith(t, open, true)

	draft := `{"from":"` + h.env.Email + `","to":[{"name":"Ana","address":"ana@example.com"}],"subject":"Hello","text":"Hi Ana"}`
	eventsPath := "/v1/calendars/" + h.cal.ID + "/events"

	// Logged out and sealed answer 423 before the body is read.
	if code, body, _ := h.send(t, http.MethodPost, "/v1/mail/drafts", "application/json", "{"); code != http.StatusLocked || errorCode(t, body) != "logged_out" {
		t.Fatalf("logged out: %d %s", code, body)
	}

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if _, body, _ := h.get(t, "/v1/status", nil); !strings.Contains(body, `"writes_enabled": true`) {
		t.Errorf("status: %s", body)
	}

	code, body, hdr := h.send(t, http.MethodPost, "/v1/mail/drafts", "application/json", draft)
	if code != http.StatusCreated {
		t.Fatalf("create draft: %d %s", code, body)
	}

	var msg mailpkg.Message
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatal(err)
	}

	if !msg.Draft || msg.Text != "Hi Ana" || msg.Verification != mailpkg.Verified || hdr.Get("Location") != "/v1/mail/messages/"+msg.ID {
		t.Fatalf("draft: %s %v", body, hdr)
	}

	// A new draft has a Message-ID, served as other messages' are: without
	// angle brackets, at the sender's domain.
	_, domain, _ := strings.Cut(h.env.Email, "@")
	if !strings.HasSuffix(msg.MessageID, "@"+domain) || strings.ContainsAny(msg.MessageID, "<> ") || len(msg.MessageID) < 23+len(domain) {
		t.Fatalf("draft message_id %q", msg.MessageID)
	}

	update := strings.Replace(draft, `"text":"Hi Ana"`, `"html":"<p>Hi Ana</p>"`, 1)
	if code, body, _ := h.send(t, http.MethodPut, "/v1/mail/drafts/"+msg.ID, "application/json", update); code != http.StatusOK ||
		!strings.Contains(body, `"mime_type": "text/html"`) || !strings.Contains(body, `"message_id": "`+msg.MessageID+`"`) {
		t.Fatalf("update draft: %d %s", code, body)
	}

	if code, body, _ := h.get(t, "/v1/mail/messages/"+msg.ID, nil); code != http.StatusOK || !strings.Contains(body, `"message_id": "`+msg.MessageID+`"`) {
		t.Fatalf("read draft: %d %s", code, body)
	}

	code, body, _ = h.send(t, http.MethodPost, eventsPath, "", `{"summary":"Standup","start":"2026-12-15T09:00","end":"2026-12-15T09:15","tz":"Europe/Paris","rrule":"FREQ=DAILY;COUNT=5"}`)
	if code != http.StatusCreated {
		t.Fatalf("create event: %d %s", code, body)
	}

	var created calendar.Created
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}

	if created.Event.Summary != "Standup" || created.Event.Verification != calendar.Verified || created.Event.RRule != "FREQ=DAILY;COUNT=5" {
		t.Fatalf("event: %s", body)
	}

	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:ics-1@test\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART;VALUE=DATE:20261231\r\nSUMMARY:New Year's Eve\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

	if code, body, _ := h.send(t, http.MethodPost, eventsPath, "text/calendar; charset=utf-8", ics); code != http.StatusCreated || !strings.Contains(body, `"all_day": true`) {
		t.Fatalf("create from ICS: %d %s", code, body)
	}

	code, body, _ = h.get(t, eventsPath+"?start=2026-12-15&end=2027-01-01&tz=Europe/Paris", nil)
	if code != http.StatusOK || strings.Count(body, `"summary": "Standup"`) != 6 || !strings.Contains(body, "New Year") {
		t.Fatalf("read back: %d %s", code, body)
	}

	attendee := strings.Replace(ics, "SUMMARY:", "ATTENDEE:mailto:ana@example.com\r\nSUMMARY:", 1)

	for _, c := range []struct {
		name, method, path, contentType, body string
		status                                int
		code                                  string
	}{
		{"malformed JSON", http.MethodPost, "/v1/mail/drafts", "application/json", `{"from":`, http.StatusBadRequest, "bad_request"},
		{"unknown field", http.MethodPost, "/v1/mail/drafts", "application/json", `{"from":"` + h.env.Email + `","references":"<a@b>"}`, http.StatusBadRequest, "bad_request"},
		{"two objects", http.MethodPost, "/v1/mail/drafts", "application/json", draft + draft, http.StatusBadRequest, "bad_request"},
		{"foreign from", http.MethodPost, "/v1/mail/drafts", "application/json", `{"from":"x@elsewhere.test"}`, http.StatusBadRequest, "bad_request"},
		{"update unknown", http.MethodPut, "/v1/mail/drafts/Zm9vYmFyYmF6cXV4cXV1eA==", "application/json", draft, http.StatusNotFound, "not_found"},
		{"event malformed", http.MethodPost, eventsPath, "application/json", `[]`, http.StatusBadRequest, "bad_request"},
		{"event bad times", http.MethodPost, eventsPath, "application/json", `{"start":"soon"}`, http.StatusBadRequest, "bad_request"},
		{"event bad ICS", http.MethodPost, eventsPath, "text/calendar", "BEGIN:VCALENDAR", http.StatusBadRequest, "bad_request"},
		{"event attendees", http.MethodPost, eventsPath, "text/calendar", attendee, http.StatusBadRequest, "attendees_not_supported"},
		{"event media type", http.MethodPost, eventsPath, "text/plain", "hi", http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"event unknown calendar", http.MethodPost, "/v1/calendars/nope/events", "application/json", `{"start":"2026-12-15T10:00","end":"2026-12-15T11:00"}`, http.StatusNotFound, "not_found"},
		{"too large", http.MethodPost, "/v1/mail/drafts", "application/json", `{"text":"` + strings.Repeat("x", 5<<20) + `"}`, http.StatusRequestEntityTooLarge, "too_large"},
	} {
		code, body, _ := h.send(t, c.method, c.path, c.contentType, c.body)
		if code != c.status || errorCode(t, body) != c.code {
			t.Errorf("%s: %d %.300s", c.name, code, body)
		}
	}

	h.sess.Seal()

	for _, path := range []string{"/v1/mail/drafts", eventsPath} {
		if code, body, _ := h.send(t, http.MethodPost, path, "application/json", draft); code != http.StatusLocked || errorCode(t, body) != "sealed" {
			t.Errorf("sealed %s: %d %s", path, code, body)
		}
	}

	if sends := h.env.SendRequests(); len(sends) != 0 {
		t.Fatalf("send requests reached Proton: %v", sends)
	}

	if n := len(h.env.Writes.EventSyncs()); n != 2 {
		t.Fatalf("%d event syncs, want the 2 accepted ones", n)
	}
}
