// Package signing signs what leaves the platform under its name: the roots
// of the posting chain and webhooks. A signature carries the id of its key,
// so an old one stays verifiable after a rotation.
package signing

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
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
