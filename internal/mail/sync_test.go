package mail_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/index"
	mailpkg "github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

type syncFixture struct {
	env      *protontest.Env
	box      *protontest.Mailbox
	opts     mailpkg.SyncOptions
	stateDir string
	cacheDir string

	sess *session.Manager
	svc  *mailpkg.Service
	sync *mailpkg.Sync
	loop *eventloop.Loop
	// live answers queries through Proton's filters only, for comparison.
	live *mailpkg.Service
}

// setupMailSync logs in with the mail component on the event loop. Messages
// are added by fill before the login, so the backfill finds them.
func setupMailSync(t *testing.T, opts mailpkg.SyncOptions, fill func(*protontest.Env, *protontest.Mailbox)) *syncFixture {
	t.Helper()

	env := protontest.New(t)
	f := &syncFixture{env: env, box: env.Mailbox(env.AddressKeyRing(t)), opts: opts, stateDir: t.TempDir()}

	if fill != nil {
		fill(env, f.box)
	}

	f.start(t)

	if _, err := f.sess.Login(context.Background(), env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	return f
}

// start builds the session, mail service, mail sync and event loop on the
// fixture's state directory, as the service does at startup.
func (f *syncFixture) start(t *testing.T) {
	t.Helper()

	st, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		HostURL:           f.env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	f.sess, f.cacheDir = sess, st.CacheDir()
	f.svc, f.live = mailpkg.New(sess), mailpkg.New(sess)
	f.sync = mailpkg.NewSync(sess, f.opts)
	f.svc.UseSync(f.sync)
	f.loop = eventloop.New(sess, f.cacheDir, nil, f.sync)
	t.Cleanup(f.loop.Close)
}

// restart closes everything and starts again on the same state, then
// unseals.
func (f *syncFixture) restart(t *testing.T) {
	t.Helper()

	f.sess.Seal()
	f.loop.Close()
	f.sess.Close()
	f.start(t)

	ctx := context.Background()
	if err := f.sess.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if err := f.sess.Unseal(ctx, f.env.Password); err != nil {
		t.Fatal(err)
	}
}

func (f *syncFixture) status() mailpkg.SyncStatus {
	return f.sync.SyncStatus().(mailpkg.SyncStatus)
}

func (f *syncFixture) awaitReady(t *testing.T) mailpkg.SyncStatus {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for {
		st := f.status()
		if st.State == "ready" {
			return st
		}

		if time.Now().After(deadline) {
			t.Fatalf("backfill not ready: %+v", st)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func (f *syncFixture) syncNow(t *testing.T) {
	t.Helper()

	if err := f.loop.Sync(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func (f *syncFixture) search(t *testing.T, svc *mailpkg.Service, q mailpkg.Query) *mailpkg.MessagePage {
	t.Helper()

	page, err := svc.Messages(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}

	return page
}

func (f *syncFixture) pageRequests() []string {
	var out []string

	for _, r := range f.env.Mail.Requests() {
		if strings.HasPrefix(r, "GET /mail/v4/messages?") && strings.Contains(r, "PageSize="+fmt.Sprint(cmpOr(f.opts.PageSize, mailpkg.BackfillPageSize))+"&") {
			out = append(out, r)
		}
	}

	return out
}

func cmpOr(a, b int) int {
	if a != 0 {
		return a
	}

	return b
}

func endID(req string) string {
	u, err := url.Parse(strings.TrimPrefix(req, "GET "))
	if err != nil {
		return ""
	}

	return u.Query().Get("EndID")
}

func subjectsOf(page *mailpkg.MessagePage) string {
	var out []string
	for _, m := range page.Messages {
		out = append(out, m.Subject)
	}

	return strings.Join(out, ",")
}

// addNumbered adds n messages, "Message 1" (oldest) to "Message n", one a
// day, and returns their IDs oldest first.
func addNumbered(t *testing.T, box *protontest.Mailbox, n int) []string {
	t.Helper()

	ids := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		ids = append(ids, box.AddMessage(t, protontest.MessageFixture{Subject: fmt.Sprintf("Message %d", i), Time: day(i), Body: "body"}))
	}

	return ids
}

var fast = mailpkg.SyncOptions{PageSize: 3, Interval: time.Millisecond}

func TestBackfillFillsIndex(t *testing.T) {
	var ids []string

	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { ids = addNumbered(t, box, 8) })

	st := f.awaitReady(t)
	if st.Indexed != 8 || st.Total != 8 || st.Search != "index" || st.LastSync == nil {
		t.Fatalf("status: %+v", st)
	}

	if s := st.Summary(); !strings.HasPrefix(s, "ready, 8 messages, last sync ") {
		t.Fatalf("summary: %q", s)
	}

	// Newest first, the cursor's message again first on every page after
	// the first: 8 messages, 3 a page, take 4 pages.
	reqs := f.pageRequests()
	if len(reqs) != 4 || endID(reqs[0]) != "" || endID(reqs[1]) != ids[5] || endID(reqs[2]) != ids[3] || endID(reqs[3]) != ids[1] {
		t.Fatalf("pages: %v", reqs)
	}

	for _, r := range reqs {
		if !strings.Contains(r, "Sort=Time") || !strings.Contains(r, "Desc=1") || !strings.Contains(r, "Page=0") {
			t.Fatalf("page query: %s", r)
		}
	}

	for _, r := range f.env.Mail.Requests() {
		if strings.HasPrefix(r, "GET /mail/v4/messages/") && !strings.HasPrefix(r, "GET /mail/v4/messages/count") {
			t.Fatalf("backfill fetched a message itself: %s", r)
		}

		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("backfill wrote: %s", r)
		}
	}

	page := f.search(t, f.svc, mailpkg.Query{LabelID: "inbox", PageSize: 5})
	if page.Source != "index" || page.Total != 8 || subjectsOf(page) != "Message 8,Message 7,Message 6,Message 5,Message 4" {
		t.Fatalf("index search: %+v", page)
	}
}

func TestStalePageIsAskedAgain(t *testing.T) {
	f := setupMailSync(t, fast, func(env *protontest.Env, box *protontest.Mailbox) {
		addNumbered(t, box, 4)
		env.Mail.SetStale(2)
	})

	if st := f.awaitReady(t); st.Indexed != 4 {
		t.Fatalf("status: %+v", st)
	}

	reqs := f.pageRequests()
	if len(reqs) != 4 || endID(reqs[0]) != "" || endID(reqs[1]) != "" || endID(reqs[2]) != "" || endID(reqs[3]) == "" {
		t.Fatalf("stale pages not asked again: %v", reqs)
	}
}

func TestQueriesGoToProtonUntilBackfillCompletes(t *testing.T) {
	release := make(chan struct{})

	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { addNumbered(t, box, 8) })

	var once sync.Once

	f.env.Mail.SetListHook(func(q url.Values) {
		if q.Get("EndID") != "" {
			once.Do(func() { <-release })
		}
	})
	defer close(release)

	deadline := time.Now().Add(10 * time.Second)
	for f.status().Indexed < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("first page not stored: %+v", f.status())
		}

		time.Sleep(5 * time.Millisecond)
	}

	st := f.status()
	if st.State != "backfilling" || st.Search != "proton" || !strings.HasPrefix(st.Summary(), "backfilling 3/8") {
		t.Fatalf("status during backfill: %+v %q", st, st.Summary())
	}

	if page := f.search(t, f.svc, mailpkg.Query{}); page.Source != "proton" || page.Total != 8 {
		t.Fatalf("query during backfill: %+v", page)
	}
}

