package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-ical"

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

// open is the Unix socket's guard: no token.
var open = api.Auth{NoAuth: true}

func setup(t *testing.T, auth api.Auth) *harness {
	t.Helper()

	return setupWith(t, auth, false)
}

func setupWith(t *testing.T, auth api.Auth, allowWrites bool) *harness {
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

	h := api.Guard(api.New(sess, calendar.New(sess).WithWriter(sess), nil).WithMail(mail.New(sess).WithWriter(sess)).Handler(), auth)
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
	h := setup(t, open)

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
	h := setup(t, open)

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

	full, err := ical.NewDecoder(strings.NewReader(body)).Decode()
	if err != nil {
		t.Fatalf("ics does not parse: %v\n%s", err, body)
	}

	empty := "/v1/calendars/" + h.cal.ID + "/events?start=2026-12-20&end=2026-12-27"

	code, body, _ = h.get(t, empty, nil)
	if code != http.StatusOK || !strings.Contains(body, `"events": []`) {
		t.Fatalf("empty events: %d %s", code, body)
	}

	for _, req := range []struct {
		path string
		hdr  map[string]string
	}{
		{empty, map[string]string{"Accept": "text/calendar"}},
		{empty + "&format=ics", nil},
	} {
		code, body, hdr = h.get(t, req.path, req.hdr)
		if code != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/calendar") {
			t.Fatalf("empty ics %s: %d %s %s", req.path, code, hdr.Get("Content-Type"), body)
		}

		cal, err := ical.NewDecoder(strings.NewReader(body)).Decode()
		if err != nil {
			t.Fatalf("empty ics does not parse: %v\n%s", err, body)
		}

		if len(cal.Children) != 0 {
			t.Fatalf("empty ics has components:\n%s", body)
		}

		if !reflect.DeepEqual(cal.Props, full.Props) {
			t.Fatalf("empty ics props %v, with events %v", cal.Props, full.Props)
		}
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

const (
	apiToken   = "api-token-0123456789abcdef0123456789"
	writeToken = "write-token-0123456789abcdef01234567"
)

// call sends a request with an optional Host and bearer token and returns the
// status and body.
func (h *harness) call(t *testing.T, method, path, host, token string) (int, string) {
	t.Helper()

	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")

	if host != "" {
		req.Host = host
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)

	return res.StatusCode, string(b)
}

type guardCase struct {
	name, method, path, host, token string
	want                            int
	// code, when set, is the error code the answer must carry.
	code string
}

// check runs cases and requires every 401 to carry the same body.
func (h *harness) check(t *testing.T, cases []guardCase) {
	t.Helper()

	var unauthorized string

	for _, c := range cases {
		method := c.method
		if method == "" {
			method = http.MethodGet
		}

		code, body := h.call(t, method, c.path, c.host, c.token)
		if code != c.want || (c.code != "" && errorCode(t, body) != c.code) {
			t.Errorf("%s: %d %s", c.name, code, body)
		}

		if code != http.StatusUnauthorized {
			continue
		}

		if unauthorized == "" {
			unauthorized = body
		} else if body != unauthorized {
			t.Errorf("%s: 401 body differs: %s, earlier %s", c.name, body, unauthorized)
		}
	}
}

func TestGuard(t *testing.T) {
	h := setup(t, api.Auth{Token: apiToken, LoopbackHost: true})

	h.check(t, []guardCase{
		{name: "no token", path: "/v1/status", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "wrong token", path: "/v1/status", token: "nope", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "token", path: "/v1/status", token: apiToken, want: http.StatusOK},
		{name: "token in the query string", path: "/v1/status?access_token=" + apiToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "event stream without token", path: "/v1/events", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "event stream with token", path: "/v1/events", token: apiToken, want: http.StatusNotFound},
		{name: "write without token", method: http.MethodPost, path: "/v1/mail/drafts", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "write with token", method: http.MethodPost, path: "/v1/mail/drafts", token: apiToken, want: http.StatusForbidden, code: "writes_disabled"},
		{name: "localhost Host", path: "/v1/status", host: "localhost:4531", token: apiToken, want: http.StatusOK},
		{name: "non-loopback Host", path: "/v1/status", host: "rebind.evil.test", token: apiToken, want: http.StatusForbidden, code: "forbidden"},
	})

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	req.Header.Set("Origin", "http://evil.test")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusForbidden {
		t.Errorf("browser origin: %d", res.StatusCode)
	}

	if res, _ := http.Get(h.srv.URL + "/v1/status"); res != nil {
		res.Body.Close()

		if res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("401 without WWW-Authenticate: %v", res.Header)
		}
	}
}

func TestGuardFailsClosed(t *testing.T) {
	h := setup(t, api.Auth{})

	h.check(t, []guardCase{
		{name: "no token", path: "/v1/status", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "any token", path: "/v1/status", token: apiToken, want: http.StatusUnauthorized, code: "unauthorized"},
	})
}

