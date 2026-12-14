package index_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	bolt "go.etcd.io/bbolt"

	"github.com/cosmicspork/proton-local-api/internal/index"
)

func keyRing(t *testing.T, name string) *crypto.KeyRing {
	t.Helper()

	key, err := crypto.GenerateKey(name, name+"@example.com", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}

	kr, err := crypto.NewKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}

	return kr
}

func open(t *testing.T, dir string, kr *crypto.KeyRing) *index.Index {
	t.Helper()

	ix, err := index.Open(dir, kr, kr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ix.Close() })

	return ix
}

func put(t *testing.T, ix *index.Index, key, value string, path ...string) {
	t.Helper()

	err := ix.Update(func(tx *index.Tx) error {
		b, err := tx.CreateBucket(path...)
		if err != nil {
			return err
		}

		return b.Put(key, []byte(value))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, ix *index.Index, key string, path ...string) (string, error) {
	t.Helper()

	var out []byte

	err := ix.View(func(tx *index.Tx) error {
		b := tx.Bucket(path...)
		if b == nil {
			return nil
		}

		var err error
		out, err = b.Get(key)

		return err
	})

	return string(out), err
}

func TestRoundTripAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	kr := keyRing(t, "user")

	ix, err := index.Open(dir, kr, kr)
	if err != nil {
		t.Fatal(err)
	}

	put(t, ix, "ev1", "Dentist at 10", "calendar", "cal-1", "events")

	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := get(t, ix, "ev1", "calendar", "cal-1", "events"); !errors.Is(err, index.ErrClosed) {
		t.Fatalf("closed index read: %v", err)
	}

	ix = open(t, dir, kr)

	got, err := get(t, ix, "ev1", "calendar", "cal-1", "events")
	if err != nil || got != "Dentist at 10" {
		t.Fatalf("after reopen: %q, %v", got, err)
	}

	for _, name := range []string{index.KeyFile, index.DBFile} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}

		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", name, info.Mode().Perm())
		}
	}
}

func TestNothingPlaintextOnDisk(t *testing.T) {
	dir := t.TempDir()
	kr := keyRing(t, "user")
	ix := open(t, dir, kr)

	secret := "Meeting with the lawyer about the divorce"
	put(t, ix, "ev1", secret, "calendar", "cal-1", "events")

	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{index.KeyFile, index.DBFile} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(raw, []byte("divorce")) {
			t.Fatalf("%s holds plaintext", name)
		}
	}
}

func TestKeyWrappedToUserKey(t *testing.T) {
	dir := t.TempDir()
	kr := keyRing(t, "user")
	ix := open(t, dir, kr)
	put(t, ix, "k", "v", "b")
	_ = ix.Close()

	raw, err := os.ReadFile(filepath.Join(dir, index.KeyFile))
	if err != nil {
		t.Fatal(err)
	}

	msg, err := crypto.NewPGPMessageFromArmored(string(raw))
	if err != nil {
		t.Fatal(err)
	}

	plain, err := kr.Decrypt(msg, kr, 0)
	if err != nil {
		t.Fatalf("index.key does not open with the user key: %v", err)
	}

	if len(plain.GetBinary()) != 32 {
		t.Fatalf("index key is %d bytes", len(plain.GetBinary()))
	}
}

func TestOtherAccountStartsFresh(t *testing.T) {
	dir := t.TempDir()

	ix := open(t, dir, keyRing(t, "alice"))
	put(t, ix, "k", "alice's", "b")
	_ = ix.Close()

	ix = open(t, dir, keyRing(t, "bob"))

	got, err := get(t, ix, "k", "b")
	if err != nil || got != "" {
		t.Fatalf("bob sees %q, %v", got, err)
	}
}

