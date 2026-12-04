// Package masterkey creates and loads the master key file.
//
// The master key protects every file key and Worker session (ADR-0006). It
// lives in a file outside the database: 32 random bytes written as 64
// lowercase hex characters and a newline, permissions 0600. The admin keeps an
// offline copy; losing it makes every encrypted file unrecoverable.
package masterkey

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Size is the key length in bytes (AES-256).
const Size = 32

// Key is the master key. Its String method never prints the key.
type Key [Size]byte

func (Key) String() string { return "masterkey.Key(redacted)" }

// GoString keeps %#v from printing the key too.
func (k Key) GoString() string { return k.String() }

// ErrExists is returned by Generate when the key file already exists.
var ErrExists = errors.New("master key file already exists")

// ErrMissing is returned by Load when the key file does not exist.
var ErrMissing = errors.New("master key file does not exist")

// Generate writes a new random key to path with permissions 0600, creating
// the parent directory (0700) if needed. It never replaces an existing file.
func Generate(path string) error {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create master key directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %s; refusing to overwrite it", ErrExists, path)
	}
	if err != nil {
		return fmt.Errorf("create master key file: %w", err)
	}
	_, werr := f.WriteString(hex.EncodeToString(k[:]) + "\n")
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(path)
		return fmt.Errorf("write master key file: %w", err)
	}
	return nil
}

// Load reads the key file at path.
func Load(path string) (Key, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Key{}, fmt.Errorf("%w: %s (run `gramdav init` to create one, or restore your copy)", ErrMissing, path)
	}
	if err != nil {
		return Key{}, fmt.Errorf("read master key file: %w", err)
	}
	b, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(b) != Size {
		return Key{}, fmt.Errorf("master key file %s is malformed: want %d hex characters", path, 2*Size)
	}
	var k Key
	copy(k[:], b)
	return k, nil
}
