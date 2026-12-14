package mail_test

import (
	"bytes"
	"context"
	"errors"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

type fixture struct {
	env    *protontest.Env
	sess   *session.Manager
	svc    *mailpkg.Service
	box    *protontest.Mailbox
	addrKR *crypto.KeyRing
}

func setup(t *testing.T) *fixture {
	t.Helper()

	env := protontest.New(t)
	addrKR := env.AddressKeyRing(t)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if _, err := sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	return &fixture{env: env, sess: sess, svc: mailpkg.New(sess), box: env.Mailbox(addrKR), addrKR: addrKR}
}

func day(d int) time.Time { return time.Date(2026, 12, d, 9, 0, 0, 0, time.UTC) }

func outsiderKeyRing(t *testing.T) *crypto.KeyRing {
	t.Helper()

	key, err := crypto.GenerateKey("Outsider", "someone@elsewhere.test", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}

	kr, err := crypto.NewKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}

	return kr
}

func TestLabelsWithCounts(t *testing.T) {
	f := setup(t)

	folderID, err := f.env.Server.CreateLabel(f.env.UserID, "Receipts", "", proton.LabelTypeFolder)
	if err != nil {
		t.Fatal(err)
	}

	labelID, err := f.env.Server.CreateLabel(f.env.UserID, "Later", "", proton.LabelTypeLabel)
	if err != nil {
		t.Fatal(err)
	}

	f.box.AddMessage(t, protontest.MessageFixture{Subject: "a", Unread: true})
	f.box.AddMessage(t, protontest.MessageFixture{Subject: "b", LabelIDs: []string{folderID, labelID, proton.AllMailLabel}})

	labels, err := f.svc.Labels(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	byID := map[string]mailpkg.Label{}
	for _, l := range labels {
		byID[l.ID] = l
	}

	if l := byID[proton.InboxLabel]; l.Type != "system" || l.Total != 1 || l.Unread != 1 {
		t.Errorf("inbox: %+v", l)
	}

	if l := byID[folderID]; l.Type != "folder" || l.Name != "Receipts" || l.Total != 1 || l.Unread != 0 {
		t.Errorf("folder: %+v", l)
	}

	if l := byID[labelID]; l.Type != "label" || l.Name != "Later" || l.Total != 1 {
		t.Errorf("label: %+v", l)
	}

	if l := byID[proton.AllMailLabel]; l.Total != 2 || l.Unread != 1 {
		t.Errorf("all mail: %+v", l)
	}
}

func TestMessageQueries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	bob := mail.Address{Name: "Bob Builder", Address: "bob@example.com"}
	carol := mail.Address{Name: "Carol", Address: "carol@example.com"}

	f.box.AddMessage(t, protontest.MessageFixture{Subject: "Invoice 1", From: bob, Time: day(1), Unread: true})
	f.box.AddMessage(t, protontest.MessageFixture{Subject: "Lunch?", From: carol, Time: day(3)})
	f.box.AddMessage(t, protontest.MessageFixture{Subject: "Invoice 2", From: bob, Time: day(5)})
	f.box.AddMessage(t, protontest.MessageFixture{
		Subject: "Sent note", From: mail.Address{Address: f.env.Email}, To: []mail.Address{carol}, Time: day(6),
		LabelIDs: []string{proton.AllSentLabel, proton.SentLabel, proton.AllMailLabel}, Flags: proton.MessageFlagSent,
	})

	subjects := func(q mailpkg.Query) []string {
		t.Helper()

		page, err := f.svc.Messages(ctx, q)
		if err != nil {
			t.Fatal(err)
		}

		if page.Source != "proton" {
			t.Errorf("source %q", page.Source)
		}

		var out []string
		for _, m := range page.Messages {
			out = append(out, m.Subject)
		}

		return out
	}

	unread := true

	cases := []struct {
		name string
		q    mailpkg.Query
		want string
	}{
		{"inbox by name, newest first", mailpkg.Query{LabelID: "inbox"}, "Invoice 2,Lunch?,Invoice 1"},
		{"sent folder", mailpkg.Query{LabelID: "sent"}, "Sent note"},
		{"from", mailpkg.Query{From: "bob@"}, "Invoice 2,Invoice 1"},
		{"to", mailpkg.Query{To: "carol"}, "Sent note"},
		{"subject", mailpkg.Query{Subject: "invoice"}, "Invoice 2,Invoice 1"},
		{"date range", mailpkg.Query{After: day(2), Before: day(5)}, "Invoice 2,Lunch?"},
		{"unread", mailpkg.Query{Unread: &unread}, "Invoice 1"},
		{"keyword over metadata", mailpkg.Query{Text: "builder"}, "Invoice 2,Invoice 1"},
		{"page 1 of 2", mailpkg.Query{LabelID: "inbox", PageSize: 2, Page: 1}, "Invoice 1"},
	}

	for _, c := range cases {
		if got := strings.Join(subjects(c.q), ","); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}

	page, err := f.svc.Messages(ctx, mailpkg.Query{LabelID: "inbox", PageSize: 1000})
	if err != nil {
		t.Fatal(err)
	}

	if page.Total != 3 || page.PageSize != mailpkg.MaxPageSize {
		t.Errorf("total %d page size %d", page.Total, page.PageSize)
	}

	m := page.Messages[0]
	if m.From == nil || m.From.Address != "bob@example.com" || m.ConversationID == "" || m.Time != day(5) ||
		len(m.To) != 1 || m.To[0].Address != f.env.Email {
		t.Errorf("metadata: %+v", m)
	}
}

