package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"

	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
)

func TestMailEndpoints(t *testing.T) {
	h := setup(t, open)

	code, body, _ := h.get(t, "/v1/mail/labels", nil)
	if code != http.StatusLocked || !strings.Contains(body, `"logged_out"`) {
		t.Fatalf("logged out: %d %s", code, body)
	}

	kr := h.env.AddressKeyRing(t)
	box := h.env.Mailbox(kr)

	id := box.AddMessage(t, protontest.MessageFixture{
		ConversationID: "thread-1",
		Subject:        "Quarterly report",
		From:           mail.Address{Name: "Ana", Address: "ana@example.com"},
		Time:           time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
		Unread:         true,
		Body:           "Numbers attached.",
		Attachments: []protontest.AttachmentFixture{
			{Name: "q4 report.csv", MIMEType: "text/csv", Data: []byte("a,b\n1,2\n")},
		},
	})
	box.AddMessage(t, protontest.MessageFixture{ConversationID: "thread-2", Subject: "Old", Time: time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)})

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	code, body, _ = h.get(t, "/v1/mail/labels", nil)
	if code != http.StatusOK || !strings.Contains(body, `"id": "`+proton.InboxLabel+`"`) || !strings.Contains(body, `"unread": 1`) {
		t.Fatalf("labels: %d %s", code, body)
	}

	code, body, _ = h.get(t, "/v1/mail/messages?label=inbox&after=2026-12-01&unread=true&page_size=10", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d %s", code, body)
	}

	var page mailpkg.MessagePage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatal(err)
	}

	if page.Total != 1 || len(page.Messages) != 1 || page.Messages[0].ID != id || page.PageSize != 10 {
		t.Fatalf("messages body: %s", body)
	}

	code, body, _ = h.get(t, "/v1/mail/messages/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("message: %d %s", code, body)
	}

	var msg mailpkg.Message
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatal(err)
	}

	if msg.Text != "Numbers attached." || msg.Verification != mailpkg.Unsigned || len(msg.Attachments) != 1 {
		t.Fatalf("message body: %s", body)
	}

	code, body, hdr := h.get(t, "/v1/mail/messages/"+id+"/attachments/"+msg.Attachments[0].ID, nil)
	if code != http.StatusOK || body != "a,b\n1,2\n" || hdr.Get("Content-Type") != "text/csv" ||
		hdr.Get("X-Signature-Verification") != "unsigned" || hdr.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(hdr.Get("Content-Disposition"), `filename="q4 report.csv"`) {
		t.Fatalf("attachment: %d %q %v", code, body, hdr)
	}

	code, body, _ = h.get(t, "/v1/mail/conversations?q=report", nil)
	if code != http.StatusOK || !strings.Contains(body, `"id": "thread-1"`) || strings.Contains(body, "thread-2") {
		t.Fatalf("conversations: %d %s", code, body)
	}

	code, body, _ = h.get(t, "/v1/mail/conversations/thread-1?bodies=true", nil)
	if code != http.StatusOK || !strings.Contains(body, `"text": "Numbers attached."`) {
		t.Fatalf("conversation: %d %s", code, body)
	}

	code, body, _ = h.get(t, "/v1/status", nil)
	if code != http.StatusOK || !strings.Contains(body, `"mail": "live`) {
		t.Fatalf("status: %d %s", code, body)
	}

	for path, want := range map[string]int{
		"/v1/mail/messages/nope":                               http.StatusNotFound,
		"/v1/mail/messages/" + id + "/attachments/nope":        http.StatusNotFound,
		"/v1/mail/conversations/nope":                          http.StatusNotFound,
		"/v1/mail/messages?page_size=1000":                     http.StatusBadRequest,
		"/v1/mail/messages?page=-1":                            http.StatusBadRequest,
		"/v1/mail/messages?unread=maybe":                       http.StatusBadRequest,
		"/v1/mail/messages?after=yesterday":                    http.StatusBadRequest,
		"/v1/mail/messages?after=2026-12-02&before=2026-12-01": http.StatusBadRequest,
		"/v1/mail/messages?tz=Nowhere/City":                    http.StatusBadRequest,
		"/v1/mail/conversations/thread-1?bodies=maybe":         http.StatusBadRequest,
	} {
		if code, body, _ := h.get(t, path, nil); code != want {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}

	for _, r := range h.env.Mail.Requests() {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("non-GET request to Proton: %s", r)
		}
	}

	h.sess.Seal()

	if code, body, _ := h.get(t, "/v1/mail/messages", nil); code != http.StatusLocked || !strings.Contains(body, `"sealed"`) {
		t.Fatalf("sealed: %d %s", code, body)
	}
}
