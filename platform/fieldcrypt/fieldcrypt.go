// Package fieldcrypt encrypts single field values with AES-256-GCM. The key
// comes from a KeyProvider, so the key store can be chosen later.
package fieldcrypt

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/raphi011/cbs/platform/id"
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

// SaltSize is the size of the salt a personal field is stored with.
const SaltSize = 16

// fieldContext binds the ciphertext of a personal field to its row.
func fieldContext(tenantID, rowID id.ID, field string) []byte {
	return append(append(append([]byte{}, tenantID[:]...), rowID[:]...), field...)
}

// SealField encrypts a personal field of a row together with its salt, so
// read access to the database alone cannot test guesses against a hash of
// the field. This is the stored form every reader of such a row shares.
func SealField(ctx context.Context, keys KeyProvider, tenantID, rowID id.ID, field string, salt [SaltSize]byte, value string) (ciphertext []byte, keyID string, err error) {
	return Seal(ctx, keys, append(salt[:], value...), fieldContext(tenantID, rowID, field))
}

// OpenField decrypts what SealField returned.
func OpenField(ctx context.Context, keys KeyProvider, keyID string, ciphertext []byte, tenantID, rowID id.ID, field string) (salt [SaltSize]byte, value string, err error) {
	plain, err := Open(ctx, keys, keyID, ciphertext, fieldContext(tenantID, rowID, field))
	if err != nil {
		return salt, "", err
	}
	if len(plain) < SaltSize {
		return salt, "", errors.New("fieldcrypt: personal field is shorter than a salt")
	}
	return [SaltSize]byte(plain[:SaltSize]), string(plain[SaltSize:]), nil
}

// ParseKeys reads the dev form of a KeyProvider: id:hex pairs separated by
// commas, the first being the key for new values. name is the setting the
// text comes from, for the error.
func ParseKeys(name, s string) (Static, error) {
	keys := Static{Keys: map[string][]byte{}}
	if s == "" {
		return keys, fmt.Errorf("%s is not set", name)
	}
	for pair := range strings.SplitSeq(s, ",") {
		keyID, hexKey, ok := strings.Cut(pair, ":")
		key, err := hex.DecodeString(hexKey)
		_, twice := keys.Keys[keyID]
		// The key itself is never part of the message.
		if !ok || keyID == "" || err != nil || len(key) != KeySize || twice {
			return keys, fmt.Errorf("%s: entry %d must be id:hex with a unique id and a %d-byte key", name, len(keys.Keys)+1, KeySize)
		}
		keys.Keys[keyID] = key
		if keys.CurrentID == "" {
			keys.CurrentID = keyID
		}
	}
	return keys, nil
}
