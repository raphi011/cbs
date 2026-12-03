// Package fieldcrypt encrypts single field values with AES-256-GCM. The key
// comes from a KeyProvider, so the key store can be chosen later.
package fieldcrypt

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// KeySize is the size of a key in bytes (AES-256).
const KeySize = 32

type KeyProvider interface {
	// Current returns the key that new values are sealed with.
	Current(ctx context.Context) (keyID string, key []byte, err error)
	// Key returns the key a stored value was sealed with.
	Key(ctx context.Context, keyID string) ([]byte, error)
}

var ErrUnknownKey = errors.New("fieldcrypt: unknown key id")

// Static is a KeyProvider over keys held in memory. For development and tests.
type Static struct {
	CurrentID string
	Keys      map[string][]byte
}

func (s Static) Current(ctx context.Context) (string, []byte, error) {
	key, err := s.Key(ctx, s.CurrentID)
	return s.CurrentID, key, err
}

func (s Static) Key(_ context.Context, keyID string) ([]byte, error) {
	key, ok := s.Keys[keyID]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKey, keyID)
	}
	return key, nil
}

func gcm(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("fieldcrypt: key has %d bytes, want %d", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plaintext with the current key. The result is a random nonce
// followed by the GCM output. context is authenticated, not stored: Open
// needs the same bytes, which binds a ciphertext to the row it belongs to.
func Seal(ctx context.Context, keys KeyProvider, plaintext, context []byte) (ciphertext []byte, keyID string, err error) {
	keyID, key, err := keys.Current(ctx)
	if err != nil {
		return nil, "", err
	}
	aead, err := gcm(key)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce) // never fails (Go 1.24+)
	return aead.Seal(nonce, nonce, plaintext, context), keyID, nil
}

// Open decrypts what Seal returned. It fails if the ciphertext, the key or
// the context differ.
func Open(ctx context.Context, keys KeyProvider, keyID string, ciphertext, context []byte) ([]byte, error) {
	key, err := keys.Key(ctx, keyID)
	if err != nil {
		return nil, err
	}
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < aead.NonceSize() {
		return nil, errors.New("fieldcrypt: ciphertext is shorter than a nonce")
	}
	return aead.Open(nil, ciphertext[:aead.NonceSize()], ciphertext[aead.NonceSize():], context)
}
