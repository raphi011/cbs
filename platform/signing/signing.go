// Package signing signs what leaves the platform under its name: the roots
// of the posting chain and webhooks. A signature carries the id of its key,
// so an old one stays verifiable after a rotation.
package signing

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Signer signs a message with Ed25519. A KMS replaces the key file later.
type Signer interface {
	Sign(ctx context.Context, message []byte) (signature []byte, keyID string, err error)
}

// KeySigner signs with an Ed25519 key held in memory. The dev Signer.
type KeySigner struct{ key ed25519.PrivateKey }

// NewKeySigner takes the 32-byte seed of the key.
func NewKeySigner(seed []byte) (KeySigner, error) {
	if len(seed) != ed25519.SeedSize {
		return KeySigner{}, fmt.Errorf("signing: signing seed has %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return KeySigner{ed25519.NewKeyFromSeed(seed)}, nil
}

// LoadKeySigner reads the seed as hex from a file.
func LoadKeySigner(path string) (KeySigner, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return KeySigner{}, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return KeySigner{}, fmt.Errorf("signing: %s: not hex", path)
	}
	return NewKeySigner(seed)
}

func (s KeySigner) Public() ed25519.PublicKey { return s.key.Public().(ed25519.PublicKey) }

// KeyID is the first 8 bytes of the SHA-256 of the public key, in hex.
func (s KeySigner) KeyID() string {
	sum := sha256.Sum256(s.Public())
	return hex.EncodeToString(sum[:8])
}

func (s KeySigner) Sign(_ context.Context, message []byte) ([]byte, string, error) {
	return ed25519.Sign(s.key, message), s.KeyID(), nil
}

// Wrapper encrypts signing keys that are stored beside the data they sign
// for, such as a webhook endpoint's (ch. 6): AES-256-GCM under a key that
// never leaves the Wrapper.
//
// shortcut: the wrapping key is a file read into memory, where production
// asks a key management service to wrap and unwrap; upgrade with the KMS
// (G131).
type Wrapper struct{ aead cipher.AEAD }

// NewWrapper takes the 32-byte wrapping key.
func NewWrapper(key []byte) (Wrapper, error) {
	if len(key) != 32 {
		return Wrapper{}, fmt.Errorf("signing: wrapping key has %d bytes, want 32", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return Wrapper{}, err
	}
	aead, err := cipher.NewGCM(block)
	return Wrapper{aead}, err
}

// LoadWrapper reads the wrapping key as hex from a file.
func LoadWrapper(path string) (Wrapper, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Wrapper{}, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return Wrapper{}, fmt.Errorf("signing: %s: not hex", path)
	}
	return NewWrapper(key)
}

var errNoWrappingKey = errors.New("signing: no wrapping key is configured")

// NewKey makes a signing key and returns it with its wrapped seed. owner
// names what the key belongs to: a wrapped key that is moved to another
// owner does not unwrap.
func (w Wrapper) NewKey(owner []byte) (KeySigner, []byte, error) {
	if w.aead == nil {
		return KeySigner{}, nil, errNoWrappingKey
	}
	seed := make([]byte, ed25519.SeedSize)
	nonce := make([]byte, w.aead.NonceSize())
	if _, err := rand.Read(seed); err != nil {
		return KeySigner{}, nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return KeySigner{}, nil, err
	}
	signer, err := NewKeySigner(seed)
	return signer, w.aead.Seal(nonce, nonce, seed, owner), err
}

// Unwrap returns the signing key of a wrapped seed of that owner.
func (w Wrapper) Unwrap(wrapped, owner []byte) (KeySigner, error) {
	if w.aead == nil {
		return KeySigner{}, errNoWrappingKey
	}
	n := w.aead.NonceSize()
	if len(wrapped) < n {
		return KeySigner{}, errors.New("signing: a wrapped key that is too short")
	}
	seed, err := w.aead.Open(nil, wrapped[:n], wrapped[n:], owner)
	if err != nil {
		return KeySigner{}, fmt.Errorf("signing: unwrap: %w", err)
	}
	return NewKeySigner(seed)
}
