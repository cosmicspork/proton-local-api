package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/go-proton-api"

	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
)

func TestLabelEndpoints(t *testing.T) {
	h := setupWith(t, open, true)

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	msgID := h.env.Mailbox(h.env.AddressKeyRing(t)).AddMessage(t, protontest.MessageFixture{ID: "UmVjZWlwdE1lc3NhZ2UxMjM0NQ==", Subject: "Receipt"})

	folderID, err := h.env.Server.CreateLabel(h.env.UserID, "Receipts", "", proton.LabelTypeFolder)
	if err != nil {
		t.Fatal(err)
	}

	labelIDs := func() []string {
		t.Helper()

		code, body, _ := h.get(t, "/v1/mail/messages/"+msgID, nil)
		if code != http.StatusOK {
			t.Fatalf("read message: %d %s", code, body)
		}

		var m mailpkg.Message
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}

		return m.LabelIDs
	}

	code, body, _ := h.send(t, http.MethodPost, "/v1/mail/labels", "application/json", `{"name":" ledger-done "}`)
	if code != http.StatusCreated {
		t.Fatalf("create label: %d %s", code, body)
	}

	var label mailpkg.Label
	if err := json.Unmarshal([]byte(body), &label); err != nil {
		t.Fatal(err)
	}

	if label.ID == "" || label.Name != "ledger-done" || label.Type != "label" {
		t.Fatalf("created: %s", body)
	}

	if defs := h.env.Writes.LabelDefs(); len(defs) != 1 || !strings.Contains(defs[0], `"Name":"ledger-done","Color":"#8080FF","Type":1`) {
		t.Fatalf("create sent: %v", defs)
	}

	if _, body, _ := h.get(t, "/v1/mail/labels", nil); !strings.Contains(body, `"name": "ledger-done"`) {
		t.Fatalf("label not listed: %s", body)
	}

	// A change keeps what it leaves out.
	code, body, _ = h.send(t, http.MethodPut, "/v1/mail/labels/"+label.ID, "application/json", `{"color":"#aa3300"}`)
	if code != http.StatusOK || !strings.Contains(body, `"name": "ledger-done"`) {
		t.Fatalf("recolour: %d %s", code, body)
	}

	if defs := h.env.Writes.LabelDefs(); len(defs) != 2 || !strings.Contains(defs[1], `{"Name":"ledger-done","Color":"#AA3300"}`) {
		t.Fatalf("update sent: %v", defs)
	}

	labelPath := "/v1/mail/messages/" + msgID + "/labels/" + label.ID

	// Applying twice is the same as once.
	for range 2 {
		if code, body, _ := h.send(t, http.MethodPut, labelPath, "", ""); code != http.StatusNoContent {
			t.Fatalf("apply: %d %s", code, body)
		}
	}

	if ids := labelIDs(); !slices.Contains(ids, label.ID) || !slices.Contains(ids, proton.InboxLabel) {
		t.Fatalf("after apply: %v", ids)
	}

	if code, body, _ := h.send(t, http.MethodDelete, labelPath, "", ""); code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", code, body)
	}

	if ids := labelIDs(); slices.Contains(ids, label.ID) {
		t.Fatalf("after remove: %v", ids)
	}

	if code, body, _ := h.send(t, http.MethodPut, labelPath, "", ""); code != http.StatusNoContent {
		t.Fatalf("apply again: %d %s", code, body)
	}

	if code, body, _ := h.send(t, http.MethodPost, "/v1/mail/messages/"+msgID+"/archive", "", ""); code != http.StatusNoContent {
		t.Fatalf("archive: %d %s", code, body)
	}

	// Archive moves the message out of Inbox and keeps its labels.
	if ids := labelIDs(); !slices.Contains(ids, proton.ArchiveLabel) || slices.Contains(ids, proton.InboxLabel) || !slices.Contains(ids, label.ID) {
		t.Fatalf("after archive: %v", ids)
	}

	otherMsg := "Zm9vYmFyYmF6cXV4cXV1eA=="

	for _, c := range []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"apply Trash", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + proton.TrashLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"apply Spam", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + proton.SpamLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"apply Inbox", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + proton.InboxLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"apply Archive", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + proton.ArchiveLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"apply folder", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + folderID, "", http.StatusBadRequest, "not_a_user_label"},
		{"remove Archive", http.MethodDelete, "/v1/mail/messages/" + msgID + "/labels/" + proton.ArchiveLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"rename Inbox", http.MethodPut, "/v1/mail/labels/" + proton.InboxLabel, `{"name":"x"}`, http.StatusBadRequest, "not_a_user_label"},
		{"rename folder", http.MethodPut, "/v1/mail/labels/" + folderID, `{"name":"x"}`, http.StatusBadRequest, "not_a_user_label"},
		{"delete Trash", http.MethodDelete, "/v1/mail/labels/" + proton.TrashLabel, "", http.StatusBadRequest, "not_a_user_label"},
		{"delete folder", http.MethodDelete, "/v1/mail/labels/" + folderID, "", http.StatusBadRequest, "not_a_user_label"},
		{"unknown label", http.MethodPut, "/v1/mail/messages/" + msgID + "/labels/" + otherMsg, "", http.StatusNotFound, "not_found"},
		{"rename unknown", http.MethodPut, "/v1/mail/labels/" + otherMsg, `{"name":"x"}`, http.StatusNotFound, "not_found"},
		{"no name", http.MethodPost, "/v1/mail/labels", `{"name":"  "}`, http.StatusBadRequest, "bad_request"},
		{"bad colour", http.MethodPost, "/v1/mail/labels", `{"name":"x","color":"red"}`, http.StatusBadRequest, "bad_request"},
		{"long name", http.MethodPost, "/v1/mail/labels", `{"name":"` + strings.Repeat("x", 101) + `"}`, http.StatusBadRequest, "bad_request"},
		{"unknown field", http.MethodPost, "/v1/mail/labels", `{"name":"x","type":3}`, http.StatusBadRequest, "bad_request"},
		{"rename to empty", http.MethodPut, "/v1/mail/labels/" + label.ID, `{"name":""}`, http.StatusBadRequest, "bad_request"},
		{"archive mailbox action", http.MethodPost, "/v1/mail/messages/read/archive", "", http.StatusBadRequest, "bad_request"},
		{"archive unknown", http.MethodPost, "/v1/mail/messages/" + otherMsg + "/archive", "", http.StatusUnprocessableEntity, "refused"},
	} {
		code, body, _ := h.send(t, c.method, c.path, "application/json", c.body)
		if code != c.status || errorCode(t, body) != c.code {
			t.Errorf("%s: %d %.300s", c.name, code, body)
		}
	}

	// Only the five accepted actions and the unknown message reached Proton,
	// and none of them named a system label but Archive.
	actions := h.env.Writes.Labels()
	if len(actions) != 6 {
		t.Fatalf("label actions: %v", actions)
	}

	for _, a := range actions {
		for _, id := range []string{proton.InboxLabel, proton.TrashLabel, proton.SpamLabel} {
			if strings.Contains(a, `"LabelID":"`+id+`"`) {
				t.Errorf("system label %s reached Proton: %s", id, a)
			}
		}
	}

	if code, body, _ := h.send(t, http.MethodDelete, "/v1/mail/labels/"+label.ID, "", ""); code != http.StatusNoContent {
		t.Fatalf("delete label: %d %s", code, body)
	}

	if _, body, _ := h.get(t, "/v1/mail/labels", nil); strings.Contains(body, "ledger-done") {
		t.Fatalf("deleted label still listed: %s", body)
	}

	h.sess.Seal()

	if code, body, _ := h.send(t, http.MethodPost, "/v1/mail/messages/"+msgID+"/archive", "", ""); code != http.StatusLocked || errorCode(t, body) != "sealed" {
		t.Fatalf("sealed: %d %s", code, body)
	}

	if sends := h.env.SendRequests(); len(sends) != 0 {
		t.Fatalf("send requests reached Proton: %v", sends)
	}
}
