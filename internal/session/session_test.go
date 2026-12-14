package session_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/protontest"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

func newManager(t *testing.T, env *protontest.Env, st *store.Store) *session.Manager {
	t.Helper()

	m, err := session.New(session.Config{
		AppVersion:        protontest.AppVersion,
		UserAgent:         "proton-local-api-test",
		HostURL:           env.URL(),
		RequestsPerSecond: 1000,
		Burst:             1000,
	}, st)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(m.Close)

	return m
}

func openStore(t *testing.T) *store.Store {
	t.Helper()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return st
}

func TestNewRequiresAppVersion(t *testing.T) {
	if _, err := session.New(session.Config{}, openStore(t)); err == nil {
		t.Fatal("expected an error without an app version")
	}
}

func TestLoginRestartUnseal(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)

	m := newManager(t, env, st)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m.State(); got != session.StateLoggedOut {
		t.Fatalf("fresh state %q", got)
	}

	if _, _, err := m.Unsealed(); !errors.Is(err, session.ErrLoggedOut) {
		t.Fatalf("Unsealed before login: %v", err)
	}

	state, err := m.Login(ctx, env.Username, env.Password, "")
	if err != nil {
		t.Fatal(err)
	}

	// The fake user is a one-password account, so login unseals.
	if state != session.StateUnsealed {
		t.Fatalf("after login: %q", state)
	}

	_, keys, err := m.Unsealed()
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := keys.AddrKRs[env.AddrID]; !ok {
		t.Fatal("address keyring not unlocked")
	}

	saved, err := st.LoadSession()
	if err != nil || saved == nil {
		t.Fatalf("session not saved: %v", err)
	}

	if saved.Username != env.Username || saved.UserID != env.UserID {
		t.Fatalf("saved session %+v", saved)
	}

	if len(saved.KeySalts) == 0 {
		t.Fatal("key salts were not saved at login")
	}

	// Simulate a restart: a new manager over the same state directory. Like
	// Proton, the fake now refuses key salts to the refreshed session, so the
	// unseal below must use the saved ones.
	m.Close()
	env.RefuseKeySalts(true)

	m2 := newManager(t, env, st)
	if err := m2.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m2.State(); got != session.StateSealed {
		t.Fatalf("after restart: %q", got)
	}

	if !m2.Status().Online {
		t.Fatal("saved session was not refreshed at start")
	}

	rotated, _ := st.LoadSession()
	if rotated.RefreshToken == saved.RefreshToken {
		t.Fatal("refresh token from start-up refresh was not persisted")
	}

	if _, _, err := m2.Unsealed(); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("Unsealed while sealed: %v", err)
	}

	if err := m2.Unseal(ctx, []byte("wrong")); !errors.Is(err, session.ErrBadMailboxPassword) {
		t.Fatalf("wrong password: %v", err)
	}

	if got := m2.State(); got != session.StateSealed {
		t.Fatalf("wrong password changed state to %q", got)
	}

	if err := m2.Unseal(ctx, env.Password); err != nil {
		t.Fatal(err)
	}

	if got := m2.State(); got != session.StateUnsealed {
		t.Fatalf("after unseal: %q", got)
	}

	sealed := false
	m2.OnSeal(func() { sealed = true })
	m2.Seal()

	if got := m2.State(); got != session.StateSealed || !sealed {
		t.Fatalf("after seal: %q, hook ran %v", got, sealed)
	}
}

func TestMidSessionRefreshIsPersisted(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)
	m := newManager(t, env, st)

	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	before, _ := st.LoadSession()

	env.Server.SetAuthLife(time.Second)
	time.Sleep(1500 * time.Millisecond)

	client, _, err := m.Unsealed()
	if err != nil {
		t.Fatal(err)
	}

	// The access token has expired, so this request gets a 401, refreshes and
	// retries; the auth handler must save the new refresh token.
	if _, err := client.GetUser(ctx); err != nil {
		t.Fatal(err)
	}

	after, _ := st.LoadSession()
	if after.RefreshToken == before.RefreshToken {
		t.Fatal("rotated refresh token was not saved")
	}
}

func TestRevoke(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)
	m := newManager(t, env, st)

	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	saved, _ := st.LoadSession()

	if err := m.Revoke(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m.State(); got != session.StateLoggedOut {
		t.Fatalf("after revoke: %q", got)
	}

	if s, _ := st.LoadSession(); s != nil {
		t.Fatal("session file survived revoke")
	}

	// The old refresh token must be dead at Proton too.
	if err := st.SaveSession(*saved); err != nil {
		t.Fatal(err)
	}

	m2 := newManager(t, env, st)
	if err := m2.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m2.State(); got != session.StateLoggedOut {
		t.Fatalf("revoked session restored as %q", got)
	}

	if s, _ := st.LoadSession(); s != nil {
		t.Fatal("rejected session was not removed")
	}
}

func TestDeauthFromProtonLogsOut(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)
	m := newManager(t, env, st)

	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if err := env.Server.RevokeUser(env.UserID); err != nil {
		t.Fatal(err)
	}

	client, _, err := m.Unsealed()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := client.GetUser(ctx); err == nil {
		t.Fatal("request succeeded on a revoked session")
	}

	if got := m.State(); got != session.StateLoggedOut {
		t.Fatalf("after deauth: %q", got)
	}

	if s, _ := st.LoadSession(); s != nil {
		t.Fatal("session file survived deauth")
	}
}

