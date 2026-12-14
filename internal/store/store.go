// Package store keeps the service's small on-disk state: the session's refresh
// token and the local API token. Nothing here is ever a key or a password.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Session is everything persisted about the Proton session. The refresh token
// is the only secret, and it rotates on every refresh.
type Session struct {
	UserID       string `json:"user_id"`
	UID          string `json:"uid"`
	RefreshToken string `json:"refresh_token"`
	Username     string `json:"username,omitempty"`
	// PasswordMode is go-proton-api's PasswordMode (1 one-password, 2 two-password).
	PasswordMode int `json:"password_mode,omitempty"`
	// KeySalts are the bcrypt salts of the user's keys. Proton serves them only
	// to a freshly logged-in session, so they are kept for unsealing after a
	// restart. A salt unlocks nothing without the mailbox password.
	KeySalts []KeySalt `json:"key_salts,omitempty"`
}

// KeySalt is one key's salt as Proton returns it (base64).
type KeySalt struct {
	KeyID string `json:"key_id"`
	Salt  string `json:"salt"`
}

// Store reads and writes files in one state directory.
type Store struct {
	dir string
}

const (
	sessionFile  = "session.json"
	apiTokenFile = "api-token"
)

// Open creates the state directory (0700) if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs its execute bit
		return nil, fmt.Errorf("restrict state dir: %w", err)
	}

	return &Store{dir: dir}, nil
}

// Dir is the state directory.
func (s *Store) Dir() string { return s.dir }

// LoadSession returns the saved session, or (nil, nil) when there is none.
func (s *Store) LoadSession() (*Session, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, sessionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	var sess Session
	if err := json.Unmarshal(b, &sess); err != nil {
		return nil, fmt.Errorf("parse %s: %w", sessionFile, err)
	}

	if sess.UID == "" || sess.RefreshToken == "" {
		return nil, fmt.Errorf("%s is missing uid or refresh token", sessionFile)
	}

	return &sess, nil
}

// SaveSession replaces the saved session atomically.
func (s *Store) SaveSession(sess Session) error {
	b, err := json.MarshalIndent(sess, "", "  ") //nolint:gosec // persisting the refresh token is the point; the file is 0600
	if err != nil {
		return err
	}

	return writeAtomic(filepath.Join(s.dir, sessionFile), b)
}

// DeleteSession removes the saved session. Missing is not an error.
func (s *Store) DeleteSession() error {
	err := os.Remove(filepath.Join(s.dir, sessionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// APIToken returns the bearer token loopback TCP readers must present,
// creating it on first use.
func (s *Store) APIToken() (string, error) {
	path := filepath.Join(s.dir, apiTokenFile)

	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return string(trimNewline(b)), nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}

	token := hex.EncodeToString(raw)
	if err := writeAtomic(path, []byte(token+"\n")); err != nil {
		return "", err
	}

	return token, nil
}

// CacheDir is where the encrypted local index will live.
func (s *Store) CacheDir() string { return filepath.Join(s.dir, "cache") }

// WipeCache removes the local index and anything else derived from mail or
// calendar data. The session is kept.
func (s *Store) WipeCache() error {
	return os.RemoveAll(s.CacheDir())
}

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}

	return b
}

// writeAtomic writes via a 0600 temp file in the same directory, syncs it, and
// renames it into place, so a crash never leaves a torn refresh token.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)

	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}

	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}

	if err := f.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmp, path); err != nil {
		return err
	}

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}

	return nil
}
