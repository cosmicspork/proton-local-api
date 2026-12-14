package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cosmicspork/proton-local-api/internal/api"
	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

type harness struct {
	env  *protontest.Env
	sess *session.Manager
	cal  *protontest.Calendar
	srv  *httptest.Server
}

func setup(t *testing.T, token string) *harness {
	t.Helper()

	return setupWith(t, token, false)
}

func setupWith(t *testing.T, token string, allowWrites bool) *harness {
	t.Helper()

	env := protontest.New(t)
	cal := env.AddCalendar(t, "Personal", env.AddressKeyRing(t))

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{AppVersion: protontest.AppVersion, HostURL: env.URL(), RequestsPerSecond: 1000, Burst: 1000, AllowWrites: allowWrites}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	h := api.Guard(api.New(sess, calendar.New(sess).WithWriter(sess), nil).WithMail(mail.New(sess).WithWriter(sess)).Handler(), token)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return &harness{env: env, sess: sess, cal: cal, srv: srv}
}

func (h *harness) get(t *testing.T, path string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)

	return res.StatusCode, string(b), res.Header
}

func TestLockedUntilUnsealed(t *testing.T) {
	h := setup(t, "")

	code, body, _ := h.get(t, "/v1/calendars", nil)
	if code != http.StatusLocked || !strings.Contains(body, `"logged_out"`) {
		t.Fatalf("logged out: %d %s", code, body)
	}

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	h.sess.Seal()

	code, body, _ = h.get(t, "/v1/calendars", nil)
	if code != http.StatusLocked || !strings.Contains(body, `"sealed"`) {
		t.Fatalf("sealed: %d %s", code, body)
	}

	code, body, _ = h.get(t, "/v1/status", nil)
	if code != http.StatusOK || !strings.Contains(body, `"state": "sealed"`) {
		t.Fatalf("status: %d %s", code, body)
	}

	if strings.Contains(body, "refresh") {
		t.Fatalf("status leaks token material: %s", body)
	}
}

func TestCalendarEndpoints(t *testing.T) {
	h := setup(t, "")

	h.cal.AddEvent(t, protontest.EventFixture{Props: `
UID:api-1@test
DTSTAMP:20261201T000000Z
DTSTART:20261215T090000Z
DTEND:20261215T100000Z
SUMMARY:Planning
`})

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	code, body, _ := h.get(t, "/v1/calendars", nil)
	if code != http.StatusOK || !strings.Contains(body, h.cal.ID) {
		t.Fatalf("calendars: %d %s", code, body)
	}

	path := "/v1/calendars/" + h.cal.ID + "/events?start=2026-12-15&end=2026-12-16&tz=Europe/Paris"

	code, body, _ = h.get(t, path, nil)
	if code != http.StatusOK {
		t.Fatalf("events: %d %s", code, body)
	}

	var res calendar.Range
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}

	if len(res.Events) != 1 || res.Events[0].Summary != "Planning" || res.Timezone != "Europe/Paris" {
		t.Fatalf("events body: %s", body)
	}

	code, body, hdr := h.get(t, path, map[string]string{"Accept": "text/calendar"})
	if code != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/calendar") ||
		!strings.Contains(body, "BEGIN:VEVENT") || !strings.Contains(body, "SUMMARY:Planning") {
		t.Fatalf("ics: %d %s %s", code, hdr.Get("Content-Type"), body)
	}

	code, body, _ = h.get(t, "/v1/freebusy?start=2026-12-15T00:00:00Z&end=2026-12-16T00:00:00Z", nil)
	if code != http.StatusOK || !strings.Contains(body, `"start": "2026-12-15T09:00:00Z"`) {
		t.Fatalf("freebusy: %d %s", code, body)
	}

	for _, bad := range []string{
		"/v1/calendars/" + h.cal.ID + "/events?start=2026-12-15",
		"/v1/calendars/" + h.cal.ID + "/events?start=2026-12-16&end=2026-12-15",
		"/v1/calendars/" + h.cal.ID + "/events?start=2020-01-01&end=2026-01-01",
		"/v1/calendars/" + h.cal.ID + "/events?start=2026-12-15&end=2026-12-16&tz=Nowhere/City",
		"/v1/calendars/" + h.cal.ID + "/events?start=2026-12-15&end=2026-12-16&tz=Local",
	} {
		if code, body, _ := h.get(t, bad, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", bad, code, body)
		}
	}

	if code, _, _ := h.get(t, "/v1/calendars/nope/events?start=2026-12-15&end=2026-12-16", nil); code != http.StatusNotFound {
		t.Errorf("unknown calendar: %d", code)
	}
}

func TestGuard(t *testing.T) {
	h := setup(t, "secret-token")

	cases := []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"no token", nil, http.StatusUnauthorized},
		{"wrong token", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized},
		{"token", map[string]string{"Authorization": "Bearer secret-token"}, http.StatusOK},
		{"browser origin", map[string]string{"Authorization": "Bearer secret-token", "Origin": "http://evil.test"}, http.StatusForbidden},
	}

	for _, c := range cases {
		if code, body, _ := h.get(t, "/v1/status", c.hdr); code != c.want {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/status", nil)
	req.Host = "rebind.evil.test"
	req.Header.Set("Authorization", "Bearer secret-token")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusForbidden {
		t.Errorf("non-loopback Host: %d", res.StatusCode)
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:4530": true,
		"localhost":      true,
		"[::1]:80":       true,
		"127.1.2.3":      true,
		"example.com":    false,
		"10.0.0.1:4530":  false,
		"":               false,
	} {
		if got := api.IsLoopbackHost(host); got != want {
			t.Errorf("%q: got %v", host, got)
		}
	}
}
