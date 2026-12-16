package admin_test

import (
	"encoding/base64"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/cosmicspork/proton-local-api/internal/admin"
	"github.com/cosmicspork/proton-local-api/internal/session"
)

const adminToken = "admin-token-0123456789abcdef01234567"

func basic(user, password string) map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))}
}

// with returns hdr with extra added.
func with(hdr map[string]string, extra map[string]string) map[string]string {
	out := maps.Clone(hdr)
	maps.Copy(out, extra)

	return out
}

func TestAdminToken(t *testing.T) {
	h := setup(t, func(s *admin.Server) { s.WithToken(adminToken) })

	const challenge = `Basic realm="proton-local-api admin"`

	// Every failure answers alike: same status, challenge and body.
	var firstBody string

	for _, c := range []struct {
		name   string
		method string
		path   string
		hdr    map[string]string
	}{
		{"GET without credentials", http.MethodGet, "/", nil},
		{"GET with a wrong password", http.MethodGet, "/", basic("x", "wrong")},
		{"GET with the token as user name", http.MethodGet, "/", basic(adminToken, "")},
		{"GET with a token one character short", http.MethodGet, "/", basic("x", adminToken[:len(adminToken)-1])},
		{"GET with the token as a bearer", http.MethodGet, "/", map[string]string{"Authorization": "Bearer " + adminToken}},
		{"GET with a malformed header", http.MethodGet, "/", map[string]string{"Authorization": "Basic !!!"}},
		{"GET of an unknown path", http.MethodGet, "/style.css", nil},
		{"HEAD without credentials", http.MethodHead, "/", nil},
		{"POST without credentials", http.MethodPost, "/seal", nil},
		{"POST with a wrong password", http.MethodPost, "/revoke", basic("x", "wrong")},
	} {
		code, body, hdr := h.send(t, c.method, c.path, "", nil, c.hdr)
		if code != http.StatusUnauthorized || hdr.Get("WWW-Authenticate") != challenge {
			t.Errorf("%s: %d %q", c.name, code, hdr.Get("WWW-Authenticate"))
		}

		if c.method == http.MethodHead {
			continue
		}

		if firstBody == "" {
			firstBody = body
		} else if body != firstBody {
			t.Errorf("%s: body %q differs from %q", c.name, body, firstBody)
		}
	}

	// Any user name goes with the right password.
	var csrf string

	for _, user := range []string{"", "x", "operator"} {
		code, body, hdr := h.send(t, http.MethodGet, "/", "", nil, basic(user, adminToken))
		if code != http.StatusOK || hdr.Get("WWW-Authenticate") != "" {
			t.Fatalf("GET as %q: %d\n%s", user, code, body)
		}

		m := csrfRE.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no csrf token in page:\n%s", body)
		}

		csrf = m[1]
	}

	auth := basic("x", adminToken)
	sameOrigin := map[string]string{"Sec-Fetch-Site": "same-origin"}
	login := url.Values{"csrf": {csrf}, "username": {h.env.Username}, "password": {string(h.env.Password)}}

	// A POST with the form token but no admin token reaches nothing.
	before := h.env.Requests()

	if code, _, _ := h.send(t, http.MethodPost, "/login", "", login, sameOrigin); code != http.StatusUnauthorized {
		t.Fatalf("login without the admin token: %d", code)
	}

	if got := h.env.Requests(); got != before || h.sess.State() != session.StateLoggedOut {
		t.Fatalf("a login without the admin token reached Proton (%d requests) or logged in (%q)", got-before, h.sess.State())
	}

	// The cross-site and form token checks still apply with the admin token.
	for _, c := range []struct {
		name string
		form url.Values
		hdr  map[string]string
	}{
		{"cross-site", login, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "http://evil.example"}},
		{"cross Origin", login, map[string]string{"Origin": "http://evil.example"}},
		{"stale form token", url.Values{"csrf": {"0000"}, "username": {h.env.Username}, "password": {string(h.env.Password)}}, sameOrigin},
	} {
		if code, _, _ := h.send(t, http.MethodPost, "/login", "", c.form, with(auth, c.hdr)); code != http.StatusForbidden {
			t.Errorf("%s with the admin token: %d", c.name, code)
		}
	}

	if h.sess.State() != session.StateLoggedOut {
		t.Fatalf("a refused post logged in: %q", h.sess.State())
	}

	// So does the Host check, which comes first.
	if code, _, hdr := h.send(t, http.MethodGet, "/", "evil.example", nil, auth); code != http.StatusForbidden || hdr.Get("WWW-Authenticate") != "" {
		t.Errorf("foreign Host with the admin token: %d %q", code, hdr.Get("WWW-Authenticate"))
	}

	if code, _, _ := h.send(t, http.MethodGet, "/", "evil.example", nil, nil); code != http.StatusForbidden {
		t.Errorf("foreign Host without credentials: %d", code)
	}

	// With everything in place, the post goes through and the redirect back
	// to the page carries the credentials too.
	code, body, _ := h.send(t, http.MethodPost, "/login", "", login, with(auth, sameOrigin))
	if code != http.StatusOK || !strings.Contains(body, "Logged in and unsealed.") || h.sess.State() != session.StateUnsealed {
		t.Fatalf("login with the admin token: %d %q\n%s", code, h.sess.State(), body)
	}

	if code, _, _ := h.send(t, http.MethodPost, "/seal", "", url.Values{"csrf": {csrf}}, with(auth, sameOrigin)); code != http.StatusOK || h.sess.State() != session.StateSealed {
		t.Fatalf("seal with the admin token: %d %q", code, h.sess.State())
	}
}

// Without a token the page asks for no credentials, as before.
func TestAdminWithoutToken(t *testing.T) {
	h := setup(t)

	code, _, hdr := h.send(t, http.MethodGet, "/", "", nil, nil)
	if code != http.StatusOK || hdr.Get("WWW-Authenticate") != "" {
		t.Fatalf("GET: %d %q", code, hdr.Get("WWW-Authenticate"))
	}

	if code, _, _ := h.send(t, http.MethodGet, "/", "", nil, basic("x", "anything")); code != http.StatusOK {
		t.Fatalf("GET with stray credentials: %d", code)
	}
}
