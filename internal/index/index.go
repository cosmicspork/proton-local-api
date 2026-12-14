// Package index is the encrypted local index: keyed records in nested
// buckets, every value sealed with a random 256-bit index key. The key is
// stored only wrapped to the user's primary key (index.key), so the index
// opens only while the session is unsealed.
//
// Bucket names and record keys are stored in the clear. They must be opaque
// identifiers (Proton IDs, fixed names), never decrypted content.
package index

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	// KeyFile holds the index key, encrypted and signed to the user's primary key.
	KeyFile = "index.key"
	// DBFile is the bbolt database of sealed records.
	DBFile = "index.db"

	keySize = chacha20poly1305.KeySize
	format  = "v1"
)

var (
	// ErrClosed is returned by operations on a closed index.
	ErrClosed = errors.New("index is closed")
	// ErrCorrupt is returned when a record fails authentication.
	ErrCorrupt = errors.New("index record failed authentication")
)

// metaBucket holds the index's own records. A check value sealed with the
// key proves the database and the key belong together.
const (
	metaBucket = "\x00index"
	checkKey   = "check"
	checkValue = "proton-local-api index " + format
)

// Index is an open index. It is safe for concurrent use. Callers must not
// make network calls inside View or Update: Close waits for running
// transactions, and sealing must not wait on Proton.
type Index struct {
	mu   sync.RWMutex
	db   *bolt.DB
	seal *sealer
}

// Open opens the index in dir. userKR unwraps the index key; primary (one
// key of userKR) is what a new key is wrapped and signed to. When there is
// no key yet, or userKR cannot open or verify it (another account, a key
// since removed), Open discards whatever is in dir and starts a fresh index:
// it is a cache, and Proton holds the data.
func Open(dir string, userKR, primary *crypto.KeyRing) (*Index, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create index dir: %w", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs its execute bit
		return nil, fmt.Errorf("restrict index dir: %w", err)
	}

	key, err := unwrapKey(filepath.Join(dir, KeyFile), userKR)
	if err != nil {
		if err := Remove(dir); err != nil {
			return nil, err
		}

		if key, err = newKey(filepath.Join(dir, KeyFile), primary); err != nil {
			return nil, err
		}
	}

	defer clear(key)

	ix, err := openDB(dir, key)
	if errors.Is(err, ErrCorrupt) {
		// The database was sealed with another key. Start over with this one.
		if err := os.Remove(filepath.Join(dir, DBFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}

		ix, err = openDB(dir, key)
	}

	return ix, err
}

func openDB(dir string, key []byte) (*Index, error) {
	s, err := newSealer(key)
	if err != nil {
		return nil, err
	}

	db, err := bolt.Open(filepath.Join(dir, DBFile), 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open index database: %w", err)
	}

	ix := &Index{db: db, seal: s}

	err = ix.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket(metaBucket)
		if err != nil {
			return err
		}

		got, err := b.Get(checkKey)
		if err != nil {
			return err
		}

		if got == nil {
			return b.Put(checkKey, []byte(checkValue))
		}

		if subtle.ConstantTimeCompare(got, []byte(checkValue)) != 1 {
			return ErrCorrupt
		}

		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return ix, nil
}

// Remove deletes the index and its key from dir. Missing files are not an
// error. The index must be closed.
func Remove(dir string) error {
	for _, name := range []string{DBFile, KeyFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", name, err)
		}
	}

	return nil
}

// Close waits for running transactions, closes the database and drops the
// key. Go cannot promise the key's memory is overwritten; after Close it is
// unreachable.
func (ix *Index) Close() error {
	ix.mu.Lock()
	defer ix.mu.Unlock()

	if ix.db == nil {
		return nil
	}

	err := ix.db.Close()
	ix.db = nil
	ix.seal = nil

	return err
}

// View runs fn in a read-only transaction.
func (ix *Index) View(fn func(*Tx) error) error {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	if ix.db == nil {
		return ErrClosed
	}

	return ix.db.View(func(tx *bolt.Tx) error {
		return fn(&Tx{tx: tx, seal: ix.seal})
	})
}

// Update runs fn in a read-write transaction, committed if fn returns nil.
func (ix *Index) Update(fn func(*Tx) error) error {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	if ix.db == nil {
		return ErrClosed
	}

	return ix.db.Update(func(tx *bolt.Tx) error {
		return fn(&Tx{tx: tx, seal: ix.seal})
	})
}

// Tx is a transaction.
type Tx struct {
	tx   *bolt.Tx
	seal *sealer
}

// Bucket returns the bucket at path, or nil if it does not exist.
func (t *Tx) Bucket(path ...string) *Bucket {
	if len(path) == 0 {
		return nil
	}

	b := t.tx.Bucket([]byte(path[0]))
	for _, name := range path[1:] {
		if b == nil {
			return nil
		}

		b = b.Bucket([]byte(name))
	}

	if b == nil {
		return nil
	}

	return &Bucket{b: b, path: path, seal: t.seal}
}

// CreateBucket returns the bucket at path, creating it and its parents.
func (t *Tx) CreateBucket(path ...string) (*Bucket, error) {
	if len(path) == 0 {
		return nil, errors.New("empty bucket path")
	}

	b, err := t.tx.CreateBucketIfNotExists([]byte(path[0]))
	if err != nil {
		return nil, err
	}

	for _, name := range path[1:] {
		if b, err = b.CreateBucketIfNotExists([]byte(name)); err != nil {
			return nil, err
		}
	}

	return &Bucket{b: b, path: path, seal: t.seal}, nil
}

