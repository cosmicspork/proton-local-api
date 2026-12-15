package admin_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/admin"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

// send makes one request with the given Host (empty keeps the server's) and
// headers, and returns the status after redirects, the body and the
// response headers.
func (h *harness) send(t *testing.T, method, path, host string, form url.Values, hdr map[string]string) (int, string, http.Header) {
	t.Helper()

	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}

	req, _ := http.NewRequest(method, h.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	if host != "" {
		req.Host = host
	}

	for k, v := range hdr {
		req.Header.Set(k, v)
	}

	res, err := h.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(res.Body)

	return res.StatusCode, string(b), res.Header
}

func TestAdminPostOriginChecks(t *testing.T) {
	h := setup(t)
	_, csrf := h.page(t)

	self := h.srv.URL // http://127.0.0.1:<port>
	port := self[strings.LastIndex(self, ":")+1:]

	for _, c := range []struct {
		name   string
		site   string
		origin string
		want   int
	}{
		{"same-origin fetch metadata", "same-origin", "", http.StatusOK},
		{"same-origin fetch metadata and Origin", "same-origin", self, http.StatusOK},
		{"same-site", "same-site", "", http.StatusForbidden},
		{"cross-site", "cross-site", "http://evil.example", http.StatusForbidden},
		{"none", "none", "", http.StatusForbidden},
		{"none with a cross Origin", "none", "http://evil.example", http.StatusForbidden},
		{"same-origin claim with a cross Origin", "same-origin", "http://evil.example", http.StatusForbidden},
		{"Origin only, same", "", self, http.StatusOK},
		{"Origin only, upper case", "", "HTTP://127.0.0.1:" + port, http.StatusOK},
		{"Origin only, cross", "", "http://evil.example", http.StatusForbidden},
		{"Origin only, other port", "", "http://127.0.0.1:1", http.StatusForbidden},
		{"Origin only, other scheme", "", "https://127.0.0.1:" + port, http.StatusForbidden},
		{"Origin only, other loopback name", "", "http://localhost:" + port, http.StatusForbidden},
		{"Origin only, opaque", "", "null", http.StatusForbidden},
		// Not a browser (curl): browsers send Origin on every cross-origin
		// POST, so neither header means no web page sent it.
		{"neither header", "", "", http.StatusOK},
	} {
		hdr := map[string]string{}
		if c.site != "" {
			hdr["Sec-Fetch-Site"] = c.site
		}

		if c.origin != "" {
			hdr["Origin"] = c.origin
		}

		code, body, _ := h.send(t, http.MethodPost, "/seal", "", url.Values{"csrf": {csrf}}, hdr)
		if code != c.want {
			t.Errorf("%s: %d\n%s", c.name, code, body)
		}
	}

	// Passing the origin checks is not enough without the form token.
	if code, _, _ := h.send(t, http.MethodPost, "/seal", "", url.Values{"csrf": {"0000"}}, map[string]string{"Sec-Fetch-Site": "same-origin"}); code != http.StatusForbidden {
		t.Errorf("same-origin without the form token: %d", code)
	}
}

func TestAdminHostCheck(t *testing.T) {
	h := setup(t, func(s *admin.Server) { s.WithHosts([]string{"admin.example.test", "fd00::7"}) })
	_, csrf := h.page(t)

	port := h.srv.URL[strings.LastIndex(h.srv.URL, ":")+1:]

	for _, c := range []struct {
		host string
		want int
	}{
		{"localhost:" + port, http.StatusOK},
		{"[::1]:" + port, http.StatusOK},
		{"127.0.0.1", http.StatusOK},
		{"admin.example.test:" + port, http.StatusOK},
		{"ADMIN.Example.Test:8443", http.StatusOK},
		{"[fd00::7]:" + port, http.StatusOK},
		{"evil.example", http.StatusForbidden},
		{"evil.example:" + port, http.StatusForbidden},
		{"admin.example.test.evil.example", http.StatusForbidden},
	} {
		if code, _, _ := h.send(t, http.MethodGet, "/", c.host, nil, nil); code != c.want {
			t.Errorf("GET with Host %q: %d", c.host, code)
		}

		// The page's own origin is the one the browser used, so Origin
		// follows the Host.
		hdr := map[string]string{"Origin": "http://" + c.host}
		if code, _, _ := h.send(t, http.MethodPost, "/seal", c.host, url.Values{"csrf": {csrf}}, hdr); code != c.want {
			t.Errorf("POST with Host %q: %d", c.host, code)
		}
	}

	plain := setup(t)
	if code, _, _ := plain.send(t, http.MethodGet, "/", "admin.example.test", nil, nil); code != http.StatusForbidden {
		t.Errorf("Host outside loopback without --admin-hosts: %d", code)
	}
}

