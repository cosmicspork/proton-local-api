package admin_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/admin"
	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

var csrfRE = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

type harness struct {
	env  *protontest.Env
	sess *session.Manager
	st   *store.Store
	srv  *httptest.Server
	hc   *http.Client
}

// setup starts the admin page on a fake Proton; opts adjust the server
// before it serves.
func setup(t *testing.T, opts ...func(*admin.Server)) *harness {
	t.Helper()

	env := protontest.New(t)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := session.New(session.Config{AppVersion: protontest.AppVersion, HostURL: env.URL(), RequestsPerSecond: 1000, Burst: 1000}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)

	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	adm := admin.New(sess, "test", "127.0.0.1:4530", nil)
	for _, o := range opts {
		o(adm)
	}

	srv := httptest.NewServer(adm.Handler())
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)

	return &harness{env: env, sess: sess, st: st, srv: srv, hc: &http.Client{Jar: jar}}
}

func (h *harness) page(t *testing.T) (string, string) {
	t.Helper()

	res, err := h.hc.Get(h.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)
	body := string(b)

	m := csrfRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf token in page:\n%s", body)
	}

	return body, m[1]
}

func (h *harness) post(t *testing.T, path string, form url.Values, origin string) (int, string) {
	t.Helper()

	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if origin != "" {
		req.Header.Set("Origin", origin)
	}

	res, err := h.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)

	return res.StatusCode, string(b)
}

func TestLoginSealUnsealRevokeThroughPage(t *testing.T) {
	h := setup(t)

	body, csrf := h.page(t)
	if !strings.Contains(body, `action="/login"`) || !strings.Contains(body, "undocumented API") {
		t.Fatal("logged-out page lacks the login form or the warning")
	}

	if strings.Contains(body, "<script") {
		t.Fatal("admin page should not need scripts")
	}

	origin := h.srv.URL

	code, body := h.post(t, "/login", url.Values{"csrf": {csrf}, "username": {h.env.Username}, "password": {string(h.env.Password)}}, origin)
	if code != http.StatusOK || !strings.Contains(body, "Logged in and unsealed.") || !strings.Contains(body, `class="state unsealed"`) {
		t.Fatalf("login: %d\n%s", code, body)
	}

	code, body = h.post(t, "/seal", url.Values{"csrf": {csrf}}, origin)
	if code != http.StatusOK || !strings.Contains(body, `action="/unseal"`) || !strings.Contains(body, `<body data-view="sealed">`) {
		t.Fatalf("seal: %d\n%s", code, body)
	}

	code, body = h.post(t, "/unseal", url.Values{"csrf": {csrf}, "password": {"wrong"}}, origin)
	if code != http.StatusOK || !strings.Contains(body, "did not unlock") || h.sess.State() != session.StateSealed {
		t.Fatalf("wrong unseal: %d\n%s", code, body)
	}

	code, body = h.post(t, "/unseal", url.Values{"csrf": {csrf}, "password": {string(h.env.Password)}}, origin)
	if code != http.StatusOK || h.sess.State() != session.StateUnsealed {
		t.Fatalf("unseal: %d\n%s", code, body)
	}

	code, body = h.post(t, "/revoke", url.Values{"csrf": {csrf}}, origin)
	if code != http.StatusOK || !strings.Contains(body, "tick the box") || h.sess.State() != session.StateUnsealed {
		t.Fatalf("unconfirmed revoke: %d\n%s", code, body)
	}

	code, body = h.post(t, "/revoke", url.Values{"csrf": {csrf}, "confirm": {"yes"}}, origin)
	if code != http.StatusOK || h.sess.State() != session.StateLoggedOut {
		t.Fatalf("revoke: %d\n%s", code, body)
	}

	if s, _ := h.st.LoadSession(); s != nil {
		t.Fatal("session file survived revoke")
	}
}

