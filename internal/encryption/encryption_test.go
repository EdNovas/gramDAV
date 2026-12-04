package encryption_test

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"gramdav/internal/encryption"
	"gramdav/internal/masterkey"
)

func masterKey(t *testing.T) masterkey.Key {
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

func randomBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// segments cuts stored bytes into stored segments of 64 KiB + 16 bytes.
func segments(stored []byte) [][]byte {
	var out [][]byte
	for len(stored) > 0 {
		n := min(len(stored), 64<<10+16)
		out = append(out, stored[:n])
		stored = stored[n:]
	}
	return out
}

func TestAnEncryptedStreamIsSegmentsThatDecryptOneByOne(t *testing.T) {
	key, _ := encryption.NewFileKey(masterKey(t))
	plain := randomBytes(1, 3<<16+100)

	stored, err := io.ReadAll(key.Encrypt(bytes.NewReader(plain), 0))
	if err != nil {
		t.Fatal(err)
	}

	// Three whole segments and one of 100 bytes, each 16 bytes longer.
	if len(stored) != 3*(64<<10+16)+116 {
		t.Fatalf("stored %d bytes, want 196772", len(stored))
	}
	if bytes.Contains(stored, plain[:64]) {
		t.Fatal("the stored bytes contain the plaintext")
	}
	var got []byte
	for i, seg := range segments(stored) {
		p, err := key.Decrypt(nil, int64(i), seg)
		if err != nil {
			t.Fatalf("decrypt segment %d: %v", i, err)
		}
		got = append(got, p...)
	}
	if !bytes.Equal(got, plain) {
		t.Error("the decrypted segments are not the plaintext")
	}
}

func TestSlicesHoldWholeSegmentsWithinTheirStoredSize(t *testing.T) {
	for limit, want := range map[int64]int64{
		65551:      0,
		65552:      65536,
		131103:     65536,
		131104:     131072,
		2_700_001:  41 << 16, // 41 × 65552 = 2,687,632
		1 << 30:    16380 << 16,
		2000 << 20: 31992 << 16,
	} {
		if got := encryption.SliceCapacity(limit); got != want {
			t.Errorf("SliceCapacity(%d) = %d, want %d", limit, got, want)
		}
	}
	for n, want := range map[int64]int64{0: 0, 1: 17, 65535: 65551, 65536: 65552, 65537: 65569, 41 << 16: 2_687_632} {
		if got := encryption.StoredSize(n); got != want {
			t.Errorf("StoredSize(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestAChangedMovedOrForeignSegmentFailsToDecrypt(t *testing.T) {
	mk := masterKey(t)
	key, sealed := encryption.NewFileKey(mk)
	other, _ := encryption.NewFileKey(mk)
	plain := randomBytes(2, 2<<16)
	stored, err := io.ReadAll(key.Encrypt(bytes.NewReader(plain), 7))
	if err != nil {
		t.Fatal(err)
	}
	segs := segments(stored)
	if p, err := key.Decrypt(nil, 8, segs[1]); err != nil || !bytes.Equal(p, plain[1<<16:]) {
		t.Fatalf("segment 8 of a stream starting at segment 7: err %v, or not the plaintext", err)
	}

	changed := bytes.Clone(segs[1])
	changed[100] ^= 1
	for name, attempt := range map[string]func() ([]byte, error){
		"a changed byte":         func() ([]byte, error) { return key.Decrypt(nil, 8, changed) },
		"another segment index":  func() ([]byte, error) { return key.Decrypt(nil, 7, segs[1]) },
		"another file's key":     func() ([]byte, error) { return other.Decrypt(nil, 8, segs[1]) },
		"a truncated segment":    func() ([]byte, error) { return key.Decrypt(nil, 8, segs[1][:1000]) },
		"nothing but a tag":      func() ([]byte, error) { return key.Decrypt(nil, 8, segs[1][:16]) },
		"two segments in one go": func() ([]byte, error) { return key.Decrypt(nil, 7, stored) },
	} {
		if p, err := attempt(); !errors.Is(err, encryption.ErrCorrupt) || p != nil {
			t.Errorf("decrypting %s: %d bytes, err %v; want nothing and ErrCorrupt", name, len(p), err)
		}
	}

	reopened, err := encryption.OpenFileKey(mk, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := reopened.Decrypt(nil, 7, segs[0]); err != nil || !bytes.Equal(p, plain[:1<<16]) {
		t.Errorf("the file key opened from the database does not decrypt: %v", err)
	}
	if _, err := encryption.OpenFileKey(masterKey(t), sealed); !errors.Is(err, masterkey.ErrUndecryptable) {
		t.Errorf("opening a file key with another master key: err %v, want ErrUndecryptable", err)
	}
}
