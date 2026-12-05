package signing

import (
	"bytes"
	"testing"
)

// A wrapped key unwraps to the key it was made as, for its owner only, and
// the stored form does not hold the seed.
func TestWrapper(t *testing.T) {
	w, err := NewWrapper(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	signer, wrapped, err := w.NewKey([]byte("tenant/endpoint"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w.Unwrap(wrapped, []byte("tenant/endpoint")); err != nil || got.KeyID() != signer.KeyID() {
		t.Errorf("unwrap: key %s, %v; want %s", got.KeyID(), err, signer.KeyID())
	}
	if bytes.Contains(wrapped, signer.key.Seed()) {
		t.Error("the wrapped form holds the seed in clear")
	}
	if _, err := w.Unwrap(wrapped, []byte("tenant/another")); err == nil {
		t.Error("a key unwrapped for another owner")
	}
	other, _ := NewWrapper(bytes.Repeat([]byte{2}, 32))
	if _, err := other.Unwrap(wrapped, []byte("tenant/endpoint")); err == nil {
		t.Error("a key unwrapped under another wrapping key")
	}
	if second, _, _ := w.NewKey([]byte("tenant/endpoint")); second.KeyID() == signer.KeyID() {
		t.Error("two keys are the same")
	}
}