func TestPlantedKeyIsRefused(t *testing.T) {
	dir := t.TempDir()
	kr := keyRing(t, "user")
	ix := open(t, dir, kr)
	put(t, ix, "k", "v", "b")
	_ = ix.Close()

	// Someone with only the public key wraps a key they know, unsigned.
	pub, err := kr.GetKey(0)
	if err != nil {
		t.Fatal(err)
	}

	pubOnly, err := pub.ToPublic()
	if err != nil {
		t.Fatal(err)
	}

	pubKR, err := crypto.NewKeyRing(pubOnly)
	if err != nil {
		t.Fatal(err)
	}

	known := bytes.Repeat([]byte{7}, 32)

	msg, err := pubKR.Encrypt(crypto.NewPlainMessage(known), nil)
	if err != nil {
		t.Fatal(err)
	}

	armored, _ := msg.GetArmored()
	if err := os.WriteFile(filepath.Join(dir, index.KeyFile), []byte(armored), 0o600); err != nil {
		t.Fatal(err)
	}

	ix = open(t, dir, kr)

	if got, _ := get(t, ix, "k", "b"); got != "" {
		t.Fatal("old records survived a replaced key")
	}

	raw, _ := os.ReadFile(filepath.Join(dir, index.KeyFile))
	if string(raw) == armored {
		t.Fatal("the planted key was kept")
	}
}

func TestTamperedRecordFails(t *testing.T) {
	dir := t.TempDir()
	kr := keyRing(t, "user")
	ix := open(t, dir, kr)
	put(t, ix, "a", "first", "b")
	put(t, ix, "z", "second", "b")
	_ = ix.Close()

	// Move z's sealed value under a: authentication binds it to its key.
	db, err := bolt.Open(filepath.Join(dir, index.DBFile), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}

	err = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("b"))
		return b.Put([]byte("a"), bytes.Clone(b.Get([]byte("z"))))
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = db.Close()

	ix = open(t, dir, kr)

	if _, err := get(t, ix, "a", "b"); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("swapped record: %v", err)
	}
}

func TestBucketsAndDelete(t *testing.T) {
	ix := open(t, t.TempDir(), keyRing(t, "user"))

	put(t, ix, "e1", "one", "calendar", "c1", "events")
	put(t, ix, "e2", "two", "calendar", "c1", "events")
	put(t, ix, "e1", "other", "calendar", "c2", "events")
	put(t, ix, "meta", "m", "calendar", "c1")

	err := ix.View(func(tx *index.Tx) error {
		cal := tx.Bucket("calendar")
		if got := cal.Buckets(); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
			t.Errorf("buckets: %v", got)
		}

		events := tx.Bucket("calendar", "c1", "events")
		if events.Len() != 2 {
			t.Errorf("len %d", events.Len())
		}

		var keys []string

		err := tx.Bucket("calendar", "c1").ForEach(func(k string, _ []byte) error {
			keys = append(keys, k)
			return nil
		})
		if len(keys) != 1 || keys[0] != "meta" {
			t.Errorf("ForEach should skip nested buckets: %v", keys)
		}

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	err = ix.Update(func(tx *index.Tx) error {
		if err := tx.DeleteBucket("calendar", "c1"); err != nil {
			return err
		}

		if err := tx.DeleteBucket("calendar", "missing"); err != nil {
			return err
		}

		return tx.Bucket("calendar", "c2", "events").Delete("e1")
	})
	if err != nil {
		t.Fatal(err)
	}

	if got, _ := get(t, ix, "e1", "calendar", "c1", "events"); got != "" {
		t.Fatal("deleted bucket still readable")
	}

	if got, _ := get(t, ix, "e1", "calendar", "c2", "events"); got != "" {
		t.Fatal("deleted record still readable")
	}
}

func TestJSONHelpers(t *testing.T) {
	ix := open(t, t.TempDir(), keyRing(t, "user"))

	type rec struct{ N int }

	err := ix.Update(func(tx *index.Tx) error {
		b, err := tx.CreateBucket("b")
		if err != nil {
			return err
		}

		return index.PutJSON(b, "k", rec{N: 3})
	})
	if err != nil {
		t.Fatal(err)
	}

	err = ix.View(func(tx *index.Tx) error {
		var r rec

		ok, err := index.GetJSON(tx.Bucket("b"), "k", &r)
		if err != nil || !ok || r.N != 3 {
			t.Errorf("GetJSON: %v %v %+v", ok, err, r)
		}

		ok, err = index.GetJSON(tx.Bucket("b"), "missing", &r)
		if err != nil || ok {
			t.Errorf("missing: %v %v", ok, err)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRemove(t *testing.T) {
	dir := t.TempDir()
	ix := open(t, dir, keyRing(t, "user"))
	put(t, ix, "k", "v", "b")
	_ = ix.Close()

	if err := index.Remove(dir); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{index.KeyFile, index.DBFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still there: %v", name, err)
		}
	}

	if err := index.Remove(dir); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}
