package chain

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// Head is the end of one account's chain at a cut.
type Head struct {
	AccountID id.ID  `json:"account_id"`
	LastSeq   int64  `json:"last_seq"`
	LastHash  []byte `json:"last_hash"`
}

// Root commits to every account of a tenant at one moment. The database
// keeps hash and signature; the sink keeps the manifest as well, outside
// the reach of whoever can write to the database.
type Root struct {
	TenantID  id.ID     `json:"tenant_id"`
	RootID    id.ID     `json:"root_id"`
	CutAt     time.Time `json:"cut_at"`
	RootHash  []byte    `json:"root_hash"`
	Signature []byte    `json:"signature"`
	KeyID     string    `json:"key_id"`
	Manifest  []Head    `json:"manifest"` // by account id
}

// Signer signs root hashes. A KMS replaces the key file later.
type Signer interface {
	Sign(ctx context.Context, message []byte) (signature []byte, keyID string, err error)
}

// RootSink stores roots where the database's writers cannot change them.
type RootSink interface {
	Put(ctx context.Context, root Root) error
}

// RootHash covers the tenant, the cut time and the manifest in its order.
func RootHash(tenantID id.ID, cutAt time.Time, manifest []Head) Hash {
	e := NewEncoder(TagRoot).Int(Version).ID(tenantID).Int(cutAt.UnixMicro()).Int(int64(len(manifest)))
	for _, h := range manifest {
		e.ID(h.AccountID).Int(h.LastSeq).Bytes(h.LastHash)
	}
	return e.Sum()
}

// CutRoot signs the heads of all accounts of the tenant behind q, records
// the root in chain_roots and hands it to the sink. If the sink fails the
// caller's transaction must roll back; a root in the sink whose transaction
// did not commit is harmless.
func CutRoot(ctx context.Context, q *store.Queries, c clock.Clock, signer Signer, sink RootSink, tenantID id.ID) (Root, error) {
	heads, err := q.ListChainHeads(ctx)
	if err != nil {
		return Root{}, err
	}
	root := Root{TenantID: tenantID, RootID: id.New(c), CutAt: c.Now(), Manifest: make([]Head, len(heads))}
	for i, h := range heads {
		root.Manifest[i] = Head{AccountID: h.AccountID, LastSeq: h.LastSeq, LastHash: h.LastHash}
	}
	hash := RootHash(tenantID, root.CutAt, root.Manifest)
	root.RootHash = hash[:]
	if root.Signature, root.KeyID, err = signer.Sign(ctx, root.RootHash); err != nil {
		return Root{}, err
	}
	err = q.InsertChainRoot(ctx, store.InsertChainRootParams{
		TenantID: tenantID, RootID: root.RootID, CutAt: pgtype.Timestamptz{Time: root.CutAt, Valid: true},
		RootHash: root.RootHash, Signature: root.Signature, KeyID: root.KeyID,
	})
	if err != nil {
		return Root{}, err
	}
	return root, sink.Put(ctx, root)
}

// CutRoots is one pass of the root job: a root for every active tenant.
func CutRoots(ctx context.Context, router *tenant.Router, c clock.Clock, signer Signer, sink RootSink) error {
	return store.EachTenant(ctx, router, func(ctx context.Context, tenantID id.ID) error {
		return router.InTx(ctx, func(tx pgx.Tx) error {
			_, err := CutRoot(ctx, store.New(tx), c, signer, sink, tenantID)
			return err
		})
	})
}

// Verify checks that the root hash is that of the manifest and that the
// signature is the key's.
func (r Root) Verify(key ed25519.PublicKey) error {
	if hash := RootHash(r.TenantID, r.CutAt, r.Manifest); string(hash[:]) != string(r.RootHash) {
		return broken("root %s: hash differs from its manifest", r.RootID)
	}
	if !ed25519.Verify(key, r.RootHash, r.Signature) {
		return broken("root %s: signature is not valid", r.RootID)
	}
	return nil
}

// VerifyRestore checks the database behind q against a root from the sink:
// every account of the manifest must recompute to its hash at the
// manifest's seq. Postings booked after the cut are not looked at.
func VerifyRestore(ctx context.Context, q *store.Queries, keys fieldcrypt.KeyProvider, root Root, key ed25519.PublicKey) error {
	if err := root.Verify(key); err != nil {
		return err
	}
	for _, h := range root.Manifest {
		if _, err := VerifyAccount(ctx, q, keys, h.AccountID, h.LastSeq, h.LastHash); err != nil {
			return err
		}
	}
	return nil
}

// KeySigner signs with an Ed25519 key held in memory. The dev Signer.
type KeySigner struct{ key ed25519.PrivateKey }

// NewKeySigner takes the 32-byte seed of the key.
func NewKeySigner(seed []byte) (KeySigner, error) {
	if len(seed) != ed25519.SeedSize {
		return KeySigner{}, fmt.Errorf("chain: signing seed has %d bytes, want %d", len(seed), ed25519.SeedSize)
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
		return KeySigner{}, fmt.Errorf("chain: %s: not hex", path)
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

// DirSink writes each root as <dir>/<tenant id>/<root id>.json. The dev RootSink.
type DirSink string

func (d DirSink) Put(_ context.Context, root Root) error {
	b, err := json.Marshal(root)
	if err != nil {
		return err
	}
	dir := filepath.Join(string(d), root.TenantID.String())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// O_EXCL: a root is written once.
	f, err := os.OpenFile(filepath.Join(dir, root.RootID.String()+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}
