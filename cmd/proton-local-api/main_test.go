package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/protontest"
)

// TestEndToEnd runs the real wiring against the fake Proton: log in through
// the admin page, read calendar data over the Unix socket and loopback TCP,
// restart sealed, unseal, read again.
func TestEndToEnd(t *testing.T) {
	env := protontest.New(t)
	cal := env.AddCalendar(t, "Home", env.AddressKeyRing(t))
	cal.AddEvent(t, protontest.EventFixture{Props: `
UID:e2e@test
DTSTAMP:20261201T000000Z
DTSTART;TZID=America/St_Johns:20261216T100000
DTEND;TZID=America/St_Johns:20261216T110000
SUMMARY:Dentist
`})

	// Unix socket paths are limited to about 100 bytes, so keep it short.
	short, err := os.MkdirTemp("", "pla")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })

	stateDir := t.TempDir()
	socket := filepath.Join(short, "api.sock")

	args := []string{
		"--state-dir", stateDir,
		"--socket", socket,
		"--api-listen", "127.0.0.1:0",
		"--admin-listen", "127.0.0.1:0",
		"--host-url", env.URL(),
		"--app-version", protontest.AppVersion,
	}

	start := func() (map[string]string, func()) {
		ctx, cancel := context.WithCancel(context.Background())
		readyCh := make(chan map[string]string, 1)
		done := make(chan error, 1)

		go func() {
			done <- run(ctx, args, func(string) string { return "" }, func(a map[string]string) { readyCh <- a })
		}()

		select {
		case addrs := <-readyCh:
			return addrs, func() {
				cancel()

				if err := <-done; err != nil {
					t.Errorf("run: %v", err)
				}
			}
		case err := <-done:
			cancel()
			t.Fatalf("run exited early: %v", err)
		case <-time.After(30 * time.Second):
			cancel()
			t.Fatal("service did not become ready")
		}

		return nil, nil
	}

	unix := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}

	get := func(c *http.Client, u, token string) (int, string) {
		t.Helper()

		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		b, _ := io.ReadAll(res.Body)

		return res.StatusCode, string(b)
	}

	adminPost := func(admin, path string, form url.Values) string {
		t.Helper()

		_, page := get(http.DefaultClient, "http://"+admin+"/", "")

		m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("no csrf token:\n%s", page)
		}

		form.Set("csrf", m[1])

		req, _ := http.NewRequest(http.MethodPost, "http://"+admin+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://"+admin)

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		b, _ := io.ReadAll(res.Body)

		return string(b)
	}

	eventsPath := "/v1/calendars/" + cal.ID + "/events?start=2026-12-16&end=2026-12-17&tz=America/St_Johns&format=ics"

	addrs, stop := start()

	if code, body := get(unix, "http://local"+eventsPath, ""); code != http.StatusLocked {
		t.Fatalf("before login: %d %s", code, body)
	}

	if body := adminPost(addrs["admin"], "/login", url.Values{"username": {env.Username}, "password": {string(env.Password)}}); !strings.Contains(body, "Logged in and unsealed.") {
		t.Fatalf("login page:\n%s", body)
	}

	code, body := get(unix, "http://local"+eventsPath, "")
	if code != http.StatusOK || !strings.Contains(body, "SUMMARY:Dentist") || !strings.Contains(body, "DTSTART;TZID=America/St_Johns:20261216T100000") {
		t.Fatalf("events over socket: %d\n%s", code, body)
	}

	token, err := os.ReadFile(filepath.Join(stateDir, "api-token"))
	if err != nil {
		t.Fatal(err)
	}

	tcpBase := "http://" + addrs["api (tcp)"]

	if code, _ := get(http.DefaultClient, tcpBase+"/v1/calendars", ""); code != http.StatusUnauthorized {
		t.Fatalf("tcp without token: %d", code)
	}

	if code, body := get(http.DefaultClient, tcpBase+"/v1/calendars", strings.TrimSpace(string(token))); code != http.StatusOK || !strings.Contains(body, cal.ID) {
		t.Fatalf("tcp with token: %d %s", code, body)
	}

	info, err := os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %o", info.Mode().Perm())
	}

	stop()

	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}

	// Restart: the session comes back sealed.
	addrs, stop = start()
	defer stop()

	if code, body := get(unix, "http://local/v1/status", ""); code != http.StatusOK || !strings.Contains(body, `"state": "sealed"`) {
		t.Fatalf("status after restart: %d %s", code, body)
	}

	if code, body := get(unix, "http://local"+eventsPath, ""); code != http.StatusLocked || !strings.Contains(body, `"sealed"`) {
		t.Fatalf("events while sealed: %d %s", code, body)
	}

	if body := adminPost(addrs["admin"], "/unseal", url.Values{"password": {string(env.Password)}}); !strings.Contains(body, "Unsealed.") {
		t.Fatalf("unseal page:\n%s", body)
	}

	// The range was read before the restart, so the index answers it.
	env.Calendars.ResetRequests()

	if code, body := get(unix, "http://local"+eventsPath, ""); code != http.StatusOK || !strings.Contains(body, "SUMMARY:Dentist") {
		t.Fatalf("events after unseal: %d %s", code, body)
	}

	for _, req := range env.Calendars.Requests() {
		if strings.Contains(req, "/events?") {
			t.Errorf("range fetched again after restart: %s", req)
		}
	}

	for _, name := range []string{"session.json", "api-token"} {
		b, err := os.ReadFile(filepath.Join(stateDir, name))
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(b), "PRIVATE KEY") || strings.Contains(string(b), string(env.Password)) {
			t.Fatalf("%s holds key or password material", name)
		}
	}

	entries, _ := os.ReadDir(stateDir)
	for _, e := range entries {
		switch e.Name() {
		case "session.json", "api-token", "cache":
		default:
			t.Errorf("unexpected file in state dir: %s", e.Name())
		}
	}

	cached, _ := os.ReadDir(filepath.Join(stateDir, "cache"))
	for _, e := range cached {
		b, err := os.ReadFile(filepath.Join(stateDir, "cache", e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		switch {
		case e.Name() != "index.key" && e.Name() != "index.db":
			t.Errorf("unexpected file in cache: %s", e.Name())
		case strings.Contains(string(b), "Dentist") || strings.Contains(string(b), "PRIVATE KEY"):
			t.Errorf("%s holds plaintext", e.Name())
		}
	}
}