func TestLoginTwiceRefused(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	m := newManager(t, env, openStore(t))

	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Login(ctx, env.Username, env.Password, ""); !errors.Is(err, session.ErrWrongState) {
		t.Fatalf("second login: %v", err)
	}
}

func TestWrongLoginPassword(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)
	m := newManager(t, env, st)

	if _, err := m.Login(ctx, env.Username, []byte("nope"), ""); err == nil {
		t.Fatal("login with wrong password succeeded")
	}

	if got := m.State(); got != session.StateLoggedOut {
		t.Fatalf("state %q", got)
	}

	if s, _ := st.LoadSession(); s != nil {
		t.Fatal("failed login saved a session")
	}
}

func TestHumanVerification(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)
	m := newManager(t, env, st)

	env.RequireHumanVerification("hv-token-1")

	_, err := m.Login(ctx, env.Username, env.Password, "")
	if !errors.Is(err, session.ErrHumanVerification) {
		t.Fatalf("first login: %v", err)
	}

	want := "https://verify.proton.me/?methods=captcha&token=hv-token-1"
	if got := m.HumanVerificationURL(); got != want {
		t.Fatalf("verification URL %q, want %q", got, want)
	}

	if strings.Contains(fmt.Sprint(m.Status()), "hv-token-1") {
		t.Fatal("status exposes the verification token")
	}

	// Not yet completed in the browser: Proton asks again, and the login
	// stays held for another try.
	if _, err := m.ContinueLogin(ctx); !errors.Is(err, session.ErrHumanVerification) {
		t.Fatalf("unsolved continue: %v", err)
	}

	env.SolveHumanVerification()

	if _, err := m.ContinueLogin(ctx); err != nil {
		t.Fatalf("continue after verification: %v", err)
	}

	if got := m.State(); got != session.StateUnsealed {
		t.Fatalf("state %q", got)
	}

	if m.HumanVerificationURL() != "" {
		t.Fatal("verification still pending after login")
	}

	if _, err := m.ContinueLogin(ctx); !errors.Is(err, session.ErrWrongState) {
		t.Fatalf("second continue: %v", err)
	}
}

func TestHumanVerificationCancel(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	m := newManager(t, env, openStore(t))

	env.RequireHumanVerification("hv-token-3")

	if _, err := m.Login(ctx, env.Username, env.Password, ""); !errors.Is(err, session.ErrHumanVerification) {
		t.Fatalf("login: %v", err)
	}

	m.CancelLogin()

	if m.HumanVerificationURL() != "" {
		t.Fatal("verification still pending after cancel")
	}

	env.SolveHumanVerification()

	if _, err := m.ContinueLogin(ctx); !errors.Is(err, session.ErrWrongState) {
		t.Fatalf("continue after cancel: %v", err)
	}
}

func TestGetAndHooks(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	m := newManager(t, env, openStore(t))

	var unseals, wipes int

	m.OnUnseal(func() { unseals++ })
	m.OnWipe(func() { wipes++ })

	if err := m.Get(ctx, "/core/v4/events/latest", nil, &struct{}{}); !errors.Is(err, session.ErrLoggedOut) {
		t.Fatalf("logged out: %v", err)
	}

	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	if unseals != 1 {
		t.Fatalf("unseal hooks ran %d times", unseals)
	}

	var latest struct{ EventID string }
	if err := m.Get(ctx, "/core/v4/events/latest", nil, &latest); err != nil || latest.EventID == "" {
		t.Fatalf("Get: %v %+v", err, latest)
	}

	// A cancelled request fails; it must not crash go-proton-api's retry.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	if err := m.Get(cancelled, "/core/v4/events/latest", nil, &latest); err == nil {
		t.Fatal("cancelled request succeeded")
	}

	if err := m.WipeCache(); err != nil {
		t.Fatal(err)
	}

	if wipes != 1 || unseals != 2 {
		t.Fatalf("wipe while unsealed: wipes %d, unseals %d", wipes, unseals)
	}

	m.Seal()

	if err := m.Get(ctx, "/core/v4/events/latest", nil, &latest); !errors.Is(err, session.ErrSealed) {
		t.Fatalf("sealed: %v", err)
	}

	if err := m.WipeCache(); err != nil {
		t.Fatal(err)
	}

	if wipes != 2 || unseals != 2 {
		t.Fatalf("wipe while sealed: wipes %d, unseals %d", wipes, unseals)
	}
}

func TestUnsealWithoutSavedSaltsAsksForLogin(t *testing.T) {
	ctx := context.Background()
	env := protontest.New(t)
	st := openStore(t)

	m := newManager(t, env, st)
	if _, err := m.Login(ctx, env.Username, env.Password, ""); err != nil {
		t.Fatal(err)
	}

	m.Close()

	// A session saved before salts were kept.
	saved, err := st.LoadSession()
	if err != nil {
		t.Fatal(err)
	}

	saved.KeySalts = nil
	if err := st.SaveSession(*saved); err != nil {
		t.Fatal(err)
	}

	env.RefuseKeySalts(true)

	m2 := newManager(t, env, st)
	if err := m2.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if err := m2.Unseal(ctx, env.Password); !errors.Is(err, session.ErrSaltsNeedLogin) {
		t.Fatalf("unseal without salts: %v", err)
	}

	if got := m2.State(); got != session.StateSealed {
		t.Fatalf("state %q", got)
	}
}
