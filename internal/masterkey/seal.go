package masterkey

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
)

// ErrUndecryptable is returned by [Key.Open] when the data was sealed with
// another master key, for another purpose, or has been changed.
var ErrUndecryptable = errors.New("cannot decrypt with this master key (wrong master key file, or the data is corrupted)")

// sealVersion is the first byte of sealed data, so that the format can change.
const sealVersion = 1

// Seal encrypts plaintext with AES-256-GCM under the master key. aad names
// what the data is and whom it belongs to (for example "worker session
// alice"); [Key.Open] needs the same aad, so sealed data cannot be moved to
// another purpose or owner. The result is a version byte, a random 12-byte
// nonce, and the ciphertext with its 16-byte tag.
func (k Key) Seal(plaintext, aad []byte) []byte {
	aead := k.aead()
	out := make([]byte, 1+aead.NonceSize(), 1+aead.NonceSize()+len(plaintext)+aead.Overhead())
	out[0] = sealVersion
	if _, err := rand.Read(out[1:]); err != nil {
		panic("masterkey: read random nonce: " + err.Error()) // crypto/rand never fails on supported platforms
	}
	return aead.Seal(out, out[1:], plaintext, aad)
}

// Open decrypts data made by [Key.Seal] with the same aad.
func (k Key) Open(sealed, aad []byte) ([]byte, error) {
	aead := k.aead()
	if len(sealed) < 1+aead.NonceSize()+aead.Overhead() || sealed[0] != sealVersion {
		return nil, ErrUndecryptable
	}
	nonce, ciphertext := sealed[1:1+aead.NonceSize()], sealed[1+aead.NonceSize():]
	plaintext, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrUndecryptable
	}
	return plaintext, nil
}

func (k Key) aead() cipher.AEAD {
	block, err := aes.NewCipher(k[:])
	if err != nil {
		panic("masterkey: " + err.Error()) // a 32-byte key is always valid
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic("masterkey: " + err.Error())
	}
	return aead
}