func TestBackfillResumes(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "after seal", true: "after restart"}[restart], func(t *testing.T) {
			var ids []string

			f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { ids = addNumbered(t, box, 8) })

			// Hold the third page back, then seal while it is in flight:
			// two pages are stored, the third is not.
			held := make(chan struct{})
			release := make(chan struct{})

			var pages atomic.Int32

			f.env.Mail.SetListHook(func(q url.Values) {
				if q.Get("PageSize") == "3" && pages.Add(1) == 3 {
					close(held)
					<-release
				}
			})

			select {
			case <-held:
			case <-time.After(10 * time.Second):
				t.Fatal("third page never asked for")
			}

			if st := f.status(); st.Indexed != 5 {
				t.Fatalf("before seal: %+v", st)
			}

			if restart {
				f.sess.Seal()
				close(release)
				f.env.Mail.ResetRequests()
				f.restart(t)
			} else {
				f.sess.Seal()
				close(release)

				if st := f.status(); st.State != "live" {
					t.Fatalf("table kept after seal: %+v", st)
				}

				f.env.Mail.ResetRequests()

				if err := f.sess.Unseal(context.Background(), f.env.Password); err != nil {
					t.Fatal(err)
				}
			}

			if st := f.awaitReady(t); st.Indexed != 8 {
				t.Fatalf("after resume: %+v", st)
			}

			reqs := f.pageRequests()
			if len(reqs) == 0 || endID(reqs[0]) != ids[3] {
				t.Fatalf("did not resume from the saved cursor %s: %v", ids[3], reqs)
			}

			if page := f.search(t, f.svc, mailpkg.Query{}); page.Source != "index" || page.Total != 8 {
				t.Fatalf("after resume: %+v", page)
			}
		})
	}
}

