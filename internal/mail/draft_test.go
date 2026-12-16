package mail_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"

	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

// setupWrites logs in with writes allowed. extra addresses are created
// first: "alias" can send, "nosend" cannot.
func setupWrites(t *testing.T, allow bool) (*fixture, map[string]string) {
	t.Helper()

	env := protontest.New(t)
	addrKR := env.AddressKeyRing(t)

	addrs := map[string]string{"main": env.Email}

	for name, send := range map[string]bool{"alias": true, "nosend": false} {
		email := name + "@" + env.Server.GetDomain()
		if _, err := env.Server.CreateAddress(env.UserID, email, env.Password, send); err != nil {
			t.Fatal(err)
		}

		addrs[name] = email
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
		AllowWrites:       allow,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if _, err := sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	f := &fixture{env: env, sess: sess, svc: mailpkg.New(sess).WithWriter(sess), box: env.Mailbox(addrKR), addrKR: addrKR}

	t.Cleanup(func() {
		if sends := env.SendRequests(); len(sends) != 0 {
			t.Errorf("send requests reached Proton: %v", sends)
		}
	})

	return f, addrs
}

// msgID is a msg-id as Proton stores it, without angle brackets: at least
// 128 random bits (22 base64url characters) at a domain.
var msgID = regexp.MustCompile(`^[A-Za-z0-9_-]{22,}@([a-z0-9-]+(\.[a-z0-9-]+)*)$`)

// checkMessageID fails unless id is a well-formed msg-id at email's domain.
func checkMessageID(t *testing.T, id, email string) {
	t.Helper()

	m := msgID.FindStringSubmatch(id)
	if _, domain, _ := strings.Cut(email, "@"); m == nil || m[1] != strings.ToLower(domain) {
		t.Fatalf("message_id %q is not a msg-id at %s", id, email)
	}
}

// draftBody returns the JSON body of a recorded draft write.
func draftBody(t *testing.T, req string) map[string]any {
	t.Helper()

	var body struct{ Message map[string]any }
	if err := json.Unmarshal([]byte(strings.SplitN(req, " ", 3)[2]), &body); err != nil {
		t.Fatal(err)
	}

	return body.Message
}

func TestDraftCreateAndUpdateRoundTrip(t *testing.T) {
	ctx := context.Background()
	f, addrs := setupWrites(t, true)

	text := "Hi Ana,\n\nThe numbers are in.  \nTalk soon\n"

	msg, err := f.svc.CreateDraft(ctx, mailpkg.Draft{
		From:    addrs["main"],
		To:      []mailpkg.Address{{Name: "Ana", Address: "ana@example.com"}, {Address: "bo@example.com"}},
		BCC:     []mailpkg.Address{{Address: "archive@example.com"}},
		Subject: "Q4 numbers",
		Text:    text,
	})
	if err != nil {
		t.Fatal(err)
	}

	if msg.Error != "" || !msg.Draft || msg.Sent || msg.Subject != "Q4 numbers" || msg.From.Address != addrs["main"] ||
		len(msg.To) != 2 || msg.To[0].Name != "Ana" || len(msg.BCC) != 1 || msg.MIMEType != "text/plain" {
		t.Fatalf("draft: %+v", msg)
	}

	// Trailing spaces are stripped before encrypting, as the web client does.
	if want := strings.Replace(text, "in.  \n", "in.\n", 1); strings.ReplaceAll(msg.Text, "\r\n", "\n") != want {
		t.Fatalf("text %q, want %q", msg.Text, want)
	}

	if msg.Verification != mailpkg.Verified {
		t.Fatalf("verification %s", msg.Verification)
	}

	checkMessageID(t, msg.MessageID, addrs["main"])

	if got := msg.Headers["Message-Id"]; len(got) != 1 || got[0] != "<"+msg.MessageID+">" {
		t.Fatalf("Message-Id header %v, want <%s>", got, msg.MessageID)
	}

	reqs := f.env.Writes.Drafts()
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "POST /mail/v4/messages {") {
		t.Fatalf("draft requests: %v", reqs)
	}

	var sent struct {
		Message  map[string]any
		ParentID *string
		Action   *int
	}

	if err := json.Unmarshal([]byte(strings.SplitN(reqs[0], " ", 3)[2]), &sent); err != nil {
		t.Fatal(err)
	}

	// A new draft has no parent and no Action.
	if sent.ParentID != nil || sent.Action != nil || sent.Message["AddressID"] != f.env.AddrID || sent.Message["ExternalID"] != msg.MessageID ||
		!strings.HasPrefix(sent.Message["Body"].(string), "-----BEGIN PGP MESSAGE-----") {
		t.Fatalf("create payload: %s", reqs[0])
	}

	if strings.Contains(reqs[0], "numbers are in") {
		t.Fatal("the body went to Proton in the clear")
	}

	upd, err := f.svc.UpdateDraft(ctx, msg.ID, mailpkg.Draft{
		From:    addrs["alias"],
		To:      []mailpkg.Address{{Address: "ana@example.com"}},
		CC:      []mailpkg.Address{{Address: "cy@example.com"}},
		Subject: "Q4 numbers (final)",
		HTML:    "<p>Final <b>numbers</b>.</p>",
	})
	if err != nil {
		t.Fatal(err)
	}

	if upd.ID != msg.ID || upd.From.Address != addrs["alias"] || upd.Subject != "Q4 numbers (final)" || len(upd.CC) != 1 ||
		upd.MIMEType != "text/html" || upd.HTML != "<p>Final <b>numbers</b>.</p>" || upd.Verification != mailpkg.Verified {
		t.Fatalf("updated: %+v", upd)
	}

	// The update sends the draft's Message-ID back unchanged, even with a
	// new sender.
	if reqs = f.env.Writes.Drafts(); len(reqs) != 2 || draftBody(t, reqs[1])["ExternalID"] != msg.MessageID || upd.MessageID != msg.MessageID {
		t.Fatalf("update kept message_id %q, sent %v; want %q", upd.MessageID, reqs, msg.MessageID)
	}

	// The draft reads the same through the plain read path.
	again, err := f.svc.Message(ctx, msg.ID)
	if err != nil || again.Verification != mailpkg.Verified || again.HTML != upd.HTML || again.MessageID != msg.MessageID {
		t.Fatalf("read back: %+v %v", again, err)
	}

	for _, r := range f.env.Mail.Requests() {
		method, _, _ := strings.Cut(r, " ")
		if method != http.MethodGet && r != "POST /mail/v4/messages" && !strings.HasPrefix(r, "PUT /mail/v4/messages/"+msg.ID) {
			t.Errorf("unexpected write: %s", r)
		}
	}
}