// DeleteBucket removes the bucket at path and everything in it. A missing
// bucket is not an error.
func (t *Tx) DeleteBucket(path ...string) error {
	if len(path) == 0 {
		return errors.New("empty bucket path")
	}

	name := []byte(path[len(path)-1])

	var err error
	if len(path) == 1 {
		err = t.tx.DeleteBucket(name)
	} else if parent := t.Bucket(path[:len(path)-1]...); parent != nil {
		err = parent.b.DeleteBucket(name)
	}

	if errors.Is(err, bolterrors.ErrBucketNotFound) {
		return nil
	}

	return err
}

// Bucket holds sealed records and nested buckets.
type Bucket struct {
	b    *bolt.Bucket
	path []string
	seal *sealer
}

// Get returns the record's value, or nil if there is none. A record that
// fails authentication (tampered, or moved from another key) is ErrCorrupt.
func (b *Bucket) Get(key string) ([]byte, error) {
	v := b.b.Get([]byte(key))
	if v == nil {
		return nil, nil
	}

	return b.seal.open(v, b.ad(key))
}

// Put seals value and stores it under key.
func (b *Bucket) Put(key string, value []byte) error {
	if key == "" {
		return errors.New("empty record key")
	}

	sealed, err := b.seal.seal(value, b.ad(key))
	if err != nil {
		return err
	}

	return b.b.Put([]byte(key), sealed)
}

// Delete removes a record. A missing record is not an error.
func (b *Bucket) Delete(key string) error {
	return b.b.Delete([]byte(key))
}

// ForEach calls fn with every record in key order, skipping nested buckets.
func (b *Bucket) ForEach(fn func(key string, value []byte) error) error {
	return b.b.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}

		plain, err := b.seal.open(v, b.ad(string(k)))
		if err != nil {
			return fmt.Errorf("record %q: %w", k, err)
		}

		return fn(string(k), plain)
	})
}

// Buckets returns the names of the nested buckets in key order.
func (b *Bucket) Buckets() []string {
	var names []string

	_ = b.b.ForEachBucket(func(k []byte) error {
		names = append(names, string(k))
		return nil
	})

	return names
}

// Len counts the records (not nested buckets) without opening them.
func (b *Bucket) Len() int {
	n := 0

	_ = b.b.ForEach(func(_, v []byte) error {
		if v != nil {
			n++
		}

		return nil
	})

	return n
}

// ad binds a sealed value to where it is stored, so a record cannot be
// moved to another key or bucket without failing authentication.
func (b *Bucket) ad(key string) []byte {
	return []byte(format + "\x00" + strings.Join(b.path, "\x00") + "\x00\x00" + key)
}

// GetJSON decodes the record at key into v. It reports whether there was one.
func GetJSON(b *Bucket, key string, v any) (bool, error) {
	raw, err := b.Get(key)
	if err != nil || raw == nil {
		return false, err
	}

	if err := json.Unmarshal(raw, v); err != nil {
		return false, fmt.Errorf("decode record %q: %w", key, err)
	}

	return true, nil
}

// PutJSON encodes v and stores it at key.
func PutJSON(b *Bucket, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}

	return b.Put(key, raw)
}

type sealer struct {
	aead cipher.AEAD
}

// newSealer uses XChaCha20-Poly1305: its 192-bit random nonces never need
// counting, however many records the index writes over its life.
func newSealer(key []byte) (*sealer, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}

	return &sealer{aead: aead}, nil
}

func (s *sealer) seal(plain, ad []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize(), s.aead.NonceSize()+len(plain)+s.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	return s.aead.Seal(nonce, nonce, plain, ad), nil
}

func (s *sealer) open(sealed, ad []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n+s.aead.Overhead() {
		return nil, ErrCorrupt
	}

	plain, err := s.aead.Open(nil, sealed[:n], sealed[n:], ad)
	if err != nil {
		return nil, ErrCorrupt
	}

	return plain, nil
}

// newKey makes a random index key and writes it encrypted and signed to
// primary.
func newKey(path string, primary *crypto.KeyRing) ([]byte, error) {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}

	plain := bytes.Clone(key)
	msg, err := primary.Encrypt(crypto.NewPlainMessage(plain), primary)
	clear(plain)

	if err != nil {
		clear(key)
		return nil, fmt.Errorf("wrap index key: %w", err)
	}

	armored, err := msg.GetArmored()
	if err != nil {
		clear(key)
		return nil, err
	}

	if err := writeAtomic(path, []byte(armored)); err != nil {
		clear(key)
		return nil, fmt.Errorf("write %s: %w", KeyFile, err)
	}

	return key, nil
}

// unwrapKey decrypts the index key and checks it was signed by one of the
// user's keys, so a planted key file (wrapped with the public key alone)
// is refused.
func unwrapKey(path string, userKR *crypto.KeyRing) ([]byte, error) {
	armored, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	msg, err := crypto.NewPGPMessageFromArmored(string(armored))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", KeyFile, err)
	}

	// verifyTime 0 skips expiry checks: the key that wrapped the index may
	// have expired since.
	plain, err := userKR.Decrypt(msg, userKR, 0)
	if err != nil {
		return nil, fmt.Errorf("unwrap %s: %w", KeyFile, err)
	}

	key := plain.GetBinary()
	if len(key) != keySize {
		clear(key)
		return nil, fmt.Errorf("%s holds a key of the wrong size", KeyFile)
	}

	return key, nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)

	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}

	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()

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

	return os.Rename(tmp, path)
}
