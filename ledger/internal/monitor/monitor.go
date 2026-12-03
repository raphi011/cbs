// Package monitor holds the invariant checks. Tests call them after every
// step; in production a scheduled job runs Run against a replica.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// ErrViolation marks a broken invariant. Any other error means a check could
// not run.
var ErrViolation = errors.New("monitor: invariant violated")

func violation(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrViolation, fmt.Sprintf(format, args...))
}

// Balanced checks invariant 1 for the tenant of the transaction behind q:
// debits equal credits per transaction, entity and asset, for transactions
// booked since the given time, and balances sum to zero per entity and asset.
func Balanced(ctx context.Context, q *store.Queries, since time.Time) error {
	transactions, err := q.ListUnbalancedTransactions(ctx, pgtype.Timestamptz{Time: since, Valid: true})
	if err != nil {
		return err
	}
	if len(transactions) > 0 {
		return violation("debits differ from credits in (transaction, entity, asset) %v", transactions)
	}
	books, err := q.ListUnbalancedBooks(ctx)
	if err != nil {
		return err
	}
	if len(books) > 0 {
		return violation("balances do not sum to zero for (entity, asset) %v", books)
	}
	return nil
}

// Accounts checks invariant 5 and the holds of the given accounts: seq is 1
// to n without a gap, the hash chain recomputes to the stored head, booked
// is the sum of the postings; pending_debit and reserved are the sums of the
// open holds, and every open hold is what its newest event says.
func Accounts(ctx context.Context, q *store.Queries, keys fieldcrypt.KeyProvider, accountIDs []id.ID) error {
	// The heads are read first; postings booked afterwards are beyond their seq.
	balances, err := q.GetBalances(ctx, accountIDs)
	if err != nil {
		return err
	}
	for _, b := range balances {
		sum, err := chain.VerifyAccount(ctx, q, keys, b.AccountID, b.LastSeq, b.LastHash)
		if errors.Is(err, chain.ErrBroken) {
			return fmt.Errorf("%w: %w", ErrViolation, err)
		}
		if err != nil {
			return err
		}
		if !sum.Equal(b.Booked) {
			return violation("account %s: booked %s, postings sum to %s", b.AccountID, b.Booked, sum)
		}
	}
	sums, err := q.ListHoldSumMismatches(ctx, accountIDs)
	if err != nil {
		return err
	}
	if len(sums) > 0 {
		return violation("pending_debit or reserved is not the sum of the open holds of accounts %v", sums)
	}
	holds, err := q.ListOpenHoldMismatches(ctx, accountIDs)
	if err != nil {
		return err
	}
	if len(holds) > 0 {
		return violation("open holds %v do not match their newest event", holds)
	}
	return nil
}

// MinFutureMonths is how many months after the current one must have
// partitions. A missing partition fails every posting.
const MinFutureMonths = 2

// Partitions checks that every partitioned table has its partitions for the
// current month and the next MinFutureMonths.
func Partitions(ctx context.Context, q *store.Queries, now time.Time) error {
	for _, table := range db.PartitionedTables {
		for month := 0; month <= MinFutureMonths; month++ {
			// From the first of the month: AddDate from the 31st would skip one.
			name := db.PartitionName(table, time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, month, 0))
			ok, err := q.RelationExists(ctx, name)
			if err != nil {
				return err
			}
			if !ok {
				return violation("partition %s does not exist", name)
			}
		}
	}
	return nil
}

type Options struct {
	Sample int           // accounts checked per tenant and pass
	Window time.Duration // how far back transactions are checked for balance
}

// Run is one pass of the monitor: the partitions of every database, then
// Balanced and a random sample of accounts for every active tenant.
func Run(ctx context.Context, router *tenant.Router, c clock.Clock, keys fieldcrypt.KeyProvider, o Options) error {
	now := c.Now()
	var errs []error
	for _, pool := range router.Pools() {
		errs = append(errs, Partitions(ctx, store.New(pool), now))
	}
	errs = append(errs, store.EachTenant(ctx, router, func(ctx context.Context, _ id.ID) error {
		// One transaction per check: each statement of a check sees a newer
		// snapshot than the head it started from, which the checks allow for.
		return router.InTx(ctx, func(tx pgx.Tx) error {
			q := store.New(tx)
			if err := Balanced(ctx, q, now.Add(-o.Window)); err != nil {
				return err
			}
			accountIDs, err := q.SampleAccounts(ctx, int32(o.Sample))
			if err != nil {
				return err
			}
			return Accounts(ctx, q, keys, accountIDs)
		})
	}))
	return errors.Join(errs...)
}
