package session_test

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

const draftID = "Zm9vYmFyYmF6cXV4cXV1eA=="

func TestWriteRoutes(t *testing.T) {
	for _, c := range []struct {
		method, path string
		ok           bool
	}{
		{http.MethodPost, "/mail/v4/messages", true},
		{http.MethodPut, "/mail/v4/messages/" + draftID, true},
		{http.MethodPut, "/calendar/v1/" + draftID + "/events/sync", true},
		{http.MethodPost, "/core/v4/labels", true},
		{http.MethodPut, "/core/v4/labels/" + draftID, true},
		{http.MethodDelete, "/core/v4/labels/" + draftID, true},
		{http.MethodPut, "/mail/v4/messages/label", true},
		{http.MethodPut, "/mail/v4/messages/unlabel", true},

		// Sending a draft is a POST to the draft's own path.
		{http.MethodPost, "/mail/v4/messages/" + draftID, false},
		{http.MethodPost, "/mail/v4/messages/" + draftID + "/send", false},
		{http.MethodPut, "/mail/v4/messages/read", false},
		{http.MethodPut, "/mail/v4/messages/unread", false},
		{http.MethodPut, "/mail/v4/messages/delete", false},
		{http.MethodPut, "/mail/v4/messages/move", false},
		{http.MethodPost, "/mail/v4/messages/label", false},
		{http.MethodPut, "/core/v4/labels/" + proton.TrashLabel, false},
		{http.MethodDelete, "/core/v4/labels/" + proton.InboxLabel, false},
		{http.MethodDelete, "/core/v4/labels", false},
		{http.MethodPut, "/core/v4/labels/" + draftID + "/x", false},
		{http.MethodDelete, "/mail/v4/messages/" + draftID, false},
		{http.MethodPut, "/mail/v4/messages/" + draftID + "/x", false},
		{http.MethodPost, "/calendar/v1/" + draftID + "/events/sync", false},
		{http.MethodPut, "/calendar/v1/" + draftID + "/events/" + draftID, false},
		{http.MethodGet, "/mail/v4/messages", false},
		{http.MethodPost, "/core/v4/keys", false},
	} {
		if got := session.WriteAllowed(c.method, c.path); got != c.ok {
			t.Errorf("%s %s: allowed=%v, want %v", c.method, c.path, got, c.ok)
		}
	}
}

func TestWriteGateAndSeal(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)

	off := newManager(t, env, openStore(t))
	if _, err := off.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if off.WritesEnabled() || off.Status().WritesEnabled {
		t.Fatal("writes on by default")
	}

	if _, err := off.CreateDraft(ctx, nil, proton.CreateDraftReq{}); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	if _, err := off.CreateCalendarEvent(ctx, draftID, "member", proton.CreateCalendarEventReq{}); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	if err := off.LabelMessages(ctx, []string{draftID}, proton.ArchiveLabel); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	if err := off.DeleteLabel(ctx, draftID); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	on, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
		AllowWrites:       true,
	}, openStore(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(on.Close)

	if _, err := on.CreateDraft(ctx, nil, proton.CreateDraftReq{}); !errors.Is(err, session.ErrLoggedOut) {
		t.Fatalf("logged out: %v", err)
	}

	if _, err := on.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if !on.Status().WritesEnabled {
		t.Fatal("status does not show writes enabled")
	}

	// A mailbox action dressed as a draft ID is not a draft route.
	if _, err := on.UpdateDraft(ctx, "read", nil, proton.UpdateDraftReq{}); err == nil {
		t.Fatal("PUT /mail/v4/messages/read was allowed")
	}

	// Label actions refuse system labels, which is what keeps them from
	// moving mail to Trash or Spam; Archive is the one exception, and only
	// as a destination.
	for _, id := range []string{proton.InboxLabel, proton.TrashLabel, proton.SpamLabel, proton.AllMailLabel, proton.StarredLabel} {
		if err := on.LabelMessages(ctx, []string{draftID}, id); !errors.Is(err, session.ErrSystemLabel) {
			t.Errorf("label with %s: %v", id, err)
		}
	}

	for _, id := range []string{proton.InboxLabel, proton.ArchiveLabel, proton.TrashLabel} {
		if err := on.UnlabelMessages(ctx, []string{draftID}, id); !errors.Is(err, session.ErrSystemLabel) {
			t.Errorf("unlabel %s: %v", id, err)
		}

		if err := on.DeleteLabel(ctx, id); !errors.Is(err, session.ErrSystemLabel) {
			t.Errorf("delete %s: %v", id, err)
		}

		if _, err := on.UpdateLabel(ctx, id, proton.UpdateLabelReq{Name: "x"}); !errors.Is(err, session.ErrSystemLabel) {
			t.Errorf("update %s: %v", id, err)
		}
	}

	for _, ids := range [][]string{nil, {"read"}, {draftID, "unread"}} {
		if err := on.LabelMessages(ctx, ids, proton.ArchiveLabel); !errors.Is(err, session.ErrInvalidID) {
			t.Errorf("label messages %v: %v", ids, err)
		}
	}

	if _, err := on.CreateLabel(ctx, proton.CreateLabelReq{Name: "x", Type: proton.LabelTypeFolder}); err == nil {
		t.Error("created a folder")
	}

	on.Seal()

	if _, err := on.CreateDraft(ctx, nil, proton.CreateDraftReq{}); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("sealed: %v", err)
	}

	if reqs := env.Mail.Requests(); len(reqs) != 0 {
		t.Fatalf("refused writes reached Proton: %v", reqs)
	}
}

// TestNoSendCall guards the rule that nothing in the service sends mail:
// no non-test code may call go-proton-api's send. The library copy under
// third_party keeps upstream's send call; nothing here may use it.
func TestNoSendCall(t *testing.T) {
	root := filepath.Join("..", "..")
	scanned := 0

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() && path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "third_party") {
			return filepath.SkipDir
		}

		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		src, err := os.ReadFile(path) //nolint:gosec // reads this module's own sources
		if err != nil {
			return err
		}

		scanned++

		for _, banned := range []string{"SendDraft", "SendPreferences", "/send"} {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s mentions %q", path, banned)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if scanned < 20 {
		t.Fatalf("scanned only %d files", scanned)
	}
}
