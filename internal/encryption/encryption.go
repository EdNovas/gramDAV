// Package encryption is the format of encrypted file content (ADR-0006,
// tree.FormatEncrypted).
//
// Every file gets its own random 256-bit file key, stored in the database
// sealed with the master key ([NewFileKey], [OpenFileKey]). The file's bytes
// are cut into segments of [SegmentSize] bytes; only the last segment may be
// shorter. Segment i (counted from the start of the file, 0, 1, 2, ...) is
// stored as AES-256-GCM of its bytes under the file key, with the 12-byte
// nonce 0x00000000 followed by i as a big-endian uint64 and no additional
// data: its ciphertext followed by its 16-byte tag, [Overhead] bytes longer
// than the plaintext. The stored stream of a file is its stored segments in
// order, with nothing in between.
//
// Rules that follow from this, for everyone who cuts or re-cuts slices:
//
//   - A slice of an encrypted file starts on a segment boundary of the file
//     (its file offset is a multiple of SegmentSize) and holds whole
//     segments; only the file's last slice may end with a short segment.
//     Segment k of a slice is then at offset k*[StoredSegmentSize] of the
//     slice's document, and a slice of n file bytes stores [StoredSize](n)
//     bytes.
//   - Slice sizes count stored bytes: a slice of at most limit stored bytes
//     holds [SliceCapacity](limit) file bytes.
//   - Because the nonce is the segment index, encrypting the same segment
//     again gives the same bytes, so a slice can be re-cut or re-encrypted
//     from the same file bytes at will. Encrypting DIFFERENT bytes as the
//     same segment of the same file key breaks GCM: never do that. Data that
//     was encrypted once must be what is encrypted again.
//   - A changed or damaged stored segment, or one moved to another index or
//     file, fails to decrypt with [ErrCorrupt]. A truncated slice is noticed
//     by its reader, which knows from the database how many bytes the
//     slice must store.
package encryption

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"gramdav/internal/masterkey"
)

const (
	// SegmentSize is how many bytes of a file one segment holds.
	SegmentSize = 64 << 10
	// Overhead is what encryption adds to every segment: the GCM tag.
	Overhead = 16
	// StoredSegmentSize is the stored size of a whole segment.
	StoredSegmentSize = SegmentSize + Overhead
)

// ErrCorrupt means a stored segment failed authentication: its bytes were
// changed or damaged, or it is not the segment it was asked for.
var ErrCorrupt = errors.New("an encrypted segment failed authentication: its stored bytes were changed or damaged")

// StoredSize is how many bytes n bytes of a file store as, when they start
// on a segment boundary.
func StoredSize(n int64) int64 {
	return n + (n+SegmentSize-1)/SegmentSize*Overhead
}

// SliceCapacity is how many bytes of a file a slice of at most limit stored
// bytes holds: as many whole segments as fit. It is 0 when not even one
// fits.
func SliceCapacity(limit int64) int64 {
	return limit / StoredSegmentSize * SegmentSize
}

// keyAAD is what a sealed file key is bound to, so that the master key's
// sealed data of other kinds (Worker sessions) cannot pass as a file key.
var keyAAD = []byte("file key")

// FileKey encrypts and decrypts the content of one file. It is safe for
// concurrent use. It never prints the key.
type FileKey struct{ aead cipher.AEAD }

func (*FileKey) String() string { return "encryption.FileKey(redacted)" }

// NewFileKey returns a new random file key and the same key sealed with the
// master key, to store in the database.
func NewFileKey(mk masterkey.Key) (*FileKey, []byte) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic("encryption: read random key: " + err.Error()) // crypto/rand never fails on supported platforms
	}
	return newFileKey(raw), mk.Seal(raw, keyAAD)
}

// OpenFileKey opens a file key sealed by NewFileKey. It fails with
// masterkey.ErrUndecryptable when sealed was made with another master key or
// was changed.
func OpenFileKey(mk masterkey.Key, sealed []byte) (*FileKey, error) {
	raw, err := mk.Open(sealed, keyAAD)
	if err != nil {
		return nil, fmt.Errorf("open file key: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("open file key: %d bytes, want 32", len(raw))
	}
	return newFileKey(raw), nil
}

func newFileKey(raw []byte) *FileKey {
	block, err := aes.NewCipher(raw)
	if err != nil {
		panic("encryption: " + err.Error()) // a 32-byte key is always valid
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic("encryption: " + err.Error())
	}
	return &FileKey{aead: aead}
}

func nonce(index int64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], uint64(index))
	return n
}

// EncryptSegment appends to dst segment index of the file, whose bytes are
// plain (at most SegmentSize), as stored.
func (k *FileKey) EncryptSegment(dst []byte, index int64, plain []byte) []byte {
	return k.aead.Seal(dst, nonce(index), plain, nil)
}

// Decrypt appends to dst the bytes of segment index of the file, stored as
// stored. It fails with ErrCorrupt when stored is not that segment as
// EncryptSegment stored it.
func (k *FileKey) Decrypt(dst []byte, index int64, stored []byte) ([]byte, error) {
	if len(stored) <= Overhead || len(stored) > StoredSegmentSize {
		return nil, fmt.Errorf("segment %d: %d stored bytes: %w", index, len(stored), ErrCorrupt)
	}
	out, err := k.aead.Open(dst, nonce(index), stored, nil)
	if err != nil {
		return nil, fmt.Errorf("segment %d: %w", index, ErrCorrupt)
	}
	return out, nil
}

// Encrypt returns the stored stream of the file bytes r yields, which start
// at segment first of the file (at file offset first*SegmentSize). It reads
// r a whole segment at a time; a short segment ends the stream, so r must
// only end early at the end of the file.
func (k *FileKey) Encrypt(r io.Reader, first int64) io.Reader {
	return &encrypter{k: k, r: r, index: first, plain: make([]byte, SegmentSize)}
}

type encrypter struct {
	k     *FileKey
	r     io.Reader
	index int64
	plain []byte
	// out is what is left of the current stored segment.
	out []byte
	buf []byte
	eof bool
	err error
}

func (e *encrypter) Read(p []byte) (int, error) {
	for len(e.out) == 0 {
		if e.err != nil {
			return 0, e.err
		}
		if e.eof {
			return 0, io.EOF
		}
		n, err := io.ReadFull(e.r, e.plain)
		switch {
		case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			e.eof = true
		case err != nil:
			// A segment cut short by an error is not the file's last.
			e.err = err
			continue
		}
		if n > 0 {
			e.buf = e.k.EncryptSegment(e.buf[:0], e.index, e.plain[:n])
			e.out = e.buf
			e.index++
		}
	}
	n := copy(p, e.out)
	e.out = e.out[n:]
	return n, nil
}