func TestReadMessageSignatures(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	otherEmail, otherKR := f.env.AddUser(t, "other")
	outsider := outsiderKeyRing(t)

	ids := map[string]string{
		"unsigned": f.box.AddMessage(t, protontest.MessageFixture{Subject: "plain", Body: "hello"}),
		"verified": f.box.AddMessage(t, protontest.MessageFixture{
			Subject: "from a Proton user", From: mail.Address{Address: otherEmail}, Body: "signed hello", SignedBy: otherKR,
		}),
		"unverified": f.box.AddMessage(t, protontest.MessageFixture{
			Subject: "from outside", From: mail.Address{Address: "someone@elsewhere.test"}, Body: "outside", SignedBy: outsider,
		}),
		"wrong key": f.box.AddMessage(t, protontest.MessageFixture{
			Subject: "claims Proton user", From: mail.Address{Address: otherEmail}, Body: "forged", SignedBy: outsider,
		}),
		"own": f.box.AddMessage(t, protontest.MessageFixture{
			Subject: "sent by me", From: mail.Address{Address: f.env.Email}, Body: "mine", SignedBy: f.addrKR,
			Flags: proton.MessageFlagSent, LabelIDs: []string{proton.AllSentLabel, proton.AllMailLabel},
		}),
	}

	want := map[string]mailpkg.Verification{
		"unsigned":   mailpkg.Unsigned,
		"verified":   mailpkg.Verified,
		"unverified": mailpkg.Unverified,
		"wrong key":  mailpkg.Unverified,
		"own":        mailpkg.Verified,
	}

	for name, id := range ids {
		msg, err := f.svc.Message(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if msg.Error != "" || msg.Text == "" || msg.Verification != want[name] {
			t.Errorf("%s: verification %q text %q error %q", name, msg.Verification, msg.Text, msg.Error)
		}
	}

	msg, err := f.svc.Message(ctx, ids["verified"])
	if err != nil {
		t.Fatal(err)
	}

	if msg.Text != "signed hello" || msg.MIMEType != "text/plain" || msg.Headers["Subject"][0] != "from a Proton user" ||
		msg.MessageID == "" || len(msg.Attachments) != 0 {
		t.Errorf("message: %+v", msg)
	}
}

func TestHTMLAndPGPMIMEBodies(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	htmlID := f.box.AddMessage(t, protontest.MessageFixture{
		MIMEType: "text/html",
		Body:     `<html><head><style>p{color:red}</style></head><body><p>Hi &amp; welcome</p><div>Line <b>two</b></div><script>x()</script></body></html>`,
	})

	msg, err := f.svc.Message(ctx, htmlID)
	if err != nil {
		t.Fatal(err)
	}

	if !msg.TextFromHTML || msg.Text != "Hi & welcome\nLine two" || !strings.Contains(msg.HTML, "<p>Hi &amp; welcome</p>") {
		t.Errorf("html: text %q from html %v", msg.Text, msg.TextFromHTML)
	}

	mimeBody := strings.ReplaceAll(`Content-Type: multipart/mixed; boundary="outer"

--outer
Content-Type: multipart/alternative; boundary="alt"

--alt
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Caf=E9 tomorrow
--alt
Content-Type: text/html; charset=utf-8

<p>Caf&eacute; tomorrow</p>
--alt--
--outer
Content-Type: application/pdf; name="menu.pdf"
Content-Disposition: attachment; filename="menu.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--outer--
`, "\n", "\r\n")

	mimeID := f.box.AddMessage(t, protontest.MessageFixture{MIMEType: "multipart/mixed", Body: mimeBody})

	msg, err = f.svc.Message(ctx, mimeID)
	if err != nil {
		t.Fatal(err)
	}

	if msg.Error != "" || strings.TrimSpace(msg.Text) != "Café tomorrow" || !strings.Contains(msg.HTML, "Caf&eacute;") {
		t.Errorf("pgp/mime: text %q html %q error %q", msg.Text, msg.HTML, msg.Error)
	}

	if len(msg.Attachments) != 1 || !msg.Attachments[0].Embedded || msg.Attachments[0].Name != "menu.pdf" ||
		msg.Attachments[0].Size != 9 || msg.Attachments[0].MIMEType != "application/pdf" {
		t.Errorf("embedded attachments: %+v", msg.Attachments)
	}
}

func TestAttachments(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	otherEmail, otherKR := f.env.AddUser(t, "other")
	data := []byte("%PDF-1.4 fixture")

	id := f.box.AddMessage(t, protontest.MessageFixture{
		Subject: "with files",
		From:    mail.Address{Address: otherEmail},
		Body:    "see attached",
		Attachments: []protontest.AttachmentFixture{
			{Name: "signed.pdf", MIMEType: "application/pdf", Data: data, SignedBy: otherKR},
			{Name: "tampered.pdf", MIMEType: "application/pdf", Data: data, SignedBy: otherKR, SignedData: []byte("other")},
			{Name: "plain.txt", MIMEType: "text/plain", Data: []byte("notes")},
			{Name: "outside.txt", MIMEType: "text/plain", Data: []byte("x"), SignedBy: outsiderKeyRing(t)},
		},
	})

	msg, err := f.svc.Message(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if len(msg.Attachments) != 4 || msg.Attachments[0].Name != "signed.pdf" || msg.Attachments[0].Size != int64(len(data)) ||
		msg.NumAttachments != 4 {
		t.Fatalf("attachments: %+v", msg.Attachments)
	}

	want := []mailpkg.Verification{mailpkg.Verified, mailpkg.Failed, mailpkg.Unsigned, mailpkg.Unverified}

	for i, a := range msg.Attachments {
		got, err := f.svc.Attachment(ctx, id, a.ID)
		if err != nil {
			t.Fatalf("%s: %v", a.Name, err)
		}

		if got.Verification != want[i] || got.Name != a.Name {
			t.Errorf("%s: verification %q", a.Name, got.Verification)
		}

		if i == 0 && !bytes.Equal(got.Data, data) {
			t.Errorf("data %q", got.Data)
		}
	}

	if _, err := f.svc.Attachment(ctx, id, "nope"); !errors.Is(err, mailpkg.ErrNotFound) {
		t.Errorf("unknown attachment: %v", err)
	}
}

func TestConversations(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	bob := mail.Address{Name: "Bob", Address: "bob@example.com"}

	f.box.AddMessage(t, protontest.MessageFixture{ConversationID: "thread-1", Subject: "Plan", From: bob, Time: day(1), Body: "first"})
	f.box.AddMessage(t, protontest.MessageFixture{
		ConversationID: "thread-1", Subject: "Re: Plan", From: mail.Address{Address: f.env.Email}, To: []mail.Address{bob},
		Time: day(2), Body: "second", Flags: proton.MessageFlagSent, LabelIDs: []string{proton.AllSentLabel, proton.AllMailLabel},
	})
	f.box.AddMessage(t, protontest.MessageFixture{ConversationID: "thread-1", Subject: "Re: Plan", From: bob, Time: day(3), Body: "third", Unread: true})
	f.box.AddMessage(t, protontest.MessageFixture{ConversationID: "thread-2", Subject: "Other", Time: day(2)})

	page, err := f.svc.Conversations(ctx, mailpkg.Query{LabelID: "inbox"})
	if err != nil {
		t.Fatal(err)
	}

	if page.Total != 2 || len(page.Conversations) != 2 || page.Conversations[0].ID != "thread-1" {
		t.Fatalf("conversations: %+v", page)
	}

	c := page.Conversations[0]
	if c.NumMessages != 3 || c.NumUnread != 1 || c.Subject != "Plan" || c.Time != day(3) || len(c.Senders) != 2 {
		t.Errorf("conversation: %+v", c)
	}

	th, err := f.svc.Conversation(ctx, "thread-1", false)
	if err != nil {
		t.Fatal(err)
	}

	if len(th.Messages) != 3 || th.Messages[0].Time != day(1) || th.Messages[0].Text != "" || th.Messages[0].Verification != "" {
		t.Fatalf("thread without bodies: %+v", th.Messages)
	}

	th, err = f.svc.Conversation(ctx, "thread-1", true)
	if err != nil {
		t.Fatal(err)
	}

	var bodies []string
	for _, m := range th.Messages {
		bodies = append(bodies, m.Text)
	}

	if strings.Join(bodies, ",") != "first,second,third" || th.Truncated {
		t.Errorf("thread bodies: %v", bodies)
	}

	if _, err := f.svc.Conversation(ctx, "nope", false); !errors.Is(err, mailpkg.ErrNotFound) {
		t.Errorf("unknown conversation: %v", err)
	}
}

func TestReadingNeverWrites(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	id := f.box.AddMessage(t, protontest.MessageFixture{
		ConversationID: "t", Unread: true, Body: "x",
		Attachments: []protontest.AttachmentFixture{{Name: "a.txt", MIMEType: "text/plain", Data: []byte("a")}},
	})

	if _, err := f.svc.Messages(ctx, mailpkg.Query{}); err != nil {
		t.Fatal(err)
	}

	msg, err := f.svc.Message(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.svc.Attachment(ctx, id, msg.Attachments[0].ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.svc.Conversation(ctx, "t", true); err != nil {
		t.Fatal(err)
	}

	reqs := f.env.Mail.Requests()
	if len(reqs) == 0 {
		t.Fatal("no mail requests seen")
	}

	for _, r := range reqs {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("non-GET request: %s", r)
		}
	}

	after, err := f.svc.Message(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if !after.Unread {
		t.Error("reading marked the message read")
	}
}

func TestUnknownMessage(t *testing.T) {
	f := setup(t)

	if _, err := f.svc.Message(context.Background(), "nope"); !errors.Is(err, mailpkg.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestSealed(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	f.sess.Seal()

	if _, err := f.svc.Messages(ctx, mailpkg.Query{}); !errors.Is(err, session.ErrSealed) {
		t.Errorf("Messages: %v", err)
	}

	if _, err := f.svc.Labels(ctx); !errors.Is(err, session.ErrSealed) {
		t.Errorf("Labels: %v", err)
	}

	var out any
	if err := f.sess.Get(ctx, "/mail/v4/messages", nil, &out); !errors.Is(err, session.ErrSealed) {
		t.Errorf("Get: %v", err)
	}
}

func TestExpiredAccessTokenDuringMailRead(t *testing.T) {
	f := setup(t)

	id := f.box.AddMessage(t, protontest.MessageFixture{Body: "still readable"})

	f.env.Server.SetAuthLife(time.Second)
	time.Sleep(1500 * time.Millisecond)

	msg, err := f.svc.Message(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}

	if msg.Text != "still readable" {
		t.Fatalf("text %q", msg.Text)
	}

	// The first try was refused with 401, the retry used the refreshed token.
	tries := 0
	for _, r := range f.env.Mail.Requests() {
		if r == "GET /mail/v4/messages/"+id {
			tries++
		}
	}

	if tries != 2 {
		t.Fatalf("message fetched %d times: %v", tries, f.env.Mail.Requests())
	}
}
