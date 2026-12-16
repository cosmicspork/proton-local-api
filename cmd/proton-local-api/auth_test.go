package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/protontest"
)

// startService runs the service with args and returns its listeners'
// addresses; it stops when the test ends.
func startService(t *testing.T, args []string) map[string]string {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan map[string]string, 1)
	done := make(chan error, 1)

	go func() {
		done <- run(ctx, args, func(string) string { return "" }, func(a map[string]string) { readyCh <- a })
	}()

	select {
	case addrs := <-readyCh:
		t.Cleanup(func() {
			cancel()

			if err := <-done; err != nil {
				t.Errorf("run: %v", err)
			}
		})

		return addrs
	case err := <-done:
		cancel()
		t.Fatalf("run exited early: %v", err)
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("service did not become ready")
	}

	return nil
}

func request(t *testing.T, method, u, token string) (int, string) {
	t.Helper()

	req, _ := http.NewRequest(method, u, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")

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

// TestTCPAuth runs the real wiring with configured API and write tokens, and
// with --insecure-no-auth, and checks that a listener off loopback without a
// configured token never starts.
func TestTCPAuth(t *testing.T) {
	env := protontest.New(t)

	const (
		apiToken   = "configured-api-token-0123456789abcdef"
		writeToken = "configured-write-token-0123456789abcd"
	)

	dir := t.TempDir()
	apiFile, writeFile := filepath.Join(dir, "api"), filepath.Join(dir, "write")

	for p, tok := range map[string]string{apiFile: apiToken, writeFile: writeToken} {
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	base := func(stateDir string) []string {
		return []string{
			"--state-dir", stateDir, "--socket", "", "--admin-listen", "127.0.0.1:0",
			"--host-url", env.URL(), "--app-version", protontest.AppVersion,
		}
	}

	t.Run("off loopback without a configured token", func(t *testing.T) {
		stateDir := t.TempDir()

		err := run(context.Background(), append(base(stateDir), "--api-listen", "0.0.0.0:0"), func(string) string { return "" }, nil)
		if err == nil || !strings.Contains(err.Error(), "off loopback") {
			t.Fatalf("got %v", err)
		}

		if _, err := os.Stat(filepath.Join(stateDir, "api-token")); !os.IsNotExist(err) {
			t.Fatalf("api-token generated: %v", err)
		}
	})

	t.Run("configured tokens", func(t *testing.T) {
		stateDir := t.TempDir()
		addrs := startService(t, append(base(stateDir), "--api-listen", "127.0.0.1:0",
			"--api-token-file", apiFile, "--write-token-file", writeFile))
		tcp := "http://" + addrs["api (tcp)"]

		for _, c := range []struct {
			name, method, path, token string
			want                      int
		}{
			{"read without token", http.MethodGet, "/v1/status", "", http.StatusUnauthorized},
			{"read with API token", http.MethodGet, "/v1/status", apiToken, http.StatusOK},
			{"read with write token", http.MethodGet, "/v1/status", writeToken, http.StatusUnauthorized},
			{"stream with API token", http.MethodGet, "/v1/events", apiToken, http.StatusLocked},
			{"write with API token", http.MethodPost, "/v1/mail/drafts", apiToken, http.StatusUnauthorized},
			{"write with write token", http.MethodPost, "/v1/mail/drafts", writeToken, http.StatusForbidden},
		} {
			if code, body := request(t, c.method, tcp+c.path, c.token); code != c.want {
				t.Errorf("%s: %d %s", c.name, code, body)
			}
		}

		if _, err := os.Stat(filepath.Join(stateDir, "api-token")); !os.IsNotExist(err) {
			t.Fatalf("api-token generated though a token is configured: %v", err)
		}

		if _, page := request(t, http.MethodGet, "http://"+addrs["admin"]+"/", ""); strings.Contains(page, "answers without a token") {
			t.Fatal("admin page warns with a token configured")
		}
	})

	t.Run("insecure no auth", func(t *testing.T) {
		addrs := startService(t, append(base(t.TempDir()), "--api-listen", "127.0.0.1:0", "--insecure-no-auth"))
		tcp := "http://" + addrs["api (tcp)"]

		if code, body := request(t, http.MethodGet, tcp+"/v1/status", ""); code != http.StatusOK {
			t.Fatalf("read without token: %d %s", code, body)
		}

		_, page := request(t, http.MethodGet, "http://"+addrs["admin"]+"/", "")
		if !strings.Contains(page, "The data API on "+addrs["api (tcp)"]+" answers without a token (--insecure-no-auth)") {
			t.Fatalf("admin page lacks the warning:\n%s", page)
		}
	})
}

// TestAdminTokenWiring runs the real wiring with an admin token, and checks
// that the admin page never starts off loopback without one or with the
// generated API token.
func TestAdminTokenWiring(t *testing.T) {
	env := protontest.New(t)

	const adminToken = "configured-admin-token-0123456789abcd"

	tokenFile := filepath.Join(t.TempDir(), "admin")
	if err := os.WriteFile(tokenFile, []byte(adminToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	base := func(stateDir string) []string {
		return []string{
			"--state-dir", stateDir, "--socket", "", "--api-listen", "127.0.0.1:0",
			"--host-url", env.URL(), "--app-version", protontest.AppVersion,
		}
	}

	t.Run("off loopback without an admin token", func(t *testing.T) {
		err := run(context.Background(), append(base(t.TempDir()), "--admin-listen", "0.0.0.0:0"), func(string) string { return "" }, nil)
		if err == nil || !strings.Contains(err.Error(), "--admin-listen") || !strings.Contains(err.Error(), "off loopback") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("same as the generated API token", func(t *testing.T) {
		stateDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stateDir, "api-token"), []byte(adminToken+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		err := run(context.Background(), append(base(stateDir), "--admin-listen", "127.0.0.1:0", "--admin-token-file", tokenFile), func(string) string { return "" }, nil)
		if err == nil || !strings.Contains(err.Error(), "admin token must differ") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("admin token", func(t *testing.T) {
		addrs := startService(t, append(base(t.TempDir()), "--admin-listen", "127.0.0.1:0", "--admin-token-file", tokenFile))
		page := "http://" + addrs["admin"] + "/"

		res, err := http.Get(page)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()

		if res.StatusCode != http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") != `Basic realm="proton-local-api admin"` {
			t.Fatalf("without credentials: %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
		}

		req, _ := http.NewRequest(http.MethodGet, page, nil)
		req.SetBasicAuth("any", adminToken)

		if res, err = http.DefaultClient.Do(req); err != nil {
			t.Fatal(err)
		}
		res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Fatalf("with the admin token: %d", res.StatusCode)
		}

		// The data API does not take the admin token.
		if code, _ := request(t, http.MethodGet, "http://"+addrs["api (tcp)"]+"/v1/status", adminToken); code != http.StatusUnauthorized {
			t.Fatalf("data API with the admin token: %d", code)
		}
	})
}