func TestAdminGuard(t *testing.T) {
	h := setup(t)
	_, csrf := h.page(t)

	if code, _ := h.post(t, "/seal", url.Values{"csrf": {"0000"}}, h.srv.URL); code != http.StatusForbidden {
		t.Errorf("bad csrf: %d", code)
	}

	if code, _ := h.post(t, "/seal", url.Values{"csrf": {csrf}}, "http://evil.test"); code != http.StatusForbidden {
		t.Errorf("cross-origin: %d", code)
	}

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/", nil)
	req.Host = "rebind.evil.test"

	res, err := h.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusForbidden {
		t.Errorf("non-loopback Host: %d", res.StatusCode)
	}

	res, err = h.hc.Get(h.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP: %q", csp)
	}

	// Browsers send "Origin: null" on form POSTs under no-referrer, which the
	// origin check refuses; same-origin keeps the real origin on our own forms.
	if rp := res.Header.Get("Referrer-Policy"); rp != "same-origin" {
		t.Errorf("Referrer-Policy: %q", rp)
	}

	if code, _ := h.post(t, "/seal", url.Values{"csrf": {csrf}}, "null"); code != http.StatusForbidden {
		t.Errorf("opaque origin: %d", code)
	}
}

func TestHumanVerificationPage(t *testing.T) {
	h := setup(t)
	h.env.RequireHumanVerification("hv-token-2")

	_, csrf := h.page(t)
	login := url.Values{"csrf": {csrf}, "username": {h.env.Username}, "password": {string(h.env.Password)}}

	if code, _ := h.post(t, "/login", login, h.srv.URL); code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}

	body, _ := h.page(t)
	link := `href="https://verify.proton.me/?methods=captcha&amp;token=hv-token-2"`

	if !strings.Contains(body, link) || !strings.Contains(body, `rel="noopener noreferrer"`) || !strings.Contains(body, `<body data-view="verify">`) {
		t.Fatalf("page lacks the verification link:\n%s", body)
	}

	if strings.Contains(body, `action="/login"`) || !strings.Contains(body, `action="/login/continue"`) {
		t.Fatal("page should offer Continue instead of a second login form")
	}

	h.env.SolveHumanVerification()

	_, csrf = h.page(t)
	if code, _ := h.post(t, "/login/continue", url.Values{"csrf": {csrf}}, h.srv.URL); code != http.StatusOK {
		t.Fatalf("continue: %d", code)
	}

	if body, _ = h.page(t); strings.Contains(body, "verify.proton.me") || h.sess.State() != session.StateUnsealed {
		t.Fatalf("after verified login: state %q", h.sess.State())
	}
}

func TestSyncSection(t *testing.T) {
	env := protontest.New(t)
	cal := env.AddCalendar(t, "Work", env.AddressKeyRing(t))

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
	mailSync := mail.NewSync(sess, mail.SyncOptions{Interval: time.Millisecond})
	loop := eventloop.New(sess, st.CacheDir(), nil, svc, mailSync)
	t.Cleanup(loop.Close)

	srv := httptest.NewServer(admin.New(sess, "test", "127.0.0.1:4530", nil).WithSync(loop).Handler())
	t.Cleanup(srv.Close)

	h := &harness{env: env, sess: sess, st: st, srv: srv, hc: &http.Client{}}

	if body, _ := h.page(t); !strings.Contains(body, `<dt>Event loop</dt><dd class="off muted"><span class="pip" aria-hidden="true"></span>sealed</dd>`) ||
		!strings.Contains(body, `<dt>Mail</dt><dd class="off"><span class="pip" aria-hidden="true"></span>index closed until unsealed</dd>`) {
		t.Fatalf("logged-out sync section:\n%s", body)
	}

	ctx := context.Background()

	if _, err := sess.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if err := loop.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Events(ctx, cal.ID, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), time.UTC); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(10 * time.Second); mailSync.SyncStatus().(mail.SyncStatus).State != "ready"; {
		if time.Now().After(deadline) {
			t.Fatal("mail backfill did not finish")
		}

		time.Sleep(5 * time.Millisecond)
	}

	body, _ := h.page(t)
	for _, want := range []string{`<dt>Mail</dt><dd class="on"><span class="pip" aria-hidden="true"></span>ready, 0 messages, last sync `, `<dt>Event loop</dt><dd class="on"><span class="pip" aria-hidden="true"></span>ok, every 30s</dd>`, "<dt>Index</dt><dd>open</dd>", `<dt>Calendar</dt><dd class="on"><span class="pip" aria-hidden="true"></span>1 calendars tracked, 0 events cached, 2026-12-13 to 2026-12-22</dd>`, "Last synced", `<dt>Mail</dt><dd class="on">`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
}