// With a write token, write routes take only it and reads take only the API
// token. Writes are off here, so a write the guard lets through gets 403
// writes_disabled.
func TestGuardWriteToken(t *testing.T) {
	h := setup(t, api.Auth{Token: apiToken, WriteToken: writeToken, LoopbackHost: true})

	h.check(t, []guardCase{
		{name: "read with API token", path: "/v1/status", token: apiToken, want: http.StatusOK},
		{name: "read with write token", path: "/v1/status", token: writeToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "stream with write token", path: "/v1/events", token: writeToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "draft with API token", method: http.MethodPost, path: "/v1/mail/drafts", token: apiToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "draft update with API token", method: http.MethodPut, path: "/v1/mail/drafts/x", token: apiToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "event with API token", method: http.MethodPost, path: "/v1/calendars/" + h.cal.ID + "/events", token: apiToken, want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "draft without token", method: http.MethodPost, path: "/v1/mail/drafts", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "draft with write token", method: http.MethodPost, path: "/v1/mail/drafts", token: writeToken, want: http.StatusForbidden, code: "writes_disabled"},
		{name: "event with write token", method: http.MethodPost, path: "/v1/calendars/" + h.cal.ID + "/events", token: writeToken, want: http.StatusForbidden, code: "writes_disabled"},
	})
}