// clock is a settable time for the throttle.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

func TestUnsealThrottle(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	h := setup(t, func(s *admin.Server) { admin.SetClock(s, clk.now) })

	ctx := context.Background()
	if _, err := h.sess.Login(ctx, h.env.Username, h.env.Password, ""); err != nil {
		t.Fatal(err)
	}

	h.sess.Seal()

	_, csrf := h.page(t)
	origin := map[string]string{"Origin": h.srv.URL}
	wrong := url.Values{"csrf": {csrf}, "password": {"wrong"}}
	right := url.Values{"csrf": {csrf}, "password": {string(h.env.Password)}}

	unseal := func(form url.Values) (int, string, http.Header) {
		t.Helper()
		return h.send(t, http.MethodPost, "/unseal", "", form, origin)
	}

	// throttled checks that the next attempt, even with the right
	// password, is answered 429 with the wait and reaches nothing.
	throttled := func(retryAfter string) {
		t.Helper()

		before := h.env.Requests()

		code, body, hdr := unseal(right)
		if code != http.StatusTooManyRequests || hdr.Get("Retry-After") != retryAfter || !strings.Contains(body, "Wait ") {
			t.Fatalf("want 429 with Retry-After %s: %d %q\n%s", retryAfter, code, hdr.Get("Retry-After"), body)
		}

		if got := h.env.Requests(); got != before {
			t.Fatalf("a throttled unseal reached Proton: %d requests", got-before)
		}

		if h.sess.State() != session.StateSealed {
			t.Fatalf("a throttled unseal changed the state to %q", h.sess.State())
		}
	}

	failFree := func(n int) {
		t.Helper()

		for i := range n {
			clk.add(time.Second)

			if code, body, _ := unseal(wrong); code != http.StatusOK || !strings.Contains(body, "did not unlock") {
				t.Fatalf("free failure %d: %d\n%s", i+1, code, body)
			}
		}
	}

	failFree(5)
	throttled("60")

	// Each further failure doubles the wait.
	clk.add(time.Minute)
	failFree(1)
	throttled("120")

	clk.add(2 * time.Minute)
	failFree(1)
	throttled("240")

	// A success clears it: five failures are free again.
	clk.add(4 * time.Minute)

	if code, body, _ := unseal(right); code != http.StatusOK || h.sess.State() != session.StateUnsealed {
		t.Fatalf("unseal after the wait: %d\n%s", code, body)
	}

	h.sess.Seal()
	failFree(5)
	throttled("60")
}

func TestLoginThrottle(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	h := setup(t, func(s *admin.Server) { admin.SetClock(s, clk.now) })
	_, csrf := h.page(t)

	origin := map[string]string{"Sec-Fetch-Site": "same-origin"}
	wrong := url.Values{"csrf": {csrf}, "username": {h.env.Username}, "password": {"wrong"}}

	for i := range 5 {
		if code, body, _ := h.send(t, http.MethodPost, "/login", "", wrong, origin); code != http.StatusOK || !strings.Contains(body, `class="flash error"`) {
			t.Fatalf("free failure %d: %d\n%s", i+1, code, body)
		}
	}

	before := h.env.Requests()
	right := url.Values{"csrf": {csrf}, "username": {h.env.Username}, "password": {string(h.env.Password)}}

	code, _, hdr := h.send(t, http.MethodPost, "/login", "", right, origin)
	if code != http.StatusTooManyRequests || hdr.Get("Retry-After") != "60" {
		t.Fatalf("sixth login: %d %q", code, hdr.Get("Retry-After"))
	}

	if got := h.env.Requests(); got != before || h.sess.State() != session.StateLoggedOut {
		t.Fatalf("a throttled login reached Proton (%d requests) or logged in (%q)", got-before, h.sess.State())
	}

	// Steps that test no secret are not throttled.
	if code, _, _ := h.send(t, http.MethodPost, "/login/cancel", "", url.Values{"csrf": {csrf}}, origin); code != http.StatusOK {
		t.Errorf("cancel while throttled: %d", code)
	}

	clk.add(time.Minute)

	if code, _, _ := h.send(t, http.MethodPost, "/login", "", right, origin); code != http.StatusOK || h.sess.State() != session.StateUnsealed {
		t.Fatalf("login after the wait: %d %q", code, h.sess.State())
	}
}
