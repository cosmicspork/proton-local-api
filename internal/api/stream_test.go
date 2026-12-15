package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/api"
	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

func setupSync(t *testing.T) (*harness, *eventloop.Loop) {
	t.Helper()

	env := protontest.New(t)
	cal := env.AddCalendar(t, "Personal", env.AddressKeyRing(t))

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{AppVersion: protontest.AppVersion, HostURL: env.URL(), RequestsPerSecond: 1000, Burst: 1000}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	svc := calendar.New(sess)
	mailSvc := mail.New(sess)
	mailSync := mail.NewSync(sess, mail.SyncOptions{Interval: time.Millisecond})
	mailSvc.UseSync(mailSync)
	loop := eventloop.New(sess, st.CacheDir(), nil, svc, mailSync)

	srv := httptest.NewServer(api.Guard(api.New(sess, svc, nil).WithMail(mailSvc).WithSync(loop).Handler(), api.Auth{NoAuth: true}))
	t.Cleanup(srv.Close)
	t.Cleanup(loop.Close)

	return &harness{env: env, sess: sess, cal: cal, srv: srv}, loop
}

func TestStatusReportsSync(t *testing.T) {
	h, loop := setupSync(t)

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if err := loop.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	if code, _, _ := h.get(t, "/v1/calendars/"+h.cal.ID+"/events?start=2026-12-15&end=2026-12-16", nil); code != http.StatusOK {
		t.Fatalf("events: %d", code)
	}

	code, body, _ := h.get(t, "/v1/status", nil)
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, body)
	}

	var res struct {
		Sync struct {
			State      string
			Index      string
			Mail       string
			Components struct {
				Calendar calendar.SyncStatus
				Mail     mail.SyncStatus
			}
		}
	}

	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}

	cs, ms := res.Sync.Components.Calendar, res.Sync.Components.Mail
	if ms.Mode != "index" || ms.State == "live" || res.Sync.Mail != ms.Summary() {
		t.Fatalf("mail sync status: %s", body)
	}

	if res.Sync.State != "ok" || res.Sync.Index != "open" || cs.Mode != "index" || len(cs.Calendars) != 1 ||
		cs.Calendars[0].CalendarID != h.cal.ID || len(cs.Calendars[0].Covered) != 1 {
		t.Fatalf("sync status: %s", body)
	}
}

func TestEventStream(t *testing.T) {
	h, loop := setupSync(t)

	if code, body, _ := h.get(t, "/v1/events", nil); code != http.StatusLocked {
		t.Fatalf("stream while logged out: %d %s", code, body)
	}

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if code, _, _ := h.get(t, "/v1/calendars/"+h.cal.ID+"/events?start=2026-12-15&end=2026-12-16", nil); code != http.StatusOK {
		t.Fatalf("events: %d", code)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+"/v1/events", nil)

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}

	lines := make(chan string)

	go func() {
		defer close(lines)

		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	// The stream is open once its first comment arrives.
	if l := <-lines; !strings.HasPrefix(l, ":") {
		t.Fatalf("first line: %q", l)
	}

	id := h.cal.AddEvent(t, protontest.EventFixture{Props: "UID:sse@test\nDTSTAMP:20261201T000000Z\nDTSTART:20261215T090000Z\nDTEND:20261215T100000Z\nSUMMARY:Secret plans"})

	if err := loop.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	h.sess.Seal()

	var got []string

	for l := range lines {
		got = append(got, l)
	}

	text := strings.Join(got, "\n")

	if !strings.Contains(text, "event: calendar_event\ndata: ") || !strings.Contains(text, `"event_id":"`+id+`"`) ||
		!strings.Contains(text, `"action":"create"`) {
		t.Fatalf("no event change in stream:\n%s", text)
	}

	if !strings.Contains(text, "event: session\ndata: ") || !strings.Contains(text, `"action":"sealed"`) {
		t.Fatalf("stream did not end on seal:\n%s", text)
	}

	if strings.Contains(text, "Secret plans") {
		t.Fatal("stream carries event content")
	}
}
