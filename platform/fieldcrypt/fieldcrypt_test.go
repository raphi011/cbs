package fieldcrypt

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSealOpen(t *testing.T) {
	ctx := context.Background()
	keys := Static{CurrentID: "k1", Keys: map[string][]byte{"k1": bytes.Repeat([]byte{1}, KeySize)}}
	sealed, keyID, err := Seal(ctx, keys, []byte("Ada Lovelace"), []byte("row 1"))
	if err != nil || keyID != "k1" || bytes.Contains(sealed, []byte("Ada")) {
		t.Fatalf("Seal: %x, %q, %v", sealed, keyID, err)
	}
	if again, _, _ := Seal(ctx, keys, []byte("Ada Lovelace"), []byte("row 1")); bytes.Equal(again, sealed) {
		t.Error("two seals of one value are equal: the nonce is not random")
	}
	if got, err := Open(ctx, keys, keyID, sealed, []byte("row 1")); err != nil || string(got) != "Ada Lovelace" {
		t.Errorf("Open: %q, %v", got, err)
	}
	if _, err := Open(ctx, keys, keyID, sealed, []byte("row 2")); err == nil {
		t.Error("Open with another context succeeded")
	}
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	if _, err := Open(ctx, keys, keyID, flipped, []byte("row 1")); err == nil {
		t.Error("Open of a changed ciphertext succeeded")
	}
	if _, err := Open(ctx, keys, keyID, sealed[:5], []byte("row 1")); err == nil {
		t.Error("Open of a truncated ciphertext succeeded")
	}

	// After a rotation old values still open, new ones use the new key.
	keys.Keys["k2"], keys.CurrentID = bytes.Repeat([]byte{2}, KeySize), "k2"
	if got, err := Open(ctx, keys, "k1", sealed, []byte("row 1")); err != nil || string(got) != "Ada Lovelace" {
		t.Errorf("Open after rotation: %q, %v", got, err)
	}
	if _, keyID, _ := Seal(ctx, keys, nil, nil); keyID != "k2" {
		t.Errorf("Seal after rotation used %q", keyID)
	}
	if _, err := Open(ctx, keys, "k3", sealed, nil); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("Open with an unknown key id: %v", err)
	}
	keys.Keys["short"], keys.CurrentID = []byte{1}, "short"
	if _, _, err := Seal(ctx, keys, nil, nil); err == nil {
		t.Error("Seal with a short key succeeded")
	}
}
