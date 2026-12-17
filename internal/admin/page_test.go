package admin

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

func render(t *testing.T, v view) string {
	t.Helper()

	var b bytes.Buffer
	if err := page.Execute(&b, v); err != nil {
		t.Fatal(err)
	}

	return b.String()
}

func TestPageRendersEachStateVault(t *testing.T) {
	since := time.Date(2026, 12, 14, 9, 14, 31, 0, time.UTC)
	hv := "https://verify.proton.me/?methods=captcha&token=t"

	cases := []struct {
		view   string
		status session.Status
		hvURL  string
		want   []string
		absent []string
	}{
		{
			view:   "logged_out",
			status: session.Status{State: session.StateLoggedOut, Since: since},
			want:   []string{`Vault: logged out<`, `class="shackle closed"`, `action="/login"`, `id="username"`},
			absent: []string{`class="df"`, `action="/revoke"`},
		},
		{
			view:   "verify",
			status: session.Status{State: session.StateLoggedOut, Since: since},
			hvURL:  hv,
			want:   []string{`Vault: logged out, human verification pending`, `class="shackle closed"`, `class="df"`, `action="/login/continue"`, "waiting for human verification"},
			absent: []string{`action="/login"`},
		},
		{
			view:   "awaiting_2fa",
			status: session.Status{State: session.StateAwaiting2FA, Username: "operator", Online: true, Since: since},
			want:   []string{`Vault: awaiting 2FA code`, `class="shackle closed"`, `action="/2fa"`, `action="/revoke"`},
			absent: []string{`action="/seal"`},
		},
		{
			view:   "sealed",
			status: session.Status{State: session.StateSealed, Username: "operator", Online: true, Since: since},
			want:   []string{`Vault: sealed`, `class="shackle closed"`, `class="ln2"`, `action="/unseal"`, "not in memory"},
			absent: []string{`action="/seal"`, `class="lit"`},
		},
		{
			view:   "unsealed",
			status: session.Status{State: session.StateUnsealed, Username: "operator", Email: "operator@example.com", Online: true, Since: since},
			want:   []string{`Vault: unsealed`, `class="shackle open"`, `class="lit" style="--i:0"`, `action="/seal"`, `<dt>Calendar</dt><dd class="on">`},
			absent: []string{`class="keyhole"`, `action="/unseal"`},
		},
	}

	for _, c := range cases {
		t.Run(c.view, func(t *testing.T) {
			v := view{Status: c.status, CSRF: "abc", Version: "test", Listen: "127.0.0.1:4530", HVURL: c.hvURL}
			if v.View() != c.view {
				t.Fatalf("View() = %q, want %q", v.View(), c.view)
			}

			body := render(t, v)

			for _, w := range append(c.want, `<body data-view="`+c.view+`">`, `<section class="vault"`, `<svg class="lock"`, `<svg class="word"`, "127.0.0.1:4530") {
				if !strings.Contains(body, w) {
					t.Errorf("page lacks %q", w)
				}
			}

			for _, a := range append(c.absent, "<script", "data:", " src=", "url(http", "@import") {
				if strings.Contains(body, a) {
					t.Errorf("page has %q", a)
				}
			}
		})
	}
}

func TestPageFlashRoles(t *testing.T) {
	base := view{Status: session.Status{State: session.StateSealed}, CSRF: "abc"}

	base.Flash = &flash{Text: "Unsealed."}
	if body := render(t, base); !strings.Contains(body, `role="status"><span class="tag">ok</span>`) {
		t.Error("success flash is not a status")
	}

	base.Flash = &flash{Error: true, Text: "tick the box to confirm"}
	if body := render(t, base); !strings.Contains(body, `role="alert"><span class="tag">error</span>`) {
		t.Error("error flash is not an alert")
	}
}

func TestPageScrambleLabelsStayAccessible(t *testing.T) {
	body := render(t, view{Status: session.Status{State: session.StateUnsealed}, CSRF: "abc"})

	s := scramble("Revoke session")
	want := `<span class="lbl">Revoke session</span><span class="scr" aria-hidden="true" data-label="Revoke session" data-s1="`
	if !strings.Contains(body, want) {
		t.Fatalf("revoke button lacks its label pair:\n%s", body)
	}

	if strings.Contains(body, ">"+s.Frames[0]+"<") {
		t.Error("a scramble frame appears as text content, where assistive tech would read it")
	}
}

func TestPageShowsWriteGate(t *testing.T) {
	off := render(t, view{Status: session.Status{State: session.StateUnsealed}, CSRF: "abc"})
	if !strings.Contains(off, "off (start with --allow-writes)") {
		t.Error("writes off is not shown")
	}

	on := render(t, view{Status: session.Status{State: session.StateUnsealed, WritesEnabled: true}, CSRF: "abc"})
	if !strings.Contains(on, "on: drafts, labels, Archive and calendar events (never sends or deletes)") {
		t.Error("writes on is not shown")
	}
}

func TestPageWarnsOfNoAuthAPI(t *testing.T) {
	off := render(t, view{Status: session.Status{State: session.StateUnsealed}, CSRF: "abc"})
	if strings.Contains(off, "answers without a token") {
		t.Error("warning shown without a no-auth listener")
	}

	on := render(t, view{Status: session.Status{State: session.StateUnsealed}, CSRF: "abc", NoAuthAPI: "10.0.0.7:4531"})
	if !strings.Contains(on, `<span class="tag">warning</span><span>The data API on 10.0.0.7:4531 answers without a token (--insecure-no-auth).`) {
		t.Errorf("no-auth warning missing:\n%s", on)
	}
}