func TestDraftReply(t *testing.T) {
	ctx := context.Background()
	f, addrs := setupWrites(t, true)

	parent := f.box.AddMessage(t, protontest.MessageFixture{Subject: "Lunch?", Body: "Friday?"})

	parentMsg, err := f.svc.Message(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}

	msg, err := f.svc.CreateDraft(ctx, mailpkg.Draft{
		From: addrs["main"], To: []mailpkg.Address{{Address: "sender@example.com"}},
		Subject: "Re: Lunch?", Text: "Yes.", ParentID: parent,
	})
	if err != nil || msg.Error != "" {
		t.Fatalf("reply: %+v %v", msg, err)
	}

	reqs := f.env.Writes.Drafts()
	if !strings.Contains(reqs[0], `"ParentID":"`+parent+`"`) || !strings.Contains(reqs[0], `"Action":0`) {
		t.Fatalf("reply payload: %s", reqs[0])
	}

	// The reply has a Message-ID of its own and is threaded on its parent's.
	checkMessageID(t, msg.MessageID, addrs["main"])

	ref := "<" + parentMsg.MessageID + ">"
	if msg.MessageID == parentMsg.MessageID || draftBody(t, reqs[0])["ExternalID"] != msg.MessageID ||
		len(msg.Headers["In-Reply-To"]) != 1 || msg.Headers["In-Reply-To"][0] != ref ||
		len(msg.Headers["References"]) != 1 || msg.Headers["References"][0] != ref {
		t.Fatalf("reply threading: message_id %q, headers %v; parent %q", msg.MessageID, msg.Headers, parentMsg.MessageID)
	}

	if _, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: addrs["main"], ParentID: parent, Action: "forward"}); err != nil {
		t.Fatal(err)
	}

	if reqs = f.env.Writes.Drafts(); !strings.Contains(reqs[1], `"Action":2`) {
		t.Fatalf("forward payload: %s", reqs[1])
	}

	for _, d := range []mailpkg.Draft{
		{From: addrs["main"], ParentID: "no-such-message"},
		{From: addrs["main"], ParentID: parent, Action: "bounce"},
		{From: addrs["main"], Action: "reply"},
	} {
		if _, err := f.svc.CreateDraft(ctx, d); !errors.Is(err, mailpkg.ErrInvalidDraft) {
			t.Errorf("%+v: %v", d, err)
		}
	}

	// A parent belongs to the draft's creation only.
	if _, err := f.svc.UpdateDraft(ctx, msg.ID, mailpkg.Draft{From: addrs["main"], ParentID: parent}); !errors.Is(err, mailpkg.ErrInvalidDraft) {
		t.Errorf("update with parent: %v", err)
	}

	if n := len(f.env.Writes.Drafts()); n != 2 {
		t.Fatalf("refused drafts reached Proton: %d writes", n)
	}
}

