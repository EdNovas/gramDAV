package masterkey_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"gramdav/internal/masterkey"
)

func newKey(t *testing.T) masterkey.Key {
	t.Helper()
	path := filepath.Join(t.TempDir(), "master.key")
	if err := masterkey.Generate(path); err != nil {
		t.Fatal(err)
	}
	k, err := masterkey.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealedDataOpensOnlyWithTheSameKeyAndPurpose(t *testing.T) {
	key := newKey(t)
	secret := []byte("telegram session of worker alice")

	sealed := key.Seal(secret, []byte("worker session alice"))
	if bytes.Contains(sealed, secret) {
		t.Fatal("sealed data contains the plaintext")
	}

	got, err := key.Open(sealed, []byte("worker session alice"))
	if err != nil {
		t.Fatalf("open with the same key: %v", err)
	}
	if !bytes.Equal(got, secret) {
		t.Errorf("opened %q, want %q", got, secret)
	}

	if _, err := newKey(t).Open(sealed, []byte("worker session alice")); !errors.Is(err, masterkey.ErrUndecryptable) {
		t.Errorf("open with another key: err = %v, want ErrUndecryptable", err)
	}
	if _, err := key.Open(sealed, []byte("worker session bob")); !errors.Is(err, masterkey.ErrUndecryptable) {
		t.Errorf("open for another purpose: err = %v, want ErrUndecryptable", err)
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := key.Open(sealed, []byte("worker session alice")); !errors.Is(err, masterkey.ErrUndecryptable) {
		t.Errorf("open tampered data: err = %v, want ErrUndecryptable", err)
	}
}

func TestSealingTwiceGivesDifferentCiphertexts(t *testing.T) {
	key := newKey(t)
	a := key.Seal([]byte("same"), nil)
	b := key.Seal([]byte("same"), nil)
	if bytes.Equal(a, b) {
		t.Error("sealing the same plaintext twice gave the same bytes; the nonce is not random")
	}
}