// With writes on, the write token creates an event and the API token, which
// still reads it back, cannot.
func TestGuardWriteTokenWrites(t *testing.T) {
	h := setupWith(t, api.Auth{Token: apiToken, WriteToken: writeToken, LoopbackHost: true}, true)

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	send := func(token string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/v1/calendars/"+h.cal.ID+"/events",
			strings.NewReader(`{"summary":"Dentist","start":"2026-12-16T10:00","end":"2026-12-16T11:00"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		b, _ := io.ReadAll(res.Body)

		return res.StatusCode, string(b)
	}

	if code, body := send(apiToken); code != http.StatusUnauthorized {
		t.Fatalf("API token: %d %s", code, body)
	}

	if n := len(h.env.Writes.EventSyncs()); n != 0 {
		t.Fatalf("%d writes reached Proton with the API token", n)
	}

	if code, body := send(writeToken); code != http.StatusCreated {
		t.Fatalf("write token: %d %s", code, body)
	}

	path := "/v1/calendars/" + h.cal.ID + "/events?start=2026-12-16&end=2026-12-17"
	if code, body := h.call(t, http.MethodGet, path, "", apiToken); code != http.StatusOK || !strings.Contains(body, "Dentist") {
		t.Fatalf("read back: %d %s", code, body)
	}
}

func TestGuardHosts(t *testing.T) {
	h := setup(t, api.Auth{Token: apiToken, Hosts: []string{"api.example.test", "10.0.0.7"}})

	h.check(t, []guardCase{
		{name: "named host", path: "/v1/status", host: "api.example.test:4531", token: apiToken, want: http.StatusOK},
		{name: "named host, other case", path: "/v1/status", host: "API.Example.Test", token: apiToken, want: http.StatusOK},
		{name: "named IP", path: "/v1/status", host: "10.0.0.7:4531", token: apiToken, want: http.StatusOK},
		{name: "named host without token", path: "/v1/status", host: "api.example.test", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "loopback, not named", path: "/v1/status", host: "localhost:4531", token: apiToken, want: http.StatusForbidden, code: "forbidden"},
		{name: "other host", path: "/v1/status", host: "evil.test", token: apiToken, want: http.StatusForbidden, code: "forbidden"},
	})

	// A loopback listener accepts loopback names and the named hosts.
	h = setup(t, api.Auth{Token: apiToken, LoopbackHost: true, Hosts: []string{"api.example.test"}})

	h.check(t, []guardCase{
		{name: "loopback", path: "/v1/status", host: "127.0.0.1:4531", token: apiToken, want: http.StatusOK},
		{name: "named host", path: "/v1/status", host: "api.example.test", token: apiToken, want: http.StatusOK},
		{name: "other host", path: "/v1/status", host: "evil.test", token: apiToken, want: http.StatusForbidden, code: "forbidden"},
	})

	// Without either, a token-guarded listener off loopback answers any Host.
	h = setup(t, api.Auth{Token: apiToken})

	h.check(t, []guardCase{
		{name: "any host", path: "/v1/status", host: "anything.test", token: apiToken, want: http.StatusOK},
		{name: "any host without token", path: "/v1/status", host: "anything.test", want: http.StatusUnauthorized, code: "unauthorized"},
	})
}

func TestGuardNoAuth(t *testing.T) {
	h := setup(t, api.Auth{NoAuth: true, Hosts: []string{"api.example.test"}})

	h.check(t, []guardCase{
		{name: "named host", path: "/v1/status", host: "api.example.test", want: http.StatusOK},
		{name: "other host", path: "/v1/status", host: "evil.test", want: http.StatusForbidden, code: "forbidden"},
		{name: "write", method: http.MethodPost, path: "/v1/mail/drafts", host: "api.example.test", want: http.StatusForbidden, code: "writes_disabled"},
	})

	// A write token still guards writes when reads need no token.
	h = setup(t, api.Auth{NoAuth: true, WriteToken: writeToken, LoopbackHost: true})

	h.check(t, []guardCase{
		{name: "read", path: "/v1/status", want: http.StatusOK},
		{name: "write without token", method: http.MethodPost, path: "/v1/mail/drafts", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "write with write token", method: http.MethodPost, path: "/v1/mail/drafts", token: writeToken, want: http.StatusForbidden, code: "writes_disabled"},
	})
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

// healthState reads /healthz without a token and returns the state it
// reports, failing if the answer carries anything else.
func (h *harness) healthState(t *testing.T) string {
	t.Helper()

	code, body := h.call(t, http.MethodGet, api.HealthPath, "", "")
	if code != http.StatusOK {
		t.Fatalf("healthz: %d %s", code, body)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("healthz: %v: %s", err, body)
	}

	state, ok := got["state"].(string)
	if !ok || len(got) != 1 {
		t.Fatalf("healthz answers more than the state: %s", body)
	}

	return state
}

// /healthz needs no token and answers 200 with the session state alone in
// every state, while the data routes stay locked until unsealed.
func TestHealth(t *testing.T) {
	h := setup(t, api.Auth{Token: apiToken, LoopbackHost: true})

	if got := h.healthState(t); got != string(session.StateLoggedOut) {
		t.Fatalf("logged out: %q", got)
	}

	if _, err := h.sess.Login(context.Background(), h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if got := h.healthState(t); got != string(session.StateUnsealed) {
		t.Fatalf("unsealed: %q", got)
	}

	h.sess.Seal()

	if got := h.healthState(t); got != string(session.StateSealed) {
		t.Fatalf("sealed: %q", got)
	}

	if code, body := h.call(t, http.MethodGet, "/v1/calendars", "", apiToken); code != http.StatusLocked {
		t.Fatalf("data route while sealed: %d %s", code, body)
	}

	code, body := h.call(t, http.MethodHead, api.HealthPath, "", "")
	if code != http.StatusOK || body != "" {
		t.Fatalf("HEAD: %d %q", code, body)
	}
}

// Only GET or HEAD of exactly /healthz skips the token; the Origin and Host
// checks still apply to it.
func TestGuardHealth(t *testing.T) {
	h := setup(t, api.Auth{Token: apiToken, LoopbackHost: true})

	h.check(t, []guardCase{
		{name: "healthz", path: "/healthz", want: http.StatusOK},
		{name: "healthz with a query", path: "/healthz?x=1", want: http.StatusOK},
		{name: "healthz with a token", path: "/healthz", token: apiToken, want: http.StatusOK},
		{name: "healthz, localhost Host", path: "/healthz", host: "localhost:4531", want: http.StatusOK},
		{name: "healthz, non-loopback Host", path: "/healthz", host: "rebind.evil.test", want: http.StatusForbidden, code: "forbidden"},
		{name: "trailing slash", path: "/healthz/", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "longer name", path: "/healthzX", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "dot segments", path: "/healthz/../v1/status", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "percent-encoded", path: "/health%7A", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "double slash", path: "//healthz", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "POST", method: http.MethodPost, path: "/healthz", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "status without token", path: "/v1/status", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "calendars without token", path: "/v1/calendars", want: http.StatusUnauthorized, code: "unauthorized"},
		{name: "event stream without token", path: "/v1/events", want: http.StatusUnauthorized, code: "unauthorized"},
	})

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/healthz", nil)
	req.Header.Set("Origin", "http://evil.test")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusForbidden {
		t.Errorf("browser origin: %d", res.StatusCode)
	}

	// Named hosts off loopback, and a write token, change nothing for it.
	h = setup(t, api.Auth{Token: apiToken, WriteToken: writeToken, Hosts: []string{"api.example.test"}})

	h.check(t, []guardCase{
		{name: "named host", path: "/healthz", host: "api.example.test:4531", want: http.StatusOK},
		{name: "other host", path: "/healthz", host: "evil.test", want: http.StatusForbidden, code: "forbidden"},
		{name: "status without token", path: "/v1/status", host: "api.example.test", want: http.StatusUnauthorized, code: "unauthorized"},
	})

	// A listener that refuses every request still answers liveness.
	h = setup(t, api.Auth{})

	h.check(t, []guardCase{
		{name: "fail-closed healthz", path: "/healthz", want: http.StatusOK},
		{name: "fail-closed status", path: "/v1/status", want: http.StatusUnauthorized, code: "unauthorized"},
	})
}
