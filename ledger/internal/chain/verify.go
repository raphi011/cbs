package chain

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// ErrBroken marks a chain that does not verify. Any other error means the
// check could not run.
var ErrBroken = errors.New("chain does not verify")

func broken(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBroken, fmt.Sprintf(format, args...))
}

// StoredField is one entry of transactions.metadata. The salt is kept so the
// field hash can be recomputed.
type StoredField struct {
	Value string `json:"value"`
	Salt  string `json:"salt"` // hex
}

// SealField encrypts a personal metadata value together with its salt.
func SealField(ctx context.Context, keys fieldcrypt.KeyProvider, tenantID, transactionID id.ID, field string, salt [SaltSize]byte, value string) (ciphertext []byte, keyID string, err error) {
	return fieldcrypt.SealField(ctx, keys, tenantID, transactionID, field, salt, value)
}

// OpenField decrypts what SealField stored.
func OpenField(ctx context.Context, keys fieldcrypt.KeyProvider, row store.TransactionPii) (salt [SaltSize]byte, value string, err error) {
	return fieldcrypt.OpenField(ctx, keys, row.KeyID, row.Ciphertext, row.TenantID, row.TransactionID, row.Field)
}

// headerOf recomputes the header hash of a transaction from its row: each
// stored value against its field hash, the metadata hash over the field
// hashes, and the header over the row's columns. pii are the personal
// fields that have not been redacted; a redacted one leaves only its hash.
// Only a personal field may be without a value in the row: personal says
// whether a field is one.
func headerOf(ctx context.Context, keys fieldcrypt.KeyProvider, t store.Transaction, pii []store.TransactionPii, personal func(field string) (bool, error)) (Hash, error) {
	var stored map[string]StoredField
	var hexHashes map[string]string
	if json.Unmarshal(t.Metadata, &stored) != nil || json.Unmarshal(t.MetadataFieldHashes, &hexHashes) != nil {
		return Hash{}, broken("transaction %s: metadata is not in the stored form", t.TransactionID)
	}
	hashes := map[string]Hash{}
	for field, h := range hexHashes {
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != len(Hash{}) {
			return Hash{}, broken("transaction %s: field hash of %s is not 32 bytes", t.TransactionID, field)
		}
		hashes[field] = Hash(b)
	}
	check := func(field string, salt [SaltSize]byte, value string) error {
		if h, ok := hashes[field]; !ok || FieldHash(salt, value) != h {
			return broken("transaction %s: value of %s does not match its field hash", t.TransactionID, field)
		}
		return nil
	}
	for field, f := range stored {
		var salt [SaltSize]byte
		if n, err := hex.Decode(salt[:], []byte(f.Salt)); err != nil || n != SaltSize {
			return Hash{}, broken("transaction %s: salt of %s is not %d bytes", t.TransactionID, field, SaltSize)
		}
		if err := check(field, salt, f.Value); err != nil {
			return Hash{}, err
		}
	}
	for field := range hashes {
		if _, ok := stored[field]; ok {
			continue
		}
		if is, err := personal(field); err != nil {
			return Hash{}, err
		} else if !is {
			return Hash{}, broken("transaction %s: the value of %s is gone, and it is not a personal field", t.TransactionID, field)
		}
	}
	for _, row := range pii {
		if keys == nil {
			break // without keys the values stay unchecked; the hashes still chain
		}
		salt, value, err := OpenField(ctx, keys, row)
		if errors.Is(err, fieldcrypt.ErrUnknownKey) {
			return Hash{}, err
		}
		if err != nil {
			return Hash{}, broken("transaction %s: personal field %s does not decrypt", t.TransactionID, row.Field)
		}
		if err := check(row.Field, salt, value); err != nil {
			return Hash{}, err
		}
	}
	metadataHash := MetadataHash(hashes)
	header := HeaderHash(Header{
		TransactionID: t.TransactionID, IdempotencyKey: t.IdempotencyKey, TypeCode: t.TypeCode,
		ReversesTransactionID: t.ReversesTransactionID, HoldID: t.HoldID, Actor: t.Actor, MetadataHash: metadataHash,
		CorrelationID: deref(t.CorrelationID), CausationID: deref(t.CausationID),
	})
	if t.HashVersion != Version || metadataHash != Hash(t.MetadataHash) || header != Hash(t.HeaderHash) {
		return Hash{}, broken("transaction %s: metadata or header hash differs from its row", t.TransactionID)
	}
	return header, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

const verifyPage = 1000

// VerifyAccount recomputes the chain of one account from its first posting
// to lastSeq: seq without a gap, balance_after as the running sum, and every
// posting hash over the recomputed header of its transaction. The hash at
// lastSeq must be lastHash. It returns the balance after lastSeq.
//
// lastSeq and lastHash come from the account's balances row, or from the
// manifest of a root when a restore is checked.
func VerifyAccount(ctx context.Context, q *store.Queries, keys fieldcrypt.KeyProvider, accountID id.ID, lastSeq int64, lastHash []byte) (money.Amount, error) {
	var balance money.Amount
	var prev Hash
	seq := int64(0)
	// The classification of a field never changes, so it is read once.
	classified := map[string]bool{}
	personal := func(field string) (bool, error) {
		if is, ok := classified[field]; ok {
			return is, nil
		}
		rows, err := q.GetMetadataFields(ctx, []string{field})
		if err != nil {
			return false, err
		}
		// A field the registry does not have is not a personal one.
		classified[field] = len(rows) == 1 && rows[0].Classification != "non_personal"
		return classified[field], nil
	}
	for seq < lastSeq {
		rows, err := q.ListChainPostings(ctx, store.ListChainPostingsParams{AccountID: accountID, AfterSeq: seq, ToSeq: lastSeq, Limit: verifyPage})
		if err != nil {
			return balance, err
		}
		if len(rows) == 0 {
			break
		}
		var transactionIDs []id.ID
		for _, r := range rows {
			transactionIDs = append(transactionIDs, r.Transaction.TransactionID)
		}
		piiRows, err := q.ListTransactionPII(ctx, transactionIDs)
		if err != nil {
			return balance, err
		}
		pii := map[id.ID][]store.TransactionPii{}
		for _, row := range piiRows {
			pii[row.TransactionID] = append(pii[row.TransactionID], row)
		}
		headers := map[id.ID]Hash{}
		for _, r := range rows {
			p := r.Posting
			// A posting whose transaction is gone is not in the join and shows as a gap.
			if p.Seq != seq+1 {
				return balance, broken("account %s: seq %d follows %d", accountID, p.Seq, seq)
			}
			header, ok := headers[p.TransactionID]
			if !ok {
				if header, err = headerOf(ctx, keys, r.Transaction, pii[p.TransactionID], personal); err != nil {
					return balance, err
				}
				headers[p.TransactionID] = header
			}
			if p.Direction == "D" {
				balance = balance.Sub(p.Amount)
			} else {
				balance = balance.Add(p.Amount)
			}
			if !p.BalanceAfter.Equal(balance) {
				return balance, broken("account %s, seq %d: balance_after %s, postings sum to %s", accountID, p.Seq, p.BalanceAfter, balance)
			}
			want := PostingHash(Posting{
				Prev: prev, TenantID: p.TenantID, AccountID: p.AccountID, Seq: p.Seq, EntityID: p.EntityID, AssetID: p.AssetID,
				Direction: p.Direction, Amount: p.Amount, BookedAt: p.BookedAt.Time, BusinessDate: p.BusinessDate.Time,
				ValueDate: p.ValueDate.Time, HeaderHash: header,
			})
			if p.HashVersion != Version || want != Hash(p.Hash) {
				return balance, broken("account %s, seq %d: hash differs from its row", accountID, p.Seq)
			}
			prev, seq = want, p.Seq
		}
	}
	if seq != lastSeq {
		return balance, broken("account %s: postings end at seq %d, the head is at %d", accountID, seq, lastSeq)
	}
	if string(prev[:]) != string(lastHash) {
		return balance, broken("account %s: hash at seq %d differs from the head", accountID, lastSeq)
	}
	return balance, nil
}