func TestDraftChecks(t *testing.T) {
	ctx := context.Background()
	f, addrs := setupWrites(t, true)

	for name, d := range map[string]mailpkg.Draft{
		"no from":       {Text: "x"},
		"foreign from":  {From: "someone@elsewhere.test", Text: "x"},
		"cannot send":   {From: addrs["nosend"], Text: "x"},
		"both bodies":   {From: addrs["main"], Text: "x", HTML: "<p>x</p>"},
		"bad recipient": {From: addrs["main"], To: []mailpkg.Address{{Address: "not an address"}}},
		"named address": {From: addrs["main"], To: []mailpkg.Address{{Address: "Ana <ana@example.com>"}}},
		"subject break": {From: addrs["main"], Subject: "a\r\nBcc: x@example.com"},
	} {
		if _, err := f.svc.CreateDraft(ctx, d); !errors.Is(err, mailpkg.ErrInvalidDraft) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if n := len(f.env.Writes.Drafts()); n != 0 {
		t.Fatalf("refused drafts reached Proton: %d", n)
	}

	// From matches the account's addresses whatever the case.
	if _, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: strings.ToUpper(addrs["alias"])}); err != nil {
		t.Fatalf("alias: %v", err)
	}

	received := f.box.AddMessage(t, protontest.MessageFixture{ID: "cmVjZWl2ZWQtbWVzc2FnZS0x", Subject: "Hello", Body: "Hi"})

	if _, err := f.svc.UpdateDraft(ctx, received, mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, mailpkg.ErrNotDraft) {
		t.Errorf("update received: %v", err)
	}

	if _, err := f.svc.UpdateDraft(ctx, "Zm9vYmFyYmF6cXV4cXV1eA==", mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, mailpkg.ErrNotFound) {
		t.Errorf("update unknown: %v", err)
	}

	if _, err := f.svc.UpdateDraft(ctx, "read", mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, mailpkg.ErrNotFound) {
		t.Errorf("update a non-ID: %v", err)
	}
}

func TestDraftGates(t *testing.T) {
	ctx := context.Background()
	f, addrs := setupWrites(t, false)

	if _, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("writes off: %v", err)
	}

	if _, err := mailpkg.New(f.sess).CreateDraft(ctx, mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, session.ErrWritesDisabled) {
		t.Fatalf("no writer: %v", err)
	}

	f.sess.Seal()

	if _, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: addrs["main"]}); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("sealed: %v", err)
	}

	for _, r := range f.env.Mail.Requests() {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("write with writes off: %s", r)
		}
	}
}

func TestDraftMessageIDs(t *testing.T) {
	ctx := context.Background()
	f, addrs := setupWrites(t, true)

	seen := map[string]bool{}

	for _, from := range []string{addrs["main"], addrs["main"], strings.ToUpper(addrs["alias"])} {
		msg, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: from, Subject: "Same draft", Text: "Same body"})
		if err != nil || msg.Error != "" {
			t.Fatalf("create: %+v %v", msg, err)
		}

		checkMessageID(t, msg.MessageID, from)

		if seen[msg.MessageID] {
			t.Fatalf("message_id %q given twice", msg.MessageID)
		}

		seen[msg.MessageID] = true
	}

	// Repeated updates keep the id.
	created, err := f.svc.CreateDraft(ctx, mailpkg.Draft{From: addrs["main"], Text: "v1"})
	if err != nil {
		t.Fatal(err)
	}

	for _, text := range []string{"v2", "v3"} {
		upd, err := f.svc.UpdateDraft(ctx, created.ID, mailpkg.Draft{From: addrs["main"], Text: text})
		if err != nil || upd.Text != text || upd.MessageID != created.MessageID {
			t.Fatalf("update %s: %+v %v; want message_id %q", text, upd, err, created.MessageID)
		}
	}

	for _, c := range []struct{ email, domain string }{
		{"me@Example.ORG", "example.org"},
		{"no-at-sign", "proton-local-api"},
		{"me@", "proton-local-api"},
		{"me@bad..domain", "proton-local-api"},
		{"me@[192.0.2.1]", "proton-local-api"},
	} {
		if id := mailpkg.NewMessageID(c.email); !strings.HasSuffix(id, "@"+c.domain) || !msgID.MatchString(id) {
			t.Errorf("%s: %q, want a msg-id at %s", c.email, id, c.domain)
		}
	}
}
