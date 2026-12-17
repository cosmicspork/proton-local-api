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

// TestEndToEndWrites runs the real wiring with writes allowed through the
// environment: a created event is in the next read straight away, through
// the event loop tick that follows the write, and a draft saves.
func TestEndToEndWrites(t *testing.T) {
	env := protontest.New(t)
	cal := env.AddCalendar(t, "Home", env.AddressKeyRing(t))

	short, err := os.MkdirTemp("", "pla")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })

	socket := filepath.Join(short, "api.sock")
	args := []string{
		"--state-dir", t.TempDir(), "--socket", socket, "--admin-listen", "127.0.0.1:0",
		"--host-url", env.URL(), "--app-version", protontest.AppVersion, "--rate", "20", "--burst", "50",
	}
	getenv := func(k string) string {
		if k == "PROTON_LOCAL_API_ALLOW_WRITES" {
			return "true"
		}

		return ""
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan map[string]string, 1)
	done := make(chan error, 1)

	go func() { done <- run(ctx, args, getenv, func(a map[string]string) { readyCh <- a }) }()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
	})

	var admin string

	select {
	case a := <-readyCh:
		admin = a["admin"]
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("service did not become ready")
	}

	unix := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}

	do := func(c *http.Client, method, u, contentType, body string, hdr map[string]string) (int, string) {
		t.Helper()

		req, _ := http.NewRequest(method, u, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}

		for k, v := range hdr {
			req.Header.Set(k, v)
		}

		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		b, _ := io.ReadAll(res.Body)

		return res.StatusCode, string(b)
	}

	_, page := do(http.DefaultClient, http.MethodGet, "http://"+admin+"/", "", "", nil)
	if !strings.Contains(page, "on: drafts, labels, Archive and calendar events (never sends or deletes)") {
		t.Fatalf("admin page does not show writes on:\n%s", page)
	}

	csrf := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(page)
	form := url.Values{"username": {env.Username}, "password": {string(env.Password)}, "csrf": {csrf[1]}}

	if _, body := do(http.DefaultClient, http.MethodPost, "http://"+admin+"/login", "application/x-www-form-urlencoded", form.Encode(),
		map[string]string{"Origin": "http://" + admin}); !strings.Contains(body, "Logged in and unsealed.") {
		t.Fatalf("login:\n%s", body)
	}

	events := "http://local/v1/calendars/" + cal.ID + "/events"
	week := events + "?start=2026-12-14&end=2026-12-21&tz=America/St_Johns"

	if code, body := do(unix, http.MethodGet, week, "", "", nil); code != http.StatusOK || !strings.Contains(body, `"occurrences": []`) {
		t.Fatalf("first read: %d %s", code, body)
	}

	if code, body := do(unix, http.MethodPost, events, "application/json",
		`{"summary":"Dentist","start":"2026-12-16T10:00","end":"2026-12-16T11:00","tz":"America/St_Johns"}`, nil); code != http.StatusCreated {
		t.Fatalf("create event: %d %s", code, body)
	}

	env.Calendars.ResetRequests()

	if code, body := do(unix, http.MethodGet, week, "", "", nil); code != http.StatusOK || !strings.Contains(body, `"summary": "Dentist"`) {
		t.Fatalf("read after create: %d %s", code, body)
	}

	if reqs := env.Calendars.Requests(); len(reqs) != 0 {
		t.Fatalf("the read after a create went to Proton: %v", reqs)
	}

	if code, body := do(unix, http.MethodPost, "http://local/v1/mail/drafts", "application/json",
		`{"from":"`+env.Email+`","to":[{"address":"ana@example.com"}],"subject":"Hi","text":"Hello"}`, nil); code != http.StatusCreated || !strings.Contains(body, `"verification": "verified"`) {
		t.Fatalf("create draft: %d %s", code, body)
	}

	if sends := env.SendRequests(); len(sends) != 0 {
		t.Fatalf("send requests: %v", sends)
	}
}
