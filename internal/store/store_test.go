package store

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSessionRoundTrip(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}

	if got, err := s.LoadSession(); err != nil || got != nil {
		t.Fatalf("empty store: got %v, %v", got, err)
	}

	want := Session{
		UserID: "u", UID: "uid", RefreshToken: "r1", Username: "a", PasswordMode: 1,
		KeySalts: []KeySalt{{KeyID: "k1", Salt: "c2FsdA=="}},
	}
	if err := s.SaveSession(want); err != nil {
		t.Fatal(err)
	}

	got, err := s.LoadSession()
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("got %+v, want %+v", *got, want)
	}

	info, err := os.Stat(filepath.Join(s.Dir(), sessionFile))
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("session.json mode %o, want 600", perm)
	}

	want.RefreshToken = "r2"
	if err := s.SaveSession(want); err != nil {
		t.Fatal(err)
	}

	if got, _ := s.LoadSession(); got.RefreshToken != "r2" {
		t.Fatalf("rotated token not saved: %q", got.RefreshToken)
	}

	entries, _ := os.ReadDir(s.Dir())
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}

	if err := s.DeleteSession(); err != nil {
		t.Fatal(err)
	}

	if got, _ := s.LoadSession(); got != nil {
		t.Fatal("session still present after delete")
	}

	if err := s.DeleteSession(); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

func TestLoadSessionRejectsIncomplete(t *testing.T) {
	s, _ := Open(t.TempDir())
	if err := os.WriteFile(filepath.Join(s.Dir(), sessionFile), []byte(`{"uid":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := s.LoadSession(); err == nil {
		t.Fatal("expected error for missing refresh token")
	}
}

func TestAPITokenStable(t *testing.T) {
	s, _ := Open(t.TempDir())

	a, err := s.APIToken()
	if err != nil {
		t.Fatal(err)
	}

	b, err := s.APIToken()
	if err != nil {
		t.Fatal(err)
	}

	if a != b || len(a) != 64 {
		t.Fatalf("token not stable or wrong length: %q %q", a, b)
	}
}