func TestEventsDuringBackfillWin(t *testing.T) {
	var ids []string

	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { ids = addNumbered(t, box, 8) })

	// The first page is computed with messages 8, 7 and 6 as they were;
	// before it arrives, 7 is renamed and marked read and 6 deleted, and
	// the event loop applies both.
	renamed := "Message 7 (renamed)"
	read := false
	hookErr := make(chan error, 1)

	var once sync.Once

	f.env.Mail.SetListHook(func(q url.Values) {
		if q.Get("PageSize") != "3" || q.Get("EndID") != "" {
			return
		}

		once.Do(func() {
			f.env.Mail.UpdateMessage(t, ids[6], protontest.MessageUpdate{Subject: &renamed, Unread: &read})
			f.env.Mail.DeleteMessage(t, ids[5])
			hookErr <- f.loop.Sync(context.Background())
		})
	})

	f.awaitReady(t)

	if err := <-hookErr; err != nil {
		t.Fatal(err)
	}

	page := f.search(t, f.svc, mailpkg.Query{})
	if page.Source != "index" || page.Total != 7 || !strings.HasPrefix(subjectsOf(page), "Message 8,Message 7 (renamed),Message 5,") {
		t.Fatalf("stale page won: %s (%d)", subjectsOf(page), page.Total)
	}

	if page.Messages[1].Unread {
		t.Fatal("read state from the stale page")
	}

	// Still so after a restart, which reads the index again.
	f.restart(t)

	if page := f.search(t, f.svc, mailpkg.Query{}); page.Total != 7 || !strings.HasPrefix(subjectsOf(page), "Message 8,Message 7 (renamed),Message 5,") {
		t.Fatalf("after restart: %s", subjectsOf(page))
	}
}

func TestEventsKeepIndexCurrent(t *testing.T) {
	var ids []string

	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { ids = addNumbered(t, box, 4) })
	f.awaitReady(t)

	ctx := context.Background()

	if _, err := f.svc.Labels(ctx); err != nil {
		t.Fatal(err)
	}

	changes, unsubscribe := f.loop.Subscribe()
	defer unsubscribe()

	added := f.box.Deliver(t, protontest.MessageFixture{Subject: "Fresh news", Time: day(20), Unread: true})
	f.env.Mail.UpdateMessage(t, ids[0], protontest.MessageUpdate{Unread: new(bool), LabelIDs: []string{proton.ArchiveLabel, proton.AllMailLabel}, Partial: true})
	f.env.Mail.DeleteMessage(t, ids[1])

	f.env.Mail.ResetRequests()
	f.syncNow(t)

	if reqs := f.env.Mail.Requests(); len(reqs) != 0 {
		t.Fatalf("events made mail requests: %v", reqs)
	}

	unread := true
	if page := f.search(t, f.svc, mailpkg.Query{LabelID: "inbox", Unread: &unread}); page.Source != "index" || subjectsOf(page) != "Fresh news" {
		t.Fatalf("created message: %s", subjectsOf(page))
	}

	page := f.search(t, f.svc, mailpkg.Query{LabelID: "archive"})
	if subjectsOf(page) != "Message 1" || page.Messages[0].Unread || page.Messages[0].From == nil {
		t.Fatalf("partial update not merged: %+v", page.Messages)
	}

	if page := f.search(t, f.svc, mailpkg.Query{}); page.Total != 4 || strings.Contains(subjectsOf(page), "Message 2") {
		t.Fatalf("deleted message still listed: %s", subjectsOf(page))
	}

	want := map[string]string{added: "create", ids[0]: "update", ids[1]: "delete"}

	for len(want) > 0 {
		select {
		case c := <-changes:
			if c.Kind == eventloop.KindMailMessage && want[c.MessageID] == c.Action {
				delete(want, c.MessageID)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("changes not published: %v", want)
		}
	}

	// The counts came with the events: labels need no new count request.
	labels, err := f.svc.Labels(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, l := range labels {
		if l.ID == proton.InboxLabel && (l.Total != 3 || l.Unread != 1) {
			t.Fatalf("inbox counts: %+v", l)
		}
	}

	if reqs := f.env.Mail.Requests(); slices.ContainsFunc(reqs, func(r string) bool { return strings.Contains(r, "/messages/count") }) {
		t.Fatalf("counts asked for again: %v", reqs)
	}
}

func TestLabelEventsUpdateLabels(t *testing.T) {
	f := setupMailSync(t, fast, nil)
	f.awaitReady(t)

	ctx := context.Background()

	if _, err := f.svc.Labels(ctx); err != nil {
		t.Fatal(err)
	}

	changes, unsubscribe := f.loop.Subscribe()
	defer unsubscribe()

	id, err := f.env.Server.CreateLabel(f.env.UserID, "Receipts", "", proton.LabelTypeFolder)
	if err != nil {
		t.Fatal(err)
	}

	f.syncNow(t)

	labels, err := f.svc.Labels(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(labels, func(l mailpkg.Label) bool { return l.ID == id && l.Name == "Receipts" && l.Type == "folder" }) {
		t.Fatalf("new folder missing: %+v", labels)
	}

	select {
	case c := <-changes:
		if c.Kind != eventloop.KindMailLabel || c.LabelID != id || c.Action != "create" {
			t.Fatalf("change: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("label change not published")
	}
}

func TestMailRefreshRestartsBackfill(t *testing.T) {
	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) { addNumbered(t, box, 5) })
	f.awaitReady(t)

	changes, unsubscribe := f.loop.Subscribe()
	defer unsubscribe()

	// Changed without an event: only a refresh brings it in.
	f.box.AddMessage(t, protontest.MessageFixture{Subject: "Unannounced", Time: day(9)})
	f.env.Mail.RefreshMail()
	f.env.Mail.ResetRequests()
	f.syncNow(t)

	select {
	case c := <-changes:
		if c.Kind != eventloop.KindMail || c.Action != eventloop.ActionRefresh {
			t.Fatalf("change: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refresh not published")
	}

	if st := f.awaitReady(t); st.Indexed != 6 {
		t.Fatalf("after refresh: %+v", st)
	}

	if reqs := f.pageRequests(); len(reqs) == 0 || endID(reqs[0]) != "" {
		t.Fatalf("backfill did not start over: %v", reqs)
	}

	if page := f.search(t, f.svc, mailpkg.Query{}); page.Source != "index" || !strings.HasPrefix(subjectsOf(page), "Unannounced,") {
		t.Fatalf("after refresh: %s", subjectsOf(page))
	}
}

func TestIndexSearchMatchesProton(t *testing.T) {
	bob := mail.Address{Name: "Bob Builder", Address: "bob@example.com"}
	carol := mail.Address{Name: "Carol", Address: "carol@example.com"}
	dave := mail.Address{Name: "Dave", Address: "dave@corp.example"}

	var folder string

	f := setupMailSync(t, fast, func(env *protontest.Env, box *protontest.Mailbox) {
		var err error
		if folder, err = env.Server.CreateLabel(env.UserID, "Receipts", "", proton.LabelTypeFolder); err != nil {
			t.Fatal(err)
		}

		self := mail.Address{Address: env.Email}

		box.AddMessage(t, protontest.MessageFixture{Subject: "Invoice 1", From: bob, Time: day(1), Unread: true})
		box.AddMessage(t, protontest.MessageFixture{Subject: "Lunch?", From: carol, CC: []mail.Address{dave}, Time: day(3)})
		box.AddMessage(t, protontest.MessageFixture{Subject: "Invoice 2", From: bob, Time: day(5), LabelIDs: []string{folder, proton.AllMailLabel}})
		box.AddMessage(t, protontest.MessageFixture{
			Subject: "Sent note", From: self, To: []mail.Address{carol}, Time: day(6),
			LabelIDs: []string{proton.AllSentLabel, proton.SentLabel, proton.AllMailLabel}, Flags: proton.MessageFlagSent,
		})
		box.AddMessage(t, protontest.MessageFixture{Subject: "Draft reply", From: self, To: []mail.Address{bob}, Time: day(7),
			LabelIDs: []string{proton.AllDraftsLabel, proton.DraftsLabel, proton.AllMailLabel}})
		box.AddMessage(t, protontest.MessageFixture{Subject: "Weekly digest", From: dave, Time: day(8), Unread: true,
			Attachments: []protontest.AttachmentFixture{{Name: "a.txt", MIMEType: "text/plain", Data: []byte("x")}}})

		for i := 10; i < 17; i++ {
			box.AddMessage(t, protontest.MessageFixture{Subject: fmt.Sprintf("Newsletter %d", i), From: dave, Time: day(i), Unread: i%2 == 0})
		}
	})
	f.awaitReady(t)

	unread, read := true, false

	queries := []mailpkg.Query{
		{},
		{LabelID: "inbox"},
		{LabelID: "sent"},
		{LabelID: "drafts"},
		{LabelID: folder},
		{From: "bob@"},
		{From: "builder"},
		{To: "carol"},
		{To: "dave"},
		{Subject: "invoice"},
		{After: day(2), Before: day(5)},
		{After: day(12)},
		{Before: day(3)},
		{Unread: &unread},
		{Unread: &read, LabelID: "inbox"},
		{Text: "builder"},
		{Text: "news"},
		{Text: "corp.example"},
		{LabelID: "inbox", PageSize: 4, Page: 0},
		{LabelID: "inbox", PageSize: 4, Page: 2},
		{LabelID: "inbox", PageSize: 4, Page: 9},
		{From: "dave", Unread: &unread, After: day(9)},
	}

	for _, q := range queries {
		local := f.search(t, f.svc, q)
		remote := f.search(t, f.live, q)

		if local.Source != "index" || remote.Source != "proton" {
			t.Fatalf("sources %q %q", local.Source, remote.Source)
		}

		local.Source, remote.Source = "", ""

		a, _ := json.Marshal(local)
		b, _ := json.Marshal(remote)

		if !bytes.Equal(a, b) {
			t.Errorf("%+v:\nindex  %s\nproton %s", q, a, b)
		}
	}
}

func TestNoMailPlaintextOnDisk(t *testing.T) {
	f := setupMailSync(t, fast, func(_ *protontest.Env, box *protontest.Mailbox) {
		box.AddMessage(t, protontest.MessageFixture{
			Subject: "Oncology results", From: mail.Address{Name: "Zebulon Quarry", Address: "zebulon@clinic.example"},
			Body: "confidential body",
		})
	})
	f.awaitReady(t)
	f.sess.Seal()

	for _, name := range []string{index.KeyFile, index.DBFile} {
		b, err := os.ReadFile(filepath.Join(f.cacheDir, name))
		if err != nil {
			t.Fatal(err)
		}

		for _, secret := range []string{"Oncology", "Zebulon", "zebulon@clinic", "confidential"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Fatalf("%s holds %q in the clear", name, secret)
			}
		}
	}
}

// TestBackfillIsPaced runs with the default pacing: the backfill asks at
// most once every BackfillInterval, while a reader's query is answered at
// once.
func TestBackfillIsPaced(t *testing.T) {
	if mailpkg.BackfillInterval < 2*time.Second || mailpkg.BackfillPageSize != 128 {
		t.Fatalf("pacing %v, page size %d", mailpkg.BackfillInterval, mailpkg.BackfillPageSize)
	}

	f := setupMailSync(t, mailpkg.SyncOptions{}, func(_ *protontest.Env, box *protontest.Mailbox) { addNumbered(t, box, 3) })

	// The count comes first, then the page an interval later. A query
	// made in between does not wait for the backfill's pacing.
	deadline := time.Now().Add(5 * time.Second)
	for len(f.env.Mail.RequestTimes("/messages/count")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("backfill did not start")
		}

		time.Sleep(5 * time.Millisecond)
	}

	asked := time.Now()
	if page := f.search(t, f.svc, mailpkg.Query{}); page.Source != "proton" || page.Total != 3 {
		t.Fatalf("query during backfill: %+v", page)
	}

	if took := time.Since(asked); took > mailpkg.BackfillInterval/2 {
		t.Fatalf("query waited %v behind the backfill", took)
	}

	f.awaitReady(t)

	var times []time.Time

	times = append(times, f.env.Mail.RequestTimes("/messages/count")...)
	times = append(times, f.env.Mail.RequestTimes("PageSize=128&")...)

	if len(times) != 2 {
		t.Fatalf("requests: %v", f.env.Mail.Requests())
	}

	if gap := times[1].Sub(times[0]); gap < mailpkg.BackfillInterval-50*time.Millisecond {
		t.Fatalf("backfill requests %v apart", gap)
	}
}

// TestBackfillPacingOverManyPages checks every gap between backfill
// requests over several pages, with a shorter interval.
func TestBackfillPacingOverManyPages(t *testing.T) {
	const interval = 150 * time.Millisecond

	f := setupMailSync(t, mailpkg.SyncOptions{PageSize: 3, Interval: interval}, func(_ *protontest.Env, box *protontest.Mailbox) { addNumbered(t, box, 9) })
	f.awaitReady(t)

	var times []time.Time

	for _, r := range []string{"/messages/count", "PageSize=3&"} {
		times = append(times, f.env.Mail.RequestTimes(r)...)
	}

	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })

	// 9 messages, 3 a page with the cursor repeated: the fifth page holds
	// only the oldest message again.
	if len(times) != 6 {
		t.Fatalf("1 count and 5 pages expected: %v", f.env.Mail.Requests())
	}

	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < interval-20*time.Millisecond {
			t.Fatalf("request %d came %v after the one before", i, gap)
		}
	}
}
